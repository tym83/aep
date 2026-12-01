package operator

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"time"

	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Agent certificates in a tier cluster are requested by cert-manager and
// signed by the operator with the CA held on management. The data plane
// chart's Certificate is pointed (through a Flux post-renderer) at an
// AgentSigner issuer that no in-cluster controller serves; the operator
// approves or denies each CertificateRequest for it against a fixed
// allowlist and writes the signed leaf into its status.
const (
	certManagerAPI = "cert-manager.io/v1"
	// AgentSignerGroup and AgentSignerKind name the issuer kind the operator
	// serves. The CRD only exists so cert-manager can resolve the signer name.
	AgentSignerGroup    = "aep.aenix.io"
	AgentSignerKind     = "AgentSigner"
	agentSignerResource = "agentsigners"
	AgentSignerName     = "agent"
	// agentNamespace holds the cluster agent, its Certificate and requests.
	agentNamespace = "openchoreo-data-plane"
	// Names rendered by the openchoreo-data-plane chart.
	agentCertificateName = "cluster-agent-dataplane-tls"
	agentChartIssuer     = "cluster-agent-dataplane-ca-issuer"
	agentLeafSecret      = "cluster-agent-tls"
	// agentTrustSecret holds only CA certificates in the tier cluster.
	agentTrustSecret  = "aep-agent-ca"
	agentOrganization = "OpenChoreo"
)

// agentSignerApproval is the cert-manager signer name the operator may approve.
var agentSignerApproval = agentSignerResource + "." + AgentSignerGroup + "/" + agentNamespace + "." + AgentSignerName

var (
	oidKeyUsage         = asn1.ObjectIdentifier{2, 5, 29, 15}
	oidExtKeyUsage      = asn1.ObjectIdentifier{2, 5, 29, 37}
	oidBasicConstraints = asn1.ObjectIdentifier{2, 5, 29, 19}
	oidClientAuth       = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 2}
)

// agentDataPlanePostRenderer points the chart's agent Certificate at the
// operator's signer and removes the chart's CA Issuer, which needs a CA key
// in the tier cluster.
func agentDataPlanePostRenderer() []any {
	issuerRef := fmt.Sprintf(`[{"op":"replace","path":"/spec/issuerRef","value":{"group":%q,"kind":%q,"name":%q}}]`, AgentSignerGroup, AgentSignerKind, AgentSignerName)
	deleteIssuer := "$patch: delete\napiVersion: cert-manager.io/v1\nkind: Issuer\nmetadata:\n  name: " + agentChartIssuer + "\n"
	return []any{M{"kustomize": M{"patches": []any{
		M{"target": M{"group": "cert-manager.io", "version": "v1", "kind": "Certificate", "name": agentCertificateName}, "patch": issuerRef},
		M{"target": M{"group": "cert-manager.io", "version": "v1", "kind": "Issuer", "name": agentChartIssuer}, "patch": deleteIssuer},
	}}}}
}

// denial is a request outside the allowlist.
type denial struct{ reason string }

func (d *denial) Error() string { return d.reason }

func deny(format string, a ...any) error { return &denial{fmt.Sprintf(format, a...)} }

// agentRequest is the part of a cert-manager CertificateRequest the signer reads.
type agentRequest struct {
	Certificate string // cert-manager.io/certificate-name annotation
	Username    string
	IsCA        bool
	Usages      []string
	Duration    time.Duration
	CSR         []byte
}

// validateAgentRequest enforces the allowlist for the agent of plane: the
// chart's Certificate requested by cert-manager, subject CN=<plane>,
// O=OpenChoreo, client authentication only, no SANs, no CA.
func validateAgentRequest(r agentRequest, plane string) (*x509.CertificateRequest, error) {
	if r.Certificate != agentCertificateName {
		return nil, deny("request is not for Certificate %s", agentCertificateName)
	}
	sa, ok := strings.CutPrefix(r.Username, "system:serviceaccount:")
	if !ok || !strings.HasSuffix(sa, ":cert-manager") || strings.Count(sa, ":") != 1 {
		return nil, deny("requester %q is not a cert-manager controller", r.Username)
	}
	if r.IsCA {
		return nil, deny("CA certificates are not issued")
	}
	clientAuth := false
	for _, u := range r.Usages {
		switch u {
		case "client auth":
			clientAuth = true
		case "digital signature", "key encipherment":
		default:
			return nil, deny("usage %q is not allowed", u)
		}
	}
	if !clientAuth {
		return nil, deny("usage client auth is required")
	}
	b, _ := pem.Decode(r.CSR)
	if b == nil || b.Type != "CERTIFICATE REQUEST" {
		return nil, deny("request is not a PEM certificate request")
	}
	csr, e := x509.ParseCertificateRequest(b.Bytes)
	if e != nil {
		return nil, deny("unparsable certificate request: %v", e)
	}
	if e = csr.CheckSignature(); e != nil {
		return nil, deny("certificate request signature: %v", e)
	}
	s := csr.Subject
	if s.CommonName != plane {
		return nil, deny("common name %q, want %q", s.CommonName, plane)
	}
	if len(s.Organization) != 1 || s.Organization[0] != agentOrganization {
		return nil, deny("organization %v, want [%s]", s.Organization, agentOrganization)
	}
	if len(s.OrganizationalUnit)+len(s.Country)+len(s.Province)+len(s.Locality)+len(s.StreetAddress)+len(s.PostalCode)+len(s.ExtraNames) > 0 || s.SerialNumber != "" {
		return nil, deny("unexpected subject attributes in %q", s.String())
	}
	if n := len(csr.DNSNames) + len(csr.IPAddresses) + len(csr.EmailAddresses) + len(csr.URIs); n > 0 {
		return nil, deny("subject alternative names are not allowed")
	}
	for _, ext := range csr.Extensions {
		switch {
		case ext.Id.Equal(oidBasicConstraints):
			var bc struct {
				IsCA bool `asn1:"optional"`
			}
			if _, err := asn1.Unmarshal(ext.Value, &bc); err != nil || bc.IsCA {
				return nil, deny("CA basic constraints are not allowed")
			}
		case ext.Id.Equal(oidExtKeyUsage):
			var oids []asn1.ObjectIdentifier
			if _, err := asn1.Unmarshal(ext.Value, &oids); err != nil {
				return nil, deny("unparsable extended key usage")
			}
			for _, o := range oids {
				if !o.Equal(oidClientAuth) {
					return nil, deny("extended key usage %v is not allowed", o)
				}
			}
		case ext.Id.Equal(oidKeyUsage):
			var bits asn1.BitString
			if _, err := asn1.Unmarshal(ext.Value, &bits); err != nil {
				return nil, deny("unparsable key usage")
			}
			// Bit 0 digitalSignature and bit 2 keyEncipherment only.
			for i := 0; i < bits.BitLength; i++ {
				if bits.At(i) == 1 && i != 0 && i != 2 {
					return nil, deny("key usage bit %d is not allowed", i)
				}
			}
		case ext.Critical:
			return nil, deny("critical extension %v is not allowed", ext.Id)
		}
	}
	switch k := csr.PublicKey.(type) {
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return nil, deny("RSA key shorter than 2048 bits")
		}
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() {
			return nil, deny("ECDSA curve %s is not allowed", k.Curve.Params().Name)
		}
	case ed25519.PublicKey:
	default:
		return nil, deny("public key type %T is not allowed", csr.PublicKey)
	}
	return csr, nil
}

// signAgentLeaf issues the agent leaf for a validated request. Its fields come
// from the allowlist, never from the request; its lifetime is capped at
// maxAgentLeafLifetime and the signing CA's expiry.
func signAgentLeaf(csr *x509.CertificateRequest, plane string, duration time.Duration, ca *caPair, now time.Time) ([]byte, error) {
	if duration <= 0 || duration > maxAgentLeafLifetime {
		duration = maxAgentLeafLifetime
	}
	serial, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if e != nil {
		return nil, e
	}
	usage := x509.KeyUsageDigitalSignature
	if _, ok := csr.PublicKey.(*rsa.PublicKey); ok {
		usage |= x509.KeyUsageKeyEncipherment
	}
	t := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: plane, Organization: []string{agentOrganization}}, NotBefore: now.Add(-caBackdate), NotAfter: now.Add(duration), KeyUsage: usage, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, BasicConstraintsValid: true}
	if t.NotAfter.After(ca.cert.NotAfter) {
		t.NotAfter = ca.cert.NotAfter
	}
	der, e := x509.CreateCertificate(rand.Reader, t, ca.cert, csr.PublicKey, ca.key)
	if e != nil {
		return nil, e
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// requestFromObject reads a CertificateRequest; ok is false when it is not
// addressed to the agent signer.
func requestFromObject(u *unstructured.Unstructured) (agentRequest, bool, error) {
	group, _, _ := unstructured.NestedString(u.Object, "spec", "issuerRef", "group")
	kind, _, _ := unstructured.NestedString(u.Object, "spec", "issuerRef", "kind")
	name, _, _ := unstructured.NestedString(u.Object, "spec", "issuerRef", "name")
	if group != AgentSignerGroup || kind != AgentSignerKind || name != AgentSignerName {
		return agentRequest{}, false, nil
	}
	r := agentRequest{Certificate: u.GetAnnotations()["cert-manager.io/certificate-name"]}
	r.Username, _, _ = unstructured.NestedString(u.Object, "spec", "username")
	r.IsCA, _, _ = unstructured.NestedBool(u.Object, "spec", "isCA")
	r.Usages, _, _ = unstructured.NestedStringSlice(u.Object, "spec", "usages")
	if d, _, _ := unstructured.NestedString(u.Object, "spec", "duration"); d != "" {
		parsed, e := time.ParseDuration(d)
		if e != nil {
			return r, true, deny("invalid duration %q", d)
		}
		r.Duration = parsed
	}
	request, _, _ := unstructured.NestedString(u.Object, "spec", "request")
	csr, e := base64.StdEncoding.DecodeString(request)
	if e != nil {
		return r, true, deny("request is not base64")
	}
	r.CSR = csr
	return r, true, nil
}

// requestSettled reports a request that needs no further action: denied,
// failed or already issued.
func requestSettled(u *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, v := range conditions {
		c, _ := v.(map[string]any)
		switch {
		case c["type"] == "Denied" && c["status"] == "True":
			return true
		case c["type"] == "Ready" && (c["status"] == "True" || c["reason"] == "Failed" || c["reason"] == "Denied"):
			return true
		}
	}
	return false
}

func requestCondition(t, status, reason, message string, now time.Time) any {
	return M{"type": t, "status": status, "reason": reason, "message": message, "lastTransitionTime": now.UTC().Format(time.RFC3339)}
}

// signAgentRequests approves and signs, or denies, every open agent
// CertificateRequest of a tier cluster. It returns the number signed.
func signAgentRequests(ctx context.Context, c *Cluster, plane string, ca *agentCA, now time.Time) (int, error) {
	ri := c.resource(certManagerAPI, "certificaterequests", agentNamespace)
	list, e := ri.List(ctx, metav1.ListOptions{})
	if errors.IsNotFound(e) {
		// cert-manager is not installed yet; the data plane release waits for it.
		return 0, nil
	}
	if e != nil {
		return 0, e
	}
	signed := 0
	for i := range list.Items {
		u := &list.Items[i]
		r, ours, err := requestFromObject(u)
		if !ours || requestSettled(u) {
			continue
		}
		var csr *x509.CertificateRequest
		if err == nil {
			csr, err = validateAgentRequest(r, plane)
		}
		var leaf []byte
		if err == nil {
			if leaf, err = signAgentLeaf(csr, plane, r.Duration, ca.active, now); err != nil {
				return signed, err
			}
		}
		conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		approved := false
		for _, v := range conditions {
			if m, _ := v.(map[string]any); m["type"] == "Approved" && m["status"] == "True" {
				approved = true
			}
		}
		if err != nil {
			if approved {
				// Approved by someone else: still never sign outside the allowlist.
				conditions = append(conditions, requestCondition("Ready", "False", "Failed", "AEP agent signer: "+err.Error(), now))
			} else {
				conditions = append(conditions, requestCondition("Denied", "True", "AEPAgentSignerDenied", err.Error(), now), requestCondition("Ready", "False", "Denied", err.Error(), now))
			}
			u.Object["status"] = M{"conditions": conditions, "failureTime": now.UTC().Format(time.RFC3339)}
		} else {
			if !approved {
				conditions = append(conditions, requestCondition("Approved", "True", "AEPAgentSignerApproved", "Request matches the agent certificate allowlist", now))
			}
			conditions = append(conditions, requestCondition("Ready", "True", "Issued", "Certificate signed by the AEP operator", now))
			u.Object["status"] = M{"conditions": conditions, "certificate": base64.StdEncoding.EncodeToString(leaf), "ca": base64.StdEncoding.EncodeToString(ca.active.certPEM)}
		}
		if _, e = ri.UpdateStatus(ctx, u, metav1.UpdateOptions{FieldManager: "aep-operator"}); e != nil {
			return signed, e
		}
		if err == nil {
			signed++
		}
	}
	return signed, nil
}

// agentTrust keeps aep-agent-ca in the tier cluster as a certificate-only
// Secret. A Secret written by an older operator also holds the CA key (the
// chart's CA Issuer used it); it is replaced only after the operator's signer
// has served the agent: the data plane release with the post-renderer is
// Ready and the agent Secret carries a leaf of this plane's CA issued through
// the AgentSigner. It reports whether the legacy key is still present.
func (s *session) agentTrust(ctx context.Context, c *Cluster, tier string, ca *agentCA) (bool, error) {
	secrets := c.resource("v1", "secrets", agentNamespace)
	current, e := secrets.Get(ctx, agentTrustSecret, metav1.GetOptions{})
	if e != nil && !errors.IsNotFound(e) {
		return false, e
	}
	if e == nil {
		if current.GetLabels()[OwnerLabel] != string(s.o.UID) {
			return false, fmt.Errorf("refusing to adopt Secret %s/%s without organization ownership", agentNamespace, agentTrustSecret)
		}
		secretType, _, _ := unstructured.NestedString(current.Object, "type")
		_, hasKey, _ := unstructured.NestedString(current.Object, "data", "tls.key")
		if secretType != "Opaque" || hasKey {
			served, err := s.agentSignerServed(ctx, c, tier, ca)
			if err != nil || !served {
				return true, err
			}
			// Secret.type is immutable: replace the legacy Secret.
			uid := current.GetUID()
			if err = secrets.Delete(ctx, agentTrustSecret, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !errors.IsNotFound(err) {
				return true, err
			}
		}
	}
	trust := secretObject(agentNamespace, agentTrustSecret, map[string][]byte{"ca.crt": ca.Bundle()})
	trust.Object["type"] = "Opaque"
	return false, c.apply(ctx, s.o, "secrets", trust)
}

// agentSignerServed reports that the tier's agent already runs on a leaf from
// the operator's signer, so the chart CA Issuer and its key are no longer used.
func (s *session) agentSignerServed(ctx context.Context, c *Cluster, tier string, ca *agentCA) (bool, error) {
	hr, e := s.r.Management.get(ctx, helmAPI, "helmreleases", TenantNamespace(s.o.Name, tier), "aep-openchoreo-data-plane")
	if errors.IsNotFound(e) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if renderers, _, _ := unstructured.NestedSlice(hr.Object, "spec", "postRenderers"); len(renderers) == 0 || !ready(hr) {
		return false, nil
	}
	leaf, e := c.get(ctx, "v1", "secrets", agentNamespace, agentLeafSecret)
	if errors.IsNotFound(e) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	annotations := leaf.GetAnnotations()
	if annotations["cert-manager.io/issuer-group"] != AgentSignerGroup || annotations["cert-manager.io/issuer-kind"] != AgentSignerKind {
		return false, nil
	}
	data, e := secretData(leaf)
	if e != nil {
		return false, e
	}
	return leafTrusted(data["tls.crt"], ca.Bundle(), time.Now()), nil
}

// leafTrusted reports a client leaf that chains to one of the bundle's CAs.
func leafTrusted(leafPEM, bundle []byte, now time.Time) bool {
	b, _ := pem.Decode(leafPEM)
	if b == nil {
		return false
	}
	cert, e := x509.ParseCertificate(b.Bytes)
	if e != nil {
		return false
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(bundle)
	_, e = cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return e == nil
}
