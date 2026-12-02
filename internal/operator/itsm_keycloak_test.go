package operator

import (
	"context"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func itsmKeycloakSession(t *testing.T, f *fakeKeycloak) *session {
	t.Helper()
	s := keycloakClientSession(t, f)
	s.o.Spec.ITSM = itsmSpec()
	s.r.Options.ITSMAEPAudience = "aep-change"
	return s
}

func TestKeycloakITSMClient(t *testing.T) {
	f := newFakeKeycloak()
	s := itsmKeycloakSession(t, f)
	ctx := context.Background()
	for range 2 {
		if err := s.keycloakClients(ctx); err != nil {
			t.Fatal(err)
		}
	}
	c := f.byClientID("aep-itsm-acme")
	if c == nil || !c.ServiceAccountsEnabled || c.StandardFlowEnabled || c.PublicClient || c.DirectAccessGrantsEnabled || c.Attributes[KeycloakClientOwnerAttribute] != "acme" {
		t.Fatalf("itsm client %+v", c)
	}
	// The change service reads the groups and, when configured, the audience.
	if !slices.Contains(f.defaultScopes[c.ID], "scope-groups") {
		t.Fatalf("groups scope %v", f.defaultScopes[c.ID])
	}
	audience := 0
	for _, m := range c.ProtocolMappers {
		if m.ProtocolMapper == "oidc-audience-mapper" {
			audience++
			if m.Config["included.custom.audience"] != "aep-change" || m.Config["access.token.claim"] != "true" {
				t.Fatalf("audience mapper %+v", m)
			}
		}
	}
	if audience != 1 {
		t.Fatalf("%d audience mappers", audience)
	}
	if len(f.groups) != 1 || f.groups[0].Name != "aep-acme-itsm" || !slices.Equal(f.members["sa-"+c.ID], []string{"group-aep-acme-itsm"}) {
		t.Fatalf("groups %+v members %v", f.groups, f.members)
	}
	u, data := clientSecretData(t, s.r.Management, "itsm-acme", "aep-itsm-acme-client")
	if data["client-id"] != "aep-itsm-acme" || data["client-secret"] != f.secrets[c.ID] || data["token-url"] != s.tokenURL() || u.GetLabels()[OwnerLabel] != "org-uid" || u.GetLabels()[KeycloakClientLabel] != "aep-itsm-acme" {
		t.Fatalf("client secret %v %v", u.GetLabels(), data["client-id"])
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "itsm-acme")
	if err != nil || ns.GetLabels()[ITSMNamespaceLabel] != "true" {
		t.Fatal("bridge namespace", err)
	}
	// A changed audience corrects the mapper in place.
	s.r.Options.ITSMAEPAudience = "change-api"
	if err = s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	for _, m := range f.byClientID("aep-itsm-acme").ProtocolMappers {
		if m.ProtocolMapper == "oidc-audience-mapper" && m.Config["included.custom.audience"] != "change-api" {
			t.Fatalf("audience not updated: %+v", m)
		}
	}

	// Removing spec.itsm removes the owned client and its Secret.
	s.o.Spec.ITSM = nil
	if err = s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	if f.byClientID("aep-itsm-acme") != nil {
		t.Fatal("itsm client kept")
	}
	if _, err = s.r.Management.get(ctx, "v1", "secrets", "itsm-acme", "aep-itsm-acme-client"); !apierrors.IsNotFound(err) {
		t.Fatal("client secret kept", err)
	}
}

// The hand-installed bridges have a hand-made client and its secret in the
// credentials Secret: the client is adopted with its secret, and an
// unlabelled Secret of the same name is adopted keeping its other keys.
func TestKeycloakITSMAdoptsHandMade(t *testing.T) {
	f := newFakeKeycloak()
	f.add(kcClient{ClientID: "aep-itsm-acme", Enabled: true, Protocol: "openid-connect", ClientAuthenticatorType: "client-secret", ServiceAccountsEnabled: true}, "hand-made")
	s := itsmKeycloakSession(t, f)
	ctx := context.Background()
	if _, err := s.r.Management.resource("v1", "namespaces", "").Create(ctx, obj("v1", "Namespace", "", "itsm-acme", nil), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	hand := secretObject("itsm-acme", "aep-itsm-acme-client", map[string][]byte{"client-secret": []byte("hand-made"), "note": []byte("kept")})
	if _, err := s.r.Management.resource("v1", "secrets", "itsm-acme").Create(ctx, hand, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	c := f.byClientID("aep-itsm-acme")
	if f.secrets[c.ID] != "hand-made" || c.Attributes[KeycloakClientOwnerAttribute] != "acme" {
		t.Fatalf("adopted client %+v", c)
	}
	u, data := clientSecretData(t, s.r.Management, "itsm-acme", "aep-itsm-acme-client")
	if data["client-secret"] != "hand-made" || data["note"] != "kept" || u.GetLabels()[OwnerLabel] != "org-uid" {
		t.Fatalf("adopted secret %v %v", u.GetLabels(), data)
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "itsm-acme")
	if err != nil || len(ns.GetLabels()) != 0 {
		t.Fatal("existing namespace adopted", err)
	}
}

// A Secret of another organization in the bridge namespace is never adopted.
func TestKeycloakITSMRefusesForeignSecret(t *testing.T) {
	f := newFakeKeycloak()
	s := itsmKeycloakSession(t, f)
	ctx := context.Background()
	foreign := secretObject("itsm-acme", "aep-itsm-acme-client", map[string][]byte{"client-secret": []byte("theirs")})
	foreign.SetLabels(map[string]string{OwnerLabel: "other-uid"})
	if _, err := s.r.Management.resource("v1", "secrets", "itsm-acme").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.keycloakClients(ctx); err == nil {
		t.Fatal("foreign Secret overwritten")
	}
}
