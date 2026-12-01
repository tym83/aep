package operator

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeOpenBao serves the OpenBao API calls the operator makes and records
// the resulting state.
type fakeOpenBao struct {
	*httptest.Server
	mu          sync.Mutex
	initialized bool
	sealed      bool
	inits       int
	unseals     int
	rootToken   string
	unsealKey   string
	mounts      map[string]M
	auths       map[string]M
	policies    map[string]string
	writes      map[string]M
}

func newFakeOpenBao(t *testing.T) *fakeOpenBao {
	t.Helper()
	b := &fakeOpenBao{sealed: true, rootToken: "root-token", unsealKey: "unseal-key", mounts: map[string]M{"secret/": {"type": "kv"}},
		auths: map[string]M{"token/": {"type": "token"}}, policies: map[string]string{}, writes: map[string]M{}}
	b.Server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.Close)
	return b
}

func (b *fakeOpenBao) reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func (b *fakeOpenBao) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	var body M
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch path {
	case "sys/seal-status":
		b.reply(w, 200, M{"initialized": b.initialized, "sealed": b.sealed})
		return
	case "sys/init":
		if b.initialized {
			b.reply(w, 400, M{"errors": []string{"already initialized"}})
			return
		}
		b.initialized, b.inits = true, b.inits+1
		b.reply(w, 200, M{"keys_base64": []string{b.unsealKey}, "root_token": b.rootToken})
		return
	case "sys/unseal":
		b.unseals++
		if body["key"] == b.unsealKey {
			b.sealed = false
		}
		b.reply(w, 200, M{"initialized": b.initialized, "sealed": b.sealed})
		return
	}
	if b.sealed {
		b.reply(w, 503, M{"errors": []string{"OpenBao is sealed"}})
		return
	}
	if r.Header.Get("X-Vault-Token") != b.rootToken {
		b.reply(w, 403, M{"errors": []string{"permission denied"}})
		return
	}
	for kind, table := range map[string]map[string]M{"sys/mounts": b.mounts, "sys/auth": b.auths} {
		if path == kind {
			data := M{}
			for k, v := range table {
				data[k] = v
			}
			b.reply(w, 200, M{"data": data})
			return
		}
		if mount, ok := strings.CutPrefix(path, kind+"/"); ok {
			switch r.Method {
			case http.MethodPost:
				if _, exists := table[mount+"/"]; exists {
					b.reply(w, 400, M{"errors": []string{"path is already in use at " + mount + "/"}})
					return
				}
				table[mount+"/"] = body
			case http.MethodDelete:
				delete(table, mount+"/")
			}
			b.reply(w, 204, nil)
			return
		}
	}
	if name, ok := strings.CutPrefix(path, "sys/policies/acl/"); ok {
		if r.Method == http.MethodDelete {
			delete(b.policies, name)
		} else {
			b.policies[name], _ = body["policy"].(string)
		}
		b.reply(w, 204, nil)
		return
	}
	if strings.HasPrefix(path, "auth/") {
		b.writes[path] = body
		b.reply(w, 204, nil)
		return
	}
	b.reply(w, 404, M{"errors": []string{"unsupported path " + path}})
}

func (b *fakeOpenBao) state() (mounts, auths map[string]M, policies map[string]string, writes map[string]M) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mounts, b.auths, b.policies, b.writes
}

func jwk(t *testing.T) ([]byte, *rsa.PublicKey, *ecdsa.PublicKey) {
	t.Helper()
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	enc := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	ecdh, err := ek.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	point := ecdh.Bytes() // 0x04 || X || Y
	set := M{"keys": []any{
		M{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "r", "n": enc(rk.N.Bytes()), "e": enc(big.NewInt(int64(rk.E)).Bytes())},
		M{"kty": "EC", "use": "sig", "alg": "ES256", "kid": "e", "crv": "P-256", "x": enc(point[1:33]), "y": enc(point[33:])},
	}}
	data, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	return data, &rk.PublicKey, &ek.PublicKey
}

func TestJWKSPublicKeys(t *testing.T) {
	data, rk, ek := jwk(t)
	keys, err := jwksPublicKeys(data)
	if err != nil || len(keys) != 2 {
		t.Fatal(keys, err)
	}
	for i, want := range []any{rk, ek} {
		block, _ := pem.Decode([]byte(keys[i]))
		if block == nil || block.Type != "PUBLIC KEY" {
			t.Fatal(keys[i])
		}
		got, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if !got.(interface{ Equal(crypto.PublicKey) bool }).Equal(want) {
			t.Fatalf("key %d does not round-trip", i)
		}
	}
	for _, bad := range []string{`{"keys":[]}`, `{"keys":[{"kty":"oct","k":"c2VjcmV0"}]}`, `{"keys":[{"kty":"EC","crv":"P-192","x":"AA","y":"AA"}]}`, `not json`} {
		if _, err := jwksPublicKeys([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	// Encryption keys are skipped, not trusted for token signatures.
	if _, err := jwksPublicKeys([]byte(`{"keys":[{"kty":"RSA","use":"enc","n":"AQAB","e":"AQAB"}]}`)); err == nil {
		t.Fatal("accepted a JWKS without signing keys")
	}
}

// The store's policy reads only its own tier; the write policy is the only
// one that changes secrets, and also only in that tier.
func TestTierPolicies(t *testing.T) {
	p := tierPolicies("acme", "prod")
	read, write := p["aep-acme-prod-read"], p["aep-acme-prod-write"]
	if len(p) != 2 || read == "" || write == "" {
		t.Fatal(p)
	}
	want := "path \"aep/acme/prod/data/*\" {\n  capabilities = [\"read\"]\n}\npath \"aep/acme/prod/metadata/*\" {\n  capabilities = [\"read\", \"list\"]\n}\n"
	if read != want {
		t.Fatalf("read policy:\n%s", read)
	}
	for _, policy := range p {
		if strings.Count(policy, "path ") != 2 || strings.Count(policy, "aep/acme/prod/") != 2 || strings.Contains(policy, "sudo") {
			t.Fatal(policy)
		}
	}
	if !strings.Contains(write, `"create", "read", "update", "delete"`) {
		t.Fatal(write)
	}
}

func TestOpenBaoConfigureAndRemoveTier(t *testing.T) {
	bao := newFakeOpenBao(t)
	bao.initialized, bao.sealed = true, false
	c := newOpenBao(bao.URL, bao.rootToken)
	ctx := t.Context()
	for range 2 {
		if err := c.configureTier(ctx, "acme", "prod", "https://kubernetes.default.svc", []string{"PEM"}); err != nil {
			t.Fatal(err)
		}
	}
	mounts, auths, policies, writes := bao.state()
	if mounts["aep/acme/prod/"]["type"] != "kv" || mounts["aep/acme/prod/"]["options"].(map[string]any)["version"] != "2" || auths["aep/acme/prod/"]["type"] != "jwt" {
		t.Fatal(mounts, auths)
	}
	if len(policies) != 2 {
		t.Fatal(policies)
	}
	config := writes["auth/aep/acme/prod/config"]
	if config["bound_issuer"] != "https://kubernetes.default.svc" || len(config["jwt_validation_pubkeys"].([]any)) != 1 {
		t.Fatal(config)
	}
	role := writes["auth/aep/acme/prod/role/external-secrets"]
	if role["bound_subject"] != "system:serviceaccount:external-secrets:aep-secret-store" || role["bound_audiences"].([]any)[0] != SecretStoreAudience ||
		len(role["token_policies"].([]any)) != 1 || role["token_policies"].([]any)[0] != "aep-acme-prod-read" || role["role_type"] != "jwt" {
		t.Fatal(role)
	}
	for range 2 {
		if err := c.removeTier(ctx, "acme", "prod"); err != nil {
			t.Fatal(err)
		}
	}
	mounts, auths, policies, _ = bao.state()
	if _, ok := mounts["aep/acme/prod/"]; ok || len(policies) != 0 {
		t.Fatal(mounts, policies)
	}
	if _, ok := auths["aep/acme/prod/"]; ok {
		t.Fatal(auths)
	}
	if _, ok := mounts["secret/"]; !ok {
		t.Fatal("removing a tier touched another mount")
	}
	bad := newOpenBao(bao.URL, "wrong")
	if err := bad.configureTier(ctx, "acme", "prod", "issuer", nil); err == nil || !strings.Contains(err.Error(), "HTTP 403: permission denied") {
		t.Fatal(err)
	}
}
