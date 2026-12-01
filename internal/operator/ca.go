package operator

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Agent CA lifecycle. Each tier (and each fleet cluster) has its own CA, held
// only in a management Secret. The application cluster never receives a CA
// key: agent leaf certificates are signed by the operator (see agent_signer.go).
const (
	// agentCALifetime is the validity of a generated agent CA.
	agentCALifetime = 3 * 365 * 24 * time.Hour
	// agentCAStagePeriod is how long a new CA is trusted by the control plane
	// before the operator starts signing with it.
	agentCAStagePeriod = 7 * 24 * time.Hour
	// maxAgentLeafLifetime caps every agent leaf the operator signs, so a
	// retired CA can be dropped once this much time has passed.
	maxAgentLeafLifetime = 90 * 24 * time.Hour
	// agentCAPreviousRetention keeps a retired CA trusted until every leaf it
	// signed has expired.
	agentCAPreviousRetention = maxAgentLeafLifetime + 24*time.Hour
	// caBackdate tolerates clock skew between clusters.
	caBackdate = 5 * time.Minute

	previousCAUntilAnnotation = "aep.aenix.io/previous-ca-trusted-until"
)

// GenerateCA returns a new ECDSA P-256 agent CA as tls.crt/tls.key PEM.
func GenerateCA(name string, now time.Time) (map[string][]byte, error) {
	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return nil, e
	}
	serial, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if e != nil {
		return nil, e
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name}, NotBefore: now.Add(-caBackdate), NotAfter: now.Add(agentCALifetime), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, e := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if e != nil {
		return nil, e
	}
	pk, e := x509.MarshalECPrivateKey(key)
	if e != nil {
		return nil, e
	}
	return map[string][]byte{"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), "tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: pk})}, nil
}

// caPair is one CA certificate with its private key.
type caPair struct {
	cert            *x509.Certificate
	key             crypto.Signer
	certPEM, keyPEM []byte
}

func parseCAPair(certPEM, keyPEM []byte) (*caPair, error) {
	pair, e := tls.X509KeyPair(certPEM, keyPEM)
	if e != nil {
		return nil, fmt.Errorf("invalid agent CA key pair: %w", e)
	}
	cert, e := x509.ParseCertificate(pair.Certificate[0])
	if e != nil {
		return nil, e
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("agent certificate is not a CA")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("agent CA key cannot sign")
	}
	return &caPair{cert: cert, key: signer, certPEM: certPEM, keyPEM: keyPEM}, nil
}

// agentCA is the stored trust state of one plane: the signing CA, a staged
// next CA that is already trusted but does not sign yet, and a retired CA
// that is still trusted (without its key) until its leaves have expired.
type agentCA struct {
	name          string
	active, next  *caPair
	previous      *x509.Certificate
	previousPEM   []byte
	previousUntil time.Time
}

// parseAgentCA reads the management Secret data. tls.crt/tls.key stay the
// signing CA so Secrets written by older operators remain valid.
func parseAgentCA(name string, data map[string][]byte, annotations map[string]string) (*agentCA, error) {
	active, e := parseCAPair(data["tls.crt"], data["tls.key"])
	if e != nil {
		return nil, e
	}
	a := &agentCA{name: name, active: active}
	if len(data["next.crt"]) > 0 {
		if a.next, e = parseCAPair(data["next.crt"], data["next.key"]); e != nil {
			return nil, fmt.Errorf("staged agent CA: %w", e)
		}
	}
	if len(data["previous.crt"]) > 0 {
		b, _ := pem.Decode(data["previous.crt"])
		if b == nil {
			return nil, fmt.Errorf("invalid previous agent CA")
		}
		if a.previous, e = x509.ParseCertificate(b.Bytes); e != nil {
			return nil, e
		}
		a.previousPEM = data["previous.crt"]
		// A missing or unreadable deadline keeps the CA trusted until it expires.
		a.previousUntil = a.previous.NotAfter
		if t, err := time.Parse(time.RFC3339, annotations[previousCAUntilAnnotation]); err == nil {
			a.previousUntil = t
		}
	}
	return a, nil
}

func (a *agentCA) data() map[string][]byte {
	d := map[string][]byte{"tls.crt": a.active.certPEM, "tls.key": a.active.keyPEM}
	if a.next != nil {
		d["next.crt"], d["next.key"] = a.next.certPEM, a.next.keyPEM
	}
	if a.previous != nil {
		d["previous.crt"] = a.previousPEM
	}
	return d
}

func (a *agentCA) annotations() map[string]string {
	if a.previous == nil {
		return nil
	}
	return map[string]string{previousCAUntilAnnotation: a.previousUntil.UTC().Format(time.RFC3339)}
}

// Signing returns the signing CA as tls.crt/tls.key.
func (a *agentCA) Signing() map[string][]byte {
	return map[string][]byte{"tls.crt": a.active.certPEM, "tls.key": a.active.keyPEM}
}

// Bundle is every CA certificate the control plane must trust for this plane:
// active, staged next and retired previous.
func (a *agentCA) Bundle() []byte {
	var b bytes.Buffer
	b.Write(a.active.certPEM)
	if a.next != nil {
		b.Write(a.next.certPEM)
	}
	if a.previous != nil {
		b.Write(a.previousPEM)
	}
	return b.Bytes()
}

// rotationStart is when a CA must have a successor staged: a third of its
// lifetime before it expires.
func rotationStart(c *x509.Certificate) time.Time {
	return c.NotAfter.Add(-c.NotAfter.Sub(c.NotBefore) / 3)
}

// stagedAt is when a CA generated by GenerateCA was published.
func stagedAt(c *x509.Certificate) time.Time { return c.NotBefore.Add(caBackdate) }

// rotate advances the CA lifecycle to now and reports whether the stored
// state changed. Trust always widens before signing moves: a new CA is
// published in the bundle for agentCAStagePeriod before it signs, and the
// retired CA stays trusted until every leaf it signed has expired.
func (a *agentCA) rotate(now time.Time) (bool, error) {
	changed := false
	if a.previous != nil && (!now.Before(a.previousUntil) || !now.Before(a.previous.NotAfter)) {
		a.previous, a.previousPEM, a.previousUntil = nil, nil, time.Time{}
		changed = true
	}
	if a.next == nil && !now.Before(rotationStart(a.active.cert)) {
		data, e := GenerateCA(a.name, now)
		if e != nil {
			return changed, e
		}
		if a.next, e = parseCAPair(data["tls.crt"], data["tls.key"]); e != nil {
			return changed, e
		}
		changed = true
	}
	if a.next == nil {
		return changed, nil
	}
	// Waiting longer than the active CA lives gains nothing: promote at once.
	emergency := a.active.cert.NotAfter.Sub(now) < agentCAStagePeriod
	if !emergency && (now.Before(stagedAt(a.next.cert).Add(agentCAStagePeriod)) || a.previous != nil) {
		return changed, nil
	}
	a.previous, a.previousPEM = a.active.cert, a.active.certPEM
	a.previousUntil = now.Add(agentCAPreviousRetention)
	a.active, a.next = a.next, nil
	return true, nil
}

// state is the CA condition reason and message of one plane.
func (a *agentCA) state(plane string) (reason, message string) {
	day := func(t time.Time) string { return t.UTC().Format("2006-01-02") }
	switch {
	case a.next != nil:
		return "NextCAStaged", fmt.Sprintf("%s: next CA trusted, signing switches on %s; current CA expires %s", plane, day(stagedAt(a.next.cert).Add(agentCAStagePeriod)), day(a.active.cert.NotAfter))
	case a.previous != nil:
		return "PreviousCATrusted", fmt.Sprintf("%s: signing with CA expiring %s; retired CA trusted until %s", plane, day(a.active.cert.NotAfter), day(a.previousUntil))
	}
	return "Active", fmt.Sprintf("%s: CA expires %s, rotation starts %s", plane, day(a.active.cert.NotAfter), day(rotationStart(a.active.cert)))
}

// ca returns the agent CA of a tier or fleet plane, generating it on first
// use and advancing its rotation. It lives only on management.
func (s *session) ca(ctx context.Context, tier string) (*agentCA, error) {
	name := shortName("agent-ca-" + s.o.Name + "-" + tier)
	ri := s.r.Management.resource("v1", "secrets", s.r.Options.Namespace)
	sec, e := ri.Get(ctx, name, metav1.GetOptions{})
	now := time.Now()
	var a *agentCA
	if errors.IsNotFound(e) {
		data, err := GenerateCA(s.o.Name+"-"+tier, now)
		if err != nil {
			return nil, err
		}
		if a, err = parseAgentCA(s.o.Name+"-"+tier, data, nil); err != nil {
			return nil, err
		}
		return a, s.saveCA(ctx, name, a)
	}
	if e != nil {
		return nil, e
	}
	if sec.GetLabels()[OwnerLabel] != string(s.o.UID) {
		return nil, fmt.Errorf("CA Secret ownership mismatch")
	}
	data, e := secretData(sec)
	if e != nil {
		return nil, e
	}
	if a, e = parseAgentCA(s.o.Name+"-"+tier, data, sec.GetAnnotations()); e != nil {
		return nil, e
	}
	changed, e := a.rotate(now)
	if e != nil {
		return nil, e
	}
	if changed {
		if e = s.saveCA(ctx, name, a); e != nil {
			return nil, e
		}
	}
	return a, nil
}

func (s *session) saveCA(ctx context.Context, name string, a *agentCA) error {
	u := secretObject(s.r.Options.Namespace, name, a.data())
	u.Object["type"] = "kubernetes.io/tls"
	if annotations := a.annotations(); annotations != nil {
		u.SetAnnotations(annotations)
	}
	return s.r.Management.apply(ctx, s.o, "secrets", u)
}

// secretData decodes the data of an unstructured Secret.
func secretData(u *unstructured.Unstructured) (map[string][]byte, error) {
	raw, _, _ := unstructured.NestedStringMap(u.Object, "data")
	out := make(map[string][]byte, len(raw))
	for k, v := range raw {
		b, e := base64.StdEncoding.DecodeString(v)
		if e != nil {
			return nil, fmt.Errorf("secret %s/%s key %s: %w", u.GetNamespace(), u.GetName(), k, e)
		}
		out[k] = b
	}
	return out, nil
}
