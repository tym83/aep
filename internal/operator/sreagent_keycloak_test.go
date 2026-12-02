package operator

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func sreAgentKeycloakSession(t *testing.T, f *fakeKeycloak) *session {
	t.Helper()
	s := keycloakClientSession(t, f)
	s.o.Spec.SREAgent = sreAgentSpec()
	return s
}

func TestKeycloakSREAgentClient(t *testing.T) {
	f := newFakeKeycloak()
	s := sreAgentKeycloakSession(t, f)
	ctx := context.Background()
	for range 2 {
		if err := s.keycloakClients(ctx); err != nil {
			t.Fatal(err)
		}
	}
	c := f.byClientID("aep-acme-sre-agent")
	if c == nil || !c.ServiceAccountsEnabled || c.StandardFlowEnabled || c.PublicClient || c.DirectAccessGrantsEnabled || c.Attributes[KeycloakClientOwnerAttribute] != "acme" {
		t.Fatalf("sreAgent client %+v", c)
	}
	if len(f.defaultScopes[c.ID]) != 0 {
		t.Fatal("unexpected scopes", f.defaultScopes[c.ID])
	}
	claim := false
	for _, m := range c.ProtocolMappers {
		if m.Name == "aep-client-id" && m.Config["claim.name"] == "client_id" && m.Config["claim.value"] == "aep-acme-sre-agent" && m.Config["access.token.claim"] == "true" {
			claim = true
		}
	}
	if !claim {
		t.Fatal("missing verified client_id mapper")
	}
	audience := 0
	for _, m := range c.ProtocolMappers {
		if m.ProtocolMapper == "oidc-audience-mapper" {
			audience++
			if m.Config["included.custom.audience"] != "aep-mcp" || m.Config["access.token.claim"] != "true" {
				t.Fatalf("audience mapper %+v", m)
			}
		}
	}
	if audience != 1 {
		t.Fatalf("%d audience mappers", audience)
	}
	if len(f.groups) != 0 {
		t.Fatal("unexpected groups", f.groups)
	}
	u, data := clientSecretData(t, s.r.Management, "aep-acme", "aep-acme-sre-agent-client")
	if data["client-id"] != "aep-acme-sre-agent" || data["client-secret"] != f.secrets[c.ID] || data["token-url"] != s.tokenURL() || u.GetLabels()[OwnerLabel] != "org-uid" || u.GetLabels()[KeycloakClientLabel] != "aep-acme-sre-agent" {
		t.Fatalf("client secret %v %v", u.GetLabels(), data["client-id"])
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme")
	if err != nil || ns.GetLabels()[OwnerLabel] != "org-uid" || ns.GetLabels()[SREAgentLabel] != "" {
		t.Fatal("agent namespace", err)
	}

	// Removing spec.sreAgent removes the owned client and its Secret.
	s.o.Spec.SREAgent = nil
	if err = s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	if f.byClientID("aep-acme-sre-agent") != nil {
		t.Fatal("sreAgent client kept")
	}
	if _, err = s.r.Management.get(ctx, "v1", "secrets", "aep-acme", "aep-acme-sre-agent-client"); !apierrors.IsNotFound(err) {
		t.Fatal("client secret kept", err)
	}
}

// The hand-installed agents have a hand-made client and its secret in the
// credentials Secret: the client is adopted with its secret, and an
// unlabelled Secret of the same name is adopted keeping its other keys.
func TestKeycloakSREAgentAdoptsHandMade(t *testing.T) {
	f := newFakeKeycloak()
	f.add(kcClient{ClientID: "aep-acme-sre-agent", Enabled: true, Protocol: "openid-connect", ClientAuthenticatorType: "client-secret", ServiceAccountsEnabled: true}, "hand-made")
	s := sreAgentKeycloakSession(t, f)
	ctx := context.Background()
	if _, err := s.r.Management.resource("v1", "namespaces", "").Create(ctx, obj("v1", "Namespace", "", "aep-acme", nil), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	hand := secretObject("aep-acme", "aep-acme-sre-agent-client", map[string][]byte{"client-secret": []byte("hand-made"), "note": []byte("kept")})
	if _, err := s.r.Management.resource("v1", "secrets", "aep-acme").Create(ctx, hand, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	c := f.byClientID("aep-acme-sre-agent")
	if f.secrets[c.ID] != "hand-made" || c.Attributes[KeycloakClientOwnerAttribute] != "acme" {
		t.Fatalf("adopted client %+v", c)
	}
	u, data := clientSecretData(t, s.r.Management, "aep-acme", "aep-acme-sre-agent-client")
	if data["client-secret"] != "hand-made" || data["note"] != "kept" || u.GetLabels()[OwnerLabel] != "org-uid" {
		t.Fatalf("adopted secret %v %v", u.GetLabels(), data)
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme")
	if err != nil || len(ns.GetLabels()) != 0 {
		t.Fatal("existing namespace adopted", err)
	}
}

// A Secret of another organization in the agent namespace is never adopted.
func TestKeycloakSREAgentRefusesForeignSecret(t *testing.T) {
	f := newFakeKeycloak()
	s := sreAgentKeycloakSession(t, f)
	ctx := context.Background()
	foreign := secretObject("aep-acme", "aep-acme-sre-agent-client", map[string][]byte{"client-secret": []byte("theirs")})
	foreign.SetLabels(map[string]string{OwnerLabel: "other-uid"})
	if _, err := s.r.Management.resource("v1", "secrets", "aep-acme").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.keycloakClients(ctx); err == nil {
		t.Fatal("foreign Secret overwritten")
	}
}
