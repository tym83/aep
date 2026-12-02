package operator

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// secretsAccessFixture is a control plane with an unsealed OpenBao and a
// Keycloak whose clients the operator manages.
func secretsAccessFixture(t *testing.T) (*cpFixture, *fakeKeycloak) {
	t.Helper()
	f := newCPFixture(t)
	kc := newFakeKeycloak()
	server := httptest.NewServer(kc)
	t.Cleanup(server.Close)
	o := &f.r.Options
	o.KeycloakEnabled, o.KeycloakManageClients = true, true
	o.KeycloakURL, o.KeycloakRealm, o.KeycloakCredentialsSecret = server.URL, "acme", "aep-system/keycloak-admin"
	f.secret(f.mgmtKube, "aep-system", "keycloak-admin", corev1.SecretTypeOpaque, map[string][]byte{"username": []byte("admin"), "password": []byte("pw")})
	_ = f.secretsStep()
	f.markReady(f.mgmtDyn, appsAPI, "openbaos", cpNS, OpenBaoApplication)
	if err := f.secretsStep(); err != nil {
		t.Fatal(err)
	}
	setControlPlaneCondition(f.cp, "SecretsReady", true, "Reconciled", "unsealed")
	return f, kc
}

func TestControlPlaneSecretsAccess(t *testing.T) {
	f, kc := secretsAccessFixture(t)
	// With OIDC sign-in the OpenBao UI is served.
	app, err := f.mgmt.get(f.ctx, appsAPI, "openbaos", cpNS, OpenBaoApplication)
	if err != nil || !reflect.DeepEqual(app.Object["spec"], M{"external": false, "ui": true}) {
		t.Fatal(err, app)
	}
	s := f.r.session(f.cp)
	for range 2 {
		if err := s.secretsAccess(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	client := kc.byClientID("aep-openbao-default")
	if client == nil || client.PublicClient || client.ClientAuthenticatorType != "client-secret" || !client.StandardFlowEnabled ||
		client.DirectAccessGrantsEnabled || client.ServiceAccountsEnabled || client.Attributes[KeycloakClientControlPlaneAttribute] != "default" ||
		client.Attributes[KeycloakClientOwnerAttribute] != "" {
		t.Fatalf("%+v", client)
	}
	if !slices.Equal(client.RedirectURIs, []string{"http://localhost:8250/oidc/callback", "http://127.0.0.1:8250/oidc/callback", "https://secrets.cp.example.com/ui/vault/auth/oidc/oidc/callback"}) {
		t.Fatal(client.RedirectURIs)
	}
	if !slices.Contains(kc.defaultScopes[client.ID], "scope-groups") {
		t.Fatal("the OpenBao client does not receive the groups claim", kc.defaultScopes)
	}
	_, auths, _, writes := f.bao.state()
	config := writes["auth/oidc/config"]
	if auths["oidc/"]["type"] != "oidc" || config["oidc_discovery_url"] != "https://id.example.com/realms/aep" ||
		config["oidc_client_id"] != "aep-openbao-default" || config["oidc_client_secret"] != kc.secrets[client.ID] {
		t.Fatal(auths, config)
	}
	ingress, err := f.mgmt.get(f.ctx, "networking.k8s.io/v1", "ingresses", cpNS, SecretsIngress)
	if err != nil || ingress.GetLabels()[ControlPlaneLabel] != "cp-uid" || ingress.GetAnnotations()["cert-manager.io/cluster-issuer"] != "letsencrypt-prod" {
		t.Fatal(err, ingress)
	}
	spec := ingress.Object["spec"].(map[string]any)
	if !reflect.DeepEqual(spec["tls"], []any{map[string]any{"hosts": []any{"secrets.cp.example.com"}, "secretName": "aep-cp-secrets-tls"}}) ||
		!strings.Contains(stringify(spec["rules"]), "openbao-secrets") || !strings.Contains(stringify(spec["rules"]), "8200") {
		t.Fatal(spec)
	}
	// Only the controller of the ingress class reaches OpenBao this way.
	policy, err := f.mgmt.get(f.ctx, "cilium.io/v2", "ciliumclusterwidenetworkpolicies", "", "aep-cp-default-openbao-ingress")
	if err != nil || !reflect.DeepEqual(policy.Object["spec"], M{"endpointSelector": M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": cpNS, "k8s:app.kubernetes.io/name": "openbao"}},
		"ingress": []any{M{"fromEndpoints": []any{M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": "tenant-root", "k8s:app.kubernetes.io/name": "ingress-nginx"}}}, "toPorts": []any{M{"ports": []any{M{"port": "8200", "protocol": "TCP"}}}}}}}) {
		t.Fatal(err, policy)
	}
	if f.cp.Status.Endpoints.Secrets != "https://secrets.cp.example.com" || !strings.Contains(s.secretsAccessMessage, "aep-openbao-default") {
		t.Fatal(f.cp.Status.Endpoints, s.secretsAccessMessage)
	}
	if kc.generated != 1 {
		t.Fatal("the client secret was regenerated", kc.generated)
	}
	// Deleting the control plane removes its client and no other.
	kc.add(kcClient{ClientID: "aep-openbao-other", Attributes: map[string]string{KeycloakClientControlPlaneAttribute: "other"}}, "s")
	if err := s.deleteSecretsAccess(f.ctx); err != nil {
		t.Fatal(err)
	}
	if kc.byClientID("aep-openbao-default") != nil || kc.byClientID("aep-openbao-other") == nil {
		t.Fatal("deletion removed the wrong clients")
	}
}

func TestControlPlaneSecretsAccessRefusesForeignClient(t *testing.T) {
	f, kc := secretsAccessFixture(t)
	kc.add(kcClient{ClientID: "aep-openbao-default", Attributes: map[string]string{KeycloakClientOwnerAttribute: "acme"}}, "theirs")
	err := f.r.session(f.cp).secretsAccess(f.ctx)
	if err == nil || !strings.Contains(err.Error(), "belongs to organization acme") || strings.Contains(err.Error(), "theirs") {
		t.Fatal(err)
	}
	if _, auths, _, _ := f.bao.state(); auths["oidc/"] != nil {
		t.Fatal("OpenBao was configured with a foreign client")
	}
}

func TestControlPlaneSecretsAccessWaitsAndDisabled(t *testing.T) {
	f, _ := secretsAccessFixture(t)
	setControlPlaneCondition(f.cp, "SecretsReady", false, "Pending", "sealed")
	var waiting *pendingError
	if err := f.r.session(f.cp).secretsAccess(f.ctx); !errors.As(err, &waiting) || !strings.Contains(err.Error(), "SecretsReady") {
		t.Fatal(err)
	}
	f.r.Options.KeycloakManageClients = false
	f.cp.Status.Endpoints.Secrets = "https://secrets.cp.example.com"
	s := f.r.session(f.cp)
	if err := s.secretsAccess(f.ctx); err != nil || !strings.Contains(s.secretsAccessMessage, "break-glass root token") || f.cp.Status.Endpoints.Secrets != "" {
		t.Fatal(err, s.secretsAccessMessage, f.cp.Status.Endpoints)
	}
	if _, auths, _, _ := f.bao.state(); auths["oidc/"] != nil {
		t.Fatal("OIDC configured without Keycloak client management")
	}
}

// With a TLS Secret from spec.ingress.tlsSecretRef the secrets host uses it.
func TestSecretsIngressTLSSecret(t *testing.T) {
	u := secretsIngress(ControlPlaneIngressSettings{Namespace: cpNS, ClassName: "tenant-root", TLSSecret: "wildcard"}, "secrets.cp.example.com")
	if len(u.GetAnnotations()) != 0 || !strings.Contains(stringify(u.Object["spec"]), "wildcard") {
		t.Fatal(u.Object)
	}
}

func stringify(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}
