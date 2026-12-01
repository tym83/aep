package operator

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func newAgentCA(t *testing.T, now time.Time) *agentCA {
	t.Helper()
	data, e := GenerateCA("acme-prod", now)
	if e != nil {
		t.Fatal(e)
	}
	a, e := parseAgentCA("acme-prod", data, nil)
	if e != nil {
		t.Fatal(e)
	}
	return a
}

// reload round-trips the CA through its stored form, as each reconcile does.
func reload(t *testing.T, a *agentCA) *agentCA {
	t.Helper()
	b, e := parseAgentCA(a.name, a.data(), a.annotations())
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func bundleCerts(t *testing.T, bundle []byte) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	for rest := bundle; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return out
		}
		c, e := x509.ParseCertificate(b.Bytes)
		if e != nil {
			t.Fatal(e)
		}
		out = append(out, c)
	}
}

func rotateAt(t *testing.T, a *agentCA, now time.Time) (*agentCA, bool) {
	t.Helper()
	changed, e := a.rotate(now)
	if e != nil {
		t.Fatal(e)
	}
	return reload(t, a), changed
}

func TestAgentCARotationTimeline(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := newAgentCA(t, t0)
	original := a.active.cert
	start := rotationStart(original)
	if got := original.NotAfter.Sub(start); got < 364*24*time.Hour || got > 366*24*time.Hour {
		t.Fatalf("rotation starts %v before expiry, want a third of the lifetime", got)
	}

	a, changed := rotateAt(t, a, start.Add(-time.Hour))
	if changed || a.next != nil || len(bundleCerts(t, a.Bundle())) != 1 {
		t.Fatal("rotation started early")
	}

	// Stage: the next CA is trusted, the original still signs.
	a, changed = rotateAt(t, a, start)
	if !changed || a.next == nil || !a.active.cert.Equal(original) {
		t.Fatal("next CA not staged at a third of the lifetime remaining")
	}
	if n := len(bundleCerts(t, a.Bundle())); n != 2 {
		t.Fatalf("staged bundle has %d CAs", n)
	}
	if reason, _ := a.state("prod"); reason != "NextCAStaged" {
		t.Fatal(reason)
	}
	oldLeaf := leafFor(t, a.active, start)
	next := a.next.cert

	a, changed = rotateAt(t, a, stagedAt(next).Add(agentCAStagePeriod-time.Minute))
	if changed || a.next == nil {
		t.Fatal("signing switched before the stage period ended")
	}

	// Promote: the next CA signs, the original stays trusted without its key.
	promoted := stagedAt(next).Add(agentCAStagePeriod)
	a, changed = rotateAt(t, a, promoted)
	if !changed || !a.active.cert.Equal(next) || a.next != nil || a.previous == nil || !a.previous.Equal(original) {
		t.Fatal("next CA not promoted after the stage period")
	}
	if _, ok := a.data()["previous.key"]; ok {
		t.Fatal("retired CA key kept")
	}
	if !a.previousUntil.Equal(promoted.Add(agentCAPreviousRetention)) {
		t.Fatalf("previous trusted until %v", a.previousUntil)
	}
	if !leafTrusted(oldLeaf, a.Bundle(), promoted) || !leafTrusted(leafFor(t, a.active, promoted), a.Bundle(), promoted) {
		t.Fatal("bundle must trust leaves of both CAs during the overlap")
	}
	if reason, _ := a.state("prod"); reason != "PreviousCATrusted" {
		t.Fatal(reason)
	}

	// Every leaf of the retired CA has expired: drop it.
	a, _ = rotateAt(t, a, a.previousUntil.Add(-time.Minute))
	if a.previous == nil {
		t.Fatal("retired CA dropped early")
	}
	a, changed = rotateAt(t, a, a.previousUntil)
	if !changed || a.previous != nil || len(bundleCerts(t, a.Bundle())) != 1 || a.annotations() != nil {
		t.Fatal("retired CA not dropped")
	}
	if strings.Contains(string(a.Bundle()), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: original.Raw}))) {
		t.Fatal("retired CA still trusted")
	}
}

func TestAgentCAPromotesAtOnceNearExpiry(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := newAgentCA(t, t0)
	old := a.active.cert
	now := old.NotAfter.Add(-24 * time.Hour)
	a, changed := rotateAt(t, a, now)
	if !changed || a.active.cert.Equal(old) || a.previous == nil || a.next != nil {
		t.Fatal("a CA expiring within the stage period must be replaced at once")
	}
	if !a.active.cert.NotAfter.After(now.Add(2 * 365 * 24 * time.Hour)) {
		t.Fatal("replacement CA is short-lived")
	}
}

func TestAgentCALegacySecretParses(t *testing.T) {
	data, _ := GenerateCA("acme-prod", time.Now())
	a, e := parseAgentCA("acme-prod", data, nil)
	if e != nil || a.next != nil || a.previous != nil {
		t.Fatal(e)
	}
	if string(a.Signing()["tls.key"]) != string(data["tls.key"]) || string(a.Bundle()) != string(data["tls.crt"]) {
		t.Fatal("legacy Secret must keep signing with its CA")
	}
}

func leafFor(t *testing.T, ca *caPair, now time.Time) []byte {
	t.Helper()
	csr, _ := parseCSR(t, csrFor(t, rsaKey(t), "acme-prod", nil))
	leaf, e := signAgentLeaf(csr, "acme-prod", 0, ca, now)
	if e != nil {
		t.Fatal(e)
	}
	return leaf
}

var testRSAKey *rsa.PrivateKey

func rsaKey(t *testing.T) crypto.Signer {
	t.Helper()
	if testRSAKey == nil {
		k, e := rsa.GenerateKey(rand.Reader, 2048)
		if e != nil {
			t.Fatal(e)
		}
		testRSAKey = k
	}
	return testRSAKey
}

// csrFor builds a request like cert-manager does for the chart's Certificate;
// edit adjusts the template to build requests outside the allowlist.
func csrFor(t *testing.T, key crypto.Signer, cn string, edit func(*x509.CertificateRequest)) []byte {
	t.Helper()
	eku, _ := asn1.Marshal([]asn1.ObjectIdentifier{oidClientAuth})
	template := &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn, Organization: []string{"OpenChoreo"}}, ExtraExtensions: []pkix.Extension{{Id: oidExtKeyUsage, Value: eku}}}
	if edit != nil {
		edit(template)
	}
	der, e := x509.CreateCertificateRequest(rand.Reader, template, key)
	if e != nil {
		t.Fatal(e)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func parseCSR(t *testing.T, csrPEM []byte) (*x509.CertificateRequest, error) {
	t.Helper()
	return validateAgentRequest(agentRequest{Certificate: agentCertificateName, Username: "system:serviceaccount:cozy-cert-manager:cert-manager", Usages: []string{"client auth"}, CSR: csrPEM}, "acme-prod")
}

func TestAgentRequestAllowlist(t *testing.T) {
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	smallKey, _ := rsa.GenerateKey(rand.Reader, 1024)
	ext := func(id asn1.ObjectIdentifier, critical bool, value any) func(*x509.CertificateRequest) {
		return func(r *x509.CertificateRequest) {
			v, e := asn1.Marshal(value)
			if e != nil {
				t.Fatal(e)
			}
			r.ExtraExtensions = []pkix.Extension{{Id: id, Critical: critical, Value: v}}
		}
	}
	valid := func() agentRequest {
		return agentRequest{Certificate: agentCertificateName, Username: "system:serviceaccount:cozy-cert-manager:cert-manager", Usages: []string{"client auth"}, CSR: csrFor(t, rsaKey(t), "acme-prod", nil)}
	}
	with := func(edit func(*agentRequest)) agentRequest {
		r := valid()
		edit(&r)
		return r
	}
	csr := func(key crypto.Signer, cn string, edit func(*x509.CertificateRequest)) agentRequest {
		return with(func(r *agentRequest) { r.CSR = csrFor(t, key, cn, edit) })
	}
	for _, tc := range []struct {
		name string
		req  agentRequest
		want string
	}{
		{name: "chart certificate", req: valid()},
		{name: "ECDSA key with signature usages", req: with(func(r *agentRequest) {
			r.Usages = []string{"digital signature", "key encipherment", "client auth"}
			r.CSR = csrFor(t, ecKey, "acme-prod", nil)
		})},
		{name: "DNS SAN", req: csr(rsaKey(t), "acme-prod", func(r *x509.CertificateRequest) { r.DNSNames = []string{"evil.example"} }), want: "subject alternative names"},
		{name: "IP SAN", req: csr(rsaKey(t), "acme-prod", func(r *x509.CertificateRequest) { r.IPAddresses = append(r.IPAddresses, []byte{10, 0, 0, 1}) }), want: "subject alternative names"},
		{name: "URI SAN", req: csr(rsaKey(t), "acme-prod", func(r *x509.CertificateRequest) { r.URIs = []*url.URL{{Scheme: "spiffe", Host: "x"}} }), want: "subject alternative names"},
		{name: "other plane", req: csr(rsaKey(t), "acme-nonprod", nil), want: "common name"},
		{name: "extra organization", req: csr(rsaKey(t), "acme-prod", func(r *x509.CertificateRequest) { r.Subject.Organization = []string{"OpenChoreo", "system:masters"} }), want: "organization"},
		{name: "organizational unit", req: csr(rsaKey(t), "acme-prod", func(r *x509.CertificateRequest) { r.Subject.OrganizationalUnit = []string{"x"} }), want: "subject attributes"},
		{name: "server auth usage", req: with(func(r *agentRequest) { r.Usages = []string{"client auth", "server auth"} }), want: "server auth"},
		{name: "signing usage", req: with(func(r *agentRequest) { r.Usages = []string{"client auth", "cert sign"} }), want: "cert sign"},
		{name: "no client auth", req: with(func(r *agentRequest) { r.Usages = []string{"digital signature"} }), want: "client auth is required"},
		{name: "CA requested", req: with(func(r *agentRequest) { r.IsCA = true }), want: "CA certificates"},
		{name: "server auth extension", req: csr(rsaKey(t), "acme-prod", ext(oidExtKeyUsage, false, []asn1.ObjectIdentifier{oidClientAuth, {1, 3, 6, 1, 5, 5, 7, 3, 1}})), want: "extended key usage"},
		{name: "CA basic constraints", req: csr(rsaKey(t), "acme-prod", ext(oidBasicConstraints, true, struct{ IsCA bool }{true})), want: "basic constraints"},
		{name: "cert sign key usage", req: csr(rsaKey(t), "acme-prod", ext(oidKeyUsage, true, asn1.BitString{Bytes: []byte{0x04}, BitLength: 6})), want: "key usage bit 5"},
		{name: "unknown critical extension", req: csr(rsaKey(t), "acme-prod", ext(asn1.ObjectIdentifier{1, 2, 3, 4}, true, true)), want: "critical extension"},
		{name: "short RSA key", req: csr(smallKey, "acme-prod", nil), want: "2048"},
		{name: "other Certificate", req: with(func(r *agentRequest) { r.Certificate = "other-tls" }), want: "not for Certificate"},
		{name: "not cert-manager", req: with(func(r *agentRequest) { r.Username = "system:serviceaccount:openchoreo-data-plane:default" }), want: "not a cert-manager controller"},
		{name: "user", req: with(func(r *agentRequest) { r.Username = "admin" }), want: "not a cert-manager controller"},
		{name: "not a CSR", req: with(func(r *agentRequest) { r.CSR = []byte("junk") }), want: "PEM certificate request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateAgentRequest(tc.req, "acme-prod")
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if _, ok := err.(*denial); !ok || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want denial %q", err, tc.want)
			}
		})
	}
}

func TestSignAgentLeafFromAllowlistOnly(t *testing.T) {
	now := time.Now()
	a := newAgentCA(t, now)
	csr, e := parseCSR(t, csrFor(t, rsaKey(t), "acme-prod", nil))
	if e != nil {
		t.Fatal(e)
	}
	leafPEM, e := signAgentLeaf(csr, "acme-prod", 365*24*time.Hour, a.active, now)
	if e != nil {
		t.Fatal(e)
	}
	b, _ := pem.Decode(leafPEM)
	leaf, _ := x509.ParseCertificate(b.Bytes)
	if leaf.IsCA || leaf.Subject.CommonName != "acme-prod" || fmt.Sprint(leaf.Subject.Organization) != "[OpenChoreo]" || len(leaf.DNSNames) > 0 {
		t.Fatal(leaf.Subject)
	}
	if fmt.Sprint(leaf.ExtKeyUsage) != fmt.Sprint([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) || leaf.KeyUsage&x509.KeyUsageCertSign != 0 {
		t.Fatal("leaf usages")
	}
	if leaf.NotAfter.Sub(now) > maxAgentLeafLifetime {
		t.Fatal("leaf lifetime not capped")
	}
	if !leafTrusted(leafPEM, a.Bundle(), now) {
		t.Fatal("leaf does not chain to the CA")
	}
	// A leaf never outlives its CA.
	late := a.active.cert.NotAfter.Add(-24 * time.Hour)
	leafPEM, _ = signAgentLeaf(csr, "acme-prod", 0, a.active, late)
	b, _ = pem.Decode(leafPEM)
	leaf, _ = x509.ParseCertificate(b.Bytes)
	if leaf.NotAfter.After(a.active.cert.NotAfter) {
		t.Fatal("leaf outlives its CA")
	}
}

func certificateRequest(name, issuerGroup, issuerKind string, csrPEM []byte, conditions ...any) *unstructured.Unstructured {
	u := obj(certManagerAPI, "CertificateRequest", agentNamespace, name, M{
		"issuerRef": M{"group": issuerGroup, "kind": issuerKind, "name": AgentSignerName},
		"username":  "system:serviceaccount:cozy-cert-manager:cert-manager",
		"usages":    []any{"client auth"},
		"duration":  "2160h0m0s",
		"request":   base64.StdEncoding.EncodeToString(csrPEM),
	})
	u.SetAnnotations(map[string]string{"cert-manager.io/certificate-name": agentCertificateName})
	if len(conditions) > 0 {
		u.Object["status"] = M{"conditions": conditions}
	}
	return u
}

func conditionStatus(u *unstructured.Unstructured, t string) string {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, v := range conditions {
		if c := v.(map[string]any); c["type"] == t {
			return fmt.Sprint(c["status"])
		}
	}
	return ""
}

func TestSignAgentRequests(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	a := newAgentCA(t, now)
	good := csrFor(t, rsaKey(t), "acme-prod", nil)
	bad := csrFor(t, rsaKey(t), "acme-prod", func(r *x509.CertificateRequest) { r.DNSNames = []string{"cluster-gateway"} })
	listKinds := map[schema.GroupVersionResource]string{gvr(certManagerAPI, "certificaterequests"): "CertificateRequestList"}
	c := &Cluster{Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds,
		certificateRequest("good", AgentSignerGroup, AgentSignerKind, good),
		certificateRequest("bad", AgentSignerGroup, AgentSignerKind, bad),
		certificateRequest("foreign", "cert-manager.io", "Issuer", good),
		certificateRequest("done", AgentSignerGroup, AgentSignerKind, good, M{"type": "Ready", "status": "True", "reason": "Issued"}),
		certificateRequest("approved-bad", AgentSignerGroup, AgentSignerKind, bad, M{"type": "Approved", "status": "True", "reason": "Other"}),
	)}
	signed, e := signAgentRequests(ctx, c, "acme-prod", a, now)
	if e != nil || signed != 1 {
		t.Fatalf("signed=%d err=%v", signed, e)
	}
	get := func(name string) *unstructured.Unstructured {
		u, err := c.get(ctx, certManagerAPI, "certificaterequests", agentNamespace, name)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	u := get("good")
	if conditionStatus(u, "Approved") != "True" || conditionStatus(u, "Ready") != "True" {
		t.Fatal(u.Object["status"])
	}
	certificate, _, _ := unstructured.NestedString(u.Object, "status", "certificate")
	leaf, _ := base64.StdEncoding.DecodeString(certificate)
	caField, _, _ := unstructured.NestedString(u.Object, "status", "ca")
	caPEM, _ := base64.StdEncoding.DecodeString(caField)
	if !leafTrusted(leaf, a.Bundle(), now) || string(caPEM) != string(a.active.certPEM) {
		t.Fatal("issued leaf does not chain to the signing CA")
	}
	if u = get("bad"); conditionStatus(u, "Denied") != "True" || conditionStatus(u, "Approved") != "" || conditionStatus(u, "Ready") != "False" {
		t.Fatal(u.Object["status"])
	}
	if _, found, _ := unstructured.NestedString(u.Object, "status", "certificate"); found {
		t.Fatal("denied request carries a certificate")
	}
	if u = get("approved-bad"); conditionStatus(u, "Ready") != "False" {
		t.Fatal("request approved by someone else was signed outside the allowlist")
	}
	if u = get("foreign"); u.Object["status"] != nil {
		t.Fatal("request of another issuer touched")
	}
	if _, found, _ := unstructured.NestedString(get("done").Object, "status", "certificate"); found {
		t.Fatal("settled request re-signed")
	}
	// Settled requests are left alone on the next pass.
	if signed, e = signAgentRequests(ctx, c, "acme-prod", a, now); e != nil || signed != 0 {
		t.Fatalf("second pass signed=%d err=%v", signed, e)
	}
}

func TestDataPlaneReleaseUsesOperatorSigner(t *testing.T) {
	for _, ch := range tierCharts {
		hr := deliveryRelease("tenant-acme-prod", ch, "", M{})
		renderers, found, _ := unstructured.NestedSlice(hr.Object, "spec", "postRenderers")
		if ch.Name != "openchoreo-data-plane" {
			if found {
				t.Fatalf("%s has post-renderers", ch.Name)
			}
			continue
		}
		raw := fmt.Sprint(renderers)
		for _, want := range []string{agentCertificateName, `"group":"aep.aenix.io","kind":"AgentSigner","name":"agent"`, "$patch: delete", "name: " + agentChartIssuer} {
			if !strings.Contains(raw, want) {
				t.Fatalf("post-renderer lacks %q: %s", want, raw)
			}
		}
	}
}

func TestOperatorMayApproveOnlyItsSigner(t *testing.T) {
	approvals := 0
	for _, r := range operatorRules() {
		rule := r.(M)
		if fmt.Sprint(rule["resources"]) == "[signers]" {
			approvals++
			if fmt.Sprint(rule["resourceNames"]) != "[agentsigners.aep.aenix.io/openchoreo-data-plane.agent]" || fmt.Sprint(rule["verbs"]) != "[approve]" {
				t.Fatal(rule)
			}
		}
	}
	if approvals != 1 {
		t.Fatal("operator ClusterRole must approve the agent signer")
	}
	for _, r := range roleScopes("acme")[agentNamespace] {
		rule := r.(M)
		verbs := fmt.Sprint(rule["verbs"])
		if strings.Contains(verbs, "delete") && fmt.Sprint(rule["resourceNames"]) != "["+agentTrustSecret+"]" {
			t.Fatalf("delete beyond the legacy CA Secret: %v", rule)
		}
	}
}

func TestLegacyAgentCAKeyRemovedAfterSignerServes(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	o := organization()
	a := newAgentCA(t, now)
	legacy := secretObject(agentNamespace, agentTrustSecret, a.Signing())
	legacy.Object["type"] = "kubernetes.io/tls"
	legacy.SetLabels(map[string]string{OwnerLabel: string(o.UID)})
	csr, _ := parseCSR(t, csrFor(t, rsaKey(t), "acme-prod", nil))
	leafPEM, _ := signAgentLeaf(csr, "acme-prod", 0, a.active, now)
	leaf := secretObject(agentNamespace, agentLeafSecret, map[string][]byte{"tls.crt": leafPEM})
	release := func(postRenderers bool) *unstructured.Unstructured {
		hr := deliveryRelease(TenantNamespace("acme", "prod"), tierCharts[2], "", M{})
		if !postRenderers {
			delete(hr.Object["spec"].(M), "postRenderers")
		}
		hr.Object["status"] = M{"conditions": []any{M{"type": "Ready", "status": "True"}}}
		return hr
	}
	for _, tc := range []struct {
		name          string
		postRenderers bool
		leafIssuer    string
		removed       bool
	}{
		{name: "release not yet upgraded", leafIssuer: AgentSignerGroup},
		{name: "agent still on the chart CA issuer", postRenderers: true, leafIssuer: "cert-manager.io"},
		{name: "signer served the agent", postRenderers: true, leafIssuer: AgentSignerGroup, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := leaf.DeepCopy()
			l.SetAnnotations(map[string]string{"cert-manager.io/issuer-group": tc.leafIssuer, "cert-manager.io/issuer-kind": AgentSignerKind})
			tierCluster := &Cluster{Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), legacy.DeepCopy(), l)}
			mgmt := &Cluster{Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), release(tc.postRenderers))}
			s := &session{r: &Reconciler{Management: mgmt}, o: o}
			still, e := s.agentTrust(ctx, tierCluster, "prod", a)
			if e != nil {
				t.Fatal(e)
			}
			got, e := tierCluster.get(ctx, "v1", "secrets", agentNamespace, agentTrustSecret)
			if e != nil {
				t.Fatal(e)
			}
			data, _ := secretData(got)
			secretType, _, _ := unstructured.NestedString(got.Object, "type")
			if !tc.removed {
				if !still || len(data["tls.key"]) == 0 {
					t.Fatal("legacy CA Secret replaced before the signer served the agent")
				}
				return
			}
			if still || len(data["tls.key"]) > 0 || secretType != "Opaque" || string(data["ca.crt"]) != string(a.Bundle()) {
				t.Fatalf("still=%v type=%s keys=%v", still, secretType, len(data))
			}
		})
	}
}

func TestFreshTierReceivesOnlyCACertificates(t *testing.T) {
	ctx := context.Background()
	o := organization()
	a := newAgentCA(t, time.Now())
	tierCluster := &Cluster{Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}
	s := &session{r: &Reconciler{Management: &Cluster{Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}}, o: o}
	if still, e := s.agentTrust(ctx, tierCluster, "prod", a); e != nil || still {
		t.Fatal(still, e)
	}
	got, e := tierCluster.get(ctx, "v1", "secrets", agentNamespace, agentTrustSecret)
	if e != nil {
		t.Fatal(e)
	}
	data, _ := secretData(got)
	if len(data) != 1 || strings.Contains(string(data["ca.crt"]), "PRIVATE KEY") {
		t.Fatal("tier cluster received more than CA certificates")
	}
}
