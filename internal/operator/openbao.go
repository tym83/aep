package operator

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// OpenBaoApplication is the Cozystack OpenBAO application of a ControlPlane,
// served by Service openbao-<name> in the control plane tenant namespace.
const OpenBaoApplication = "secrets"

// OpenBaoService is the management Service of the control plane OpenBao.
const OpenBaoService = "openbao-" + OpenBaoApplication

// OpenBaoPort is the OpenBao API port; the Cozystack application serves it
// without TLS inside the management cluster.
const OpenBaoPort = 8200

// openBaoURL is the in-cluster address the operator uses for the control
// plane OpenBao in tenant namespace ns.
func openBaoURL(ns string) string {
	return fmt.Sprintf("http://%s.%s.svc:%d", OpenBaoService, ns, OpenBaoPort)
}

// openBao is a minimal OpenBao HTTP API client for the calls the operator makes.
type openBao struct {
	addr, token string
	client      *http.Client
}

func newOpenBao(addr, token string) *openBao {
	return &openBao{addr: strings.TrimRight(addr, "/"), token: token, client: &http.Client{Timeout: 15 * time.Second}}
}

// openBaoError is a non-2xx OpenBao response.
type openBaoError struct {
	method, path string
	code         int
	messages     []string
}

func (e *openBaoError) Error() string {
	return fmt.Sprintf("OpenBao %s %s: HTTP %d: %s", e.method, e.path, e.code, strings.Join(e.messages, "; "))
}

// do sends body as JSON to /v1/path and decodes a JSON response into out.
func (b *openBao) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.addr+"/v1/"+path, reader)
	if err != nil {
		return err
	}
	if b.token != "" {
		req.Header.Set("X-Vault-Token", b.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var failure struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(data, &failure)
		return &openBaoError{method: method, path: path, code: resp.StatusCode, messages: failure.Errors}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

type openBaoSealStatus struct {
	Initialized bool `json:"initialized"`
	Sealed      bool `json:"sealed"`
}

func (b *openBao) sealStatus(ctx context.Context) (openBaoSealStatus, error) {
	var st openBaoSealStatus
	return st, b.do(ctx, http.MethodGet, "sys/seal-status", nil, &st)
}

// initialize initializes OpenBao with a single unseal key share and returns
// that key and the root token.
func (b *openBao) initialize(ctx context.Context) (string, string, error) {
	var out struct {
		Keys      []string `json:"keys_base64"`
		RootToken string   `json:"root_token"`
	}
	if err := b.do(ctx, http.MethodPut, "sys/init", M{"secret_shares": 1, "secret_threshold": 1}, &out); err != nil {
		return "", "", err
	}
	if len(out.Keys) != 1 || out.RootToken == "" {
		return "", "", fmt.Errorf("OpenBao initialization returned %d unseal keys and no usable root token", len(out.Keys))
	}
	return out.Keys[0], out.RootToken, nil
}

func (b *openBao) unseal(ctx context.Context, key string) error {
	var st openBaoSealStatus
	if err := b.do(ctx, http.MethodPut, "sys/unseal", M{"key": key}, &st); err != nil {
		return err
	}
	if st.Sealed {
		return fmt.Errorf("OpenBao is still sealed after unsealing with the stored key")
	}
	return nil
}

// mounted lists the paths ("path/") of the secret engines (kind "mounts")
// or auth methods (kind "auth").
func (b *openBao) mounted(ctx context.Context, kind string) (map[string]bool, error) {
	var out struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := b.do(ctx, http.MethodGet, "sys/"+kind, nil, &out); err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for path := range out.Data {
		paths[path] = true
	}
	return paths, nil
}

// enable mounts a secret engine (kind "mounts") or auth method (kind "auth")
// of type typ at path unless something is already mounted there.
func (b *openBao) enable(ctx context.Context, kind, path string, config M) error {
	paths, err := b.mounted(ctx, kind)
	if err != nil {
		return err
	}
	if paths[path+"/"] {
		return nil
	}
	return b.do(ctx, http.MethodPost, "sys/"+kind+"/"+path, config, nil)
}

// disable unmounts path; a missing mount is not an error.
func (b *openBao) disable(ctx context.Context, kind, path string) error {
	paths, err := b.mounted(ctx, kind)
	if err != nil {
		return err
	}
	if !paths[path+"/"] {
		return nil
	}
	return b.do(ctx, http.MethodDelete, "sys/"+kind+"/"+path, nil, nil)
}

// tierSecretPath is the KV v2 mount of one organization tier and the path of
// its JWT auth method.
func tierSecretPath(org, tier string) string { return "aep/" + org + "/" + tier }

// tierPolicy is the OpenBao policy name of one organization tier; access is
// "read" or "write".
func tierPolicy(org, tier, access string) string { return "aep-" + org + "-" + tier + "-" + access }

// tierPolicies are the read policy bound to the tier's ClusterSecretStore and
// the write policy for people who manage the tier's secrets.
func tierPolicies(org, tier string) map[string]string {
	p := tierSecretPath(org, tier)
	return map[string]string{
		tierPolicy(org, tier, "read"): fmt.Sprintf("path %q {\n  capabilities = [\"read\"]\n}\npath %q {\n  capabilities = [\"read\", \"list\"]\n}\n",
			p+"/data/*", p+"/metadata/*"),
		tierPolicy(org, tier, "write"): fmt.Sprintf("path %q {\n  capabilities = [\"create\", \"read\", \"update\", \"delete\"]\n}\npath %q {\n  capabilities = [\"read\", \"list\", \"delete\"]\n}\n",
			p+"/data/*", p+"/metadata/*"),
	}
}

// SecretStoreAccount is the ServiceAccount, in the External Secrets namespace
// of a tier cluster, whose tokens the default ClusterSecretStore presents to
// OpenBao.
const SecretStoreAccount = "aep-secret-store"

// SecretStoreAudience is the token audience OpenBao accepts from tier stores.
const SecretStoreAudience = "aep-openbao"

// SecretStoreRole is the OpenBao JWT role of a tier's ClusterSecretStore.
const SecretStoreRole = "external-secrets"

// configureTier makes the KV mount, policies and JWT auth of one organization
// tier match the tier cluster's service account issuer and signing keys.
func (b *openBao) configureTier(ctx context.Context, org, tier, issuer string, keys []string) error {
	path := tierSecretPath(org, tier)
	if err := b.enable(ctx, "mounts", path, M{"type": "kv", "options": M{"version": "2"}, "description": "AEP " + org + " " + tier}); err != nil {
		return err
	}
	for name, policy := range tierPolicies(org, tier) {
		if err := b.do(ctx, http.MethodPut, "sys/policies/acl/"+name, M{"policy": policy}, nil); err != nil {
			return err
		}
	}
	if err := b.enable(ctx, "auth", path, M{"type": "jwt", "description": "AEP " + org + " " + tier + " tier cluster"}); err != nil {
		return err
	}
	if err := b.do(ctx, http.MethodPost, "auth/"+path+"/config", M{"jwt_validation_pubkeys": keys, "bound_issuer": issuer}, nil); err != nil {
		return err
	}
	return b.do(ctx, http.MethodPost, "auth/"+path+"/role/"+SecretStoreRole, M{
		"role_type":       "jwt",
		"user_claim":      "sub",
		"bound_audiences": []string{SecretStoreAudience},
		"bound_subject":   "system:serviceaccount:" + ExternalSecretsNamespace + ":" + SecretStoreAccount,
		"token_policies":  []string{tierPolicy(org, tier, "read")},
		"token_ttl":       "10m",
		"token_max_ttl":   "10m",
	}, nil)
}

// removeTier deletes the auth method, policies and KV mount of one
// organization tier, with every secret stored in it.
func (b *openBao) removeTier(ctx context.Context, org, tier string) error {
	path := tierSecretPath(org, tier)
	if err := b.disable(ctx, "auth", path); err != nil {
		return err
	}
	for name := range tierPolicies(org, tier) {
		if err := b.do(ctx, http.MethodDelete, "sys/policies/acl/"+name, nil, nil); err != nil {
			return err
		}
	}
	return b.disable(ctx, "mounts", path)
}

// jwksPublicKeys converts a JSON Web Key Set of service account signing keys
// into PEM public keys for OpenBao's jwt_validation_pubkeys.
func jwksPublicKeys(data []byte) ([]string, error) {
	var set struct {
		Keys []struct {
			Kty, Use, N, E, Crv, X, Y string
		} `json:"keys"`
	}
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("service account JWKS: %w", err)
	}
	decode := func(s string) (*big.Int, error) {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil, err
		}
		return new(big.Int).SetBytes(b), nil
	}
	var out []string
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		var pub any
		switch k.Kty {
		case "RSA":
			n, err := decode(k.N)
			if err != nil {
				return nil, err
			}
			e, err := decode(k.E)
			if err != nil {
				return nil, err
			}
			if !e.IsInt64() || e.Int64() > 1<<31-1 {
				return nil, fmt.Errorf("service account JWKS: unsupported RSA exponent")
			}
			pub = &rsa.PublicKey{N: n, E: int(e.Int64())}
		case "EC":
			curves := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384(), "P-521": elliptic.P521()}
			curve := curves[k.Crv]
			if curve == nil {
				return nil, fmt.Errorf("service account JWKS: unsupported curve %q", k.Crv)
			}
			x, err := decode(k.X)
			if err != nil {
				return nil, err
			}
			y, err := decode(k.Y)
			if err != nil {
				return nil, err
			}
			pub = &ecdsa.PublicKey{Curve: curve, X: x, Y: y}
		default:
			return nil, fmt.Errorf("service account JWKS: unsupported key type %q", k.Kty)
		}
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			return nil, err
		}
		out = append(out, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("service account JWKS has no signing keys")
	}
	return out, nil
}
