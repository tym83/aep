package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fakeKeycloak is an in-memory Keycloak admin API for clients, their
// secrets, protocol mappers and client scopes of realm acme.
type fakeKeycloak struct {
	mu            sync.Mutex
	clients       map[string]*kcClient // by internal id
	secrets       map[string]string
	defaultScopes map[string][]string
	scopes        []kcClientScope
	generated     int
	next          int
	groups        []kcGroup
	members       map[string][]string // group IDs by user ID
}

func newFakeKeycloak() *fakeKeycloak {
	return &fakeKeycloak{clients: map[string]*kcClient{}, secrets: map[string]string{}, defaultScopes: map[string][]string{}, members: map[string][]string{}}
}

func (f *fakeKeycloak) add(c kcClient, secret string) {
	f.next++
	c.ID = fmt.Sprintf("id-%d", f.next)
	f.clients[c.ID] = &c
	f.secrets[c.ID] = secret
}

func (f *fakeKeycloak) byClientID(id string) *kcClient {
	for _, c := range f.clients {
		if c.ClientID == id {
			return c
		}
	}
	return nil
}

func (f *fakeKeycloak) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/token") {
		fmt.Fprint(w, `{"access_token":"admin"}`)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/admin/realms/acme")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case parts[0] == "clients" && len(parts) == 1 && r.Method == "GET":
		out := []kcClient{}
		if c := f.byClientID(r.URL.Query().Get("clientId")); c != nil {
			out = append(out, *c)
		}
		reply(out)
	case parts[0] == "clients" && len(parts) == 1 && r.Method == "POST":
		var c kcClient
		_ = json.NewDecoder(r.Body).Decode(&c)
		if f.byClientID(c.ClientID) != nil {
			w.WriteHeader(409)
			return
		}
		f.generated++
		f.add(c, fmt.Sprintf("generated-%d", f.generated))
		w.WriteHeader(201)
	case parts[0] == "clients" && f.clients[parts[1]] == nil:
		w.WriteHeader(404)
	case parts[0] == "clients" && len(parts) == 2 && r.Method == "PUT":
		var c kcClient
		_ = json.NewDecoder(r.Body).Decode(&c)
		c.ProtocolMappers = f.clients[parts[1]].ProtocolMappers
		f.clients[parts[1]] = &c
		w.WriteHeader(204)
	case parts[0] == "clients" && len(parts) == 2 && r.Method == "DELETE":
		delete(f.clients, parts[1])
		w.WriteHeader(204)
	case parts[0] == "clients" && parts[2] == "client-secret" && r.Method == "GET":
		reply(M{"type": "secret", "value": f.secrets[parts[1]]})
	case parts[0] == "clients" && parts[2] == "client-secret" && r.Method == "POST":
		f.generated++
		f.secrets[parts[1]] = fmt.Sprintf("generated-%d", f.generated)
		reply(M{"type": "secret", "value": f.secrets[parts[1]]})
	case parts[0] == "clients" && parts[2] == "default-client-scopes" && r.Method == "PUT":
		f.defaultScopes[parts[1]] = append(f.defaultScopes[parts[1]], parts[3])
		w.WriteHeader(204)
	case parts[0] == "clients" && parts[2] == "protocol-mappers" && r.Method == "POST":
		var m kcProtocolMapper
		_ = json.NewDecoder(r.Body).Decode(&m)
		c := f.clients[parts[1]]
		f.next++
		m.ID = fmt.Sprintf("mapper-%d", f.next)
		c.ProtocolMappers = append(c.ProtocolMappers, m)
		w.WriteHeader(201)
	case parts[0] == "clients" && parts[2] == "protocol-mappers" && len(parts) == 5 && r.Method == "PUT":
		var m kcProtocolMapper
		_ = json.NewDecoder(r.Body).Decode(&m)
		c := f.clients[parts[1]]
		for i := range c.ProtocolMappers {
			if c.ProtocolMappers[i].ID == parts[4] {
				c.ProtocolMappers[i] = m
			}
		}
		w.WriteHeader(204)
	case parts[0] == "clients" && parts[2] == "service-account-user" && r.Method == "GET":
		reply(M{"id": "sa-" + parts[1]})
	case parts[0] == "groups" && r.Method == "GET":
		out := []kcGroup{}
		for _, g := range f.groups {
			if g.Name == r.URL.Query().Get("search") {
				out = append(out, g)
			}
		}
		reply(out)
	case parts[0] == "groups" && r.Method == "POST":
		var g kcGroup
		_ = json.NewDecoder(r.Body).Decode(&g)
		g.ID = "group-" + g.Name
		f.groups = append(f.groups, g)
		w.WriteHeader(201)
	case parts[0] == "users" && len(parts) == 3 && r.Method == "GET":
		out := []kcGroup{}
		for _, id := range f.members[parts[1]] {
			out = append(out, kcGroup{ID: id})
		}
		reply(out)
	case parts[0] == "users" && len(parts) == 4 && r.Method == "PUT":
		f.members[parts[1]] = append(f.members[parts[1]], parts[3])
		w.WriteHeader(204)
	case parts[0] == "client-scopes" && r.Method == "GET":
		reply(f.scopes)
	case parts[0] == "client-scopes" && r.Method == "POST":
		var sc kcClientScope
		_ = json.NewDecoder(r.Body).Decode(&sc)
		sc.ID = "scope-" + sc.Name
		f.scopes = append(f.scopes, sc)
		w.WriteHeader(201)
	default:
		w.WriteHeader(400)
	}
}

func keycloakClientSession(t *testing.T, f *fakeKeycloak) *session {
	t.Helper()
	s := integrationSession(t)
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	o := &s.r.Options
	o.KeycloakEnabled, o.KeycloakManageClients = true, true
	o.KeycloakURL, o.KeycloakRealm, o.KeycloakCredentialsSecret = server.URL, "acme", "aep-system/git"
	o.ArgoCDHostTemplate = "argocd.{{.Organization}}.example"
	o.ChangeRelease, o.ChangeNamespace, o.ChangeSecretNameTemplate = "aep-change", "aep-system", "aep-change-{org}"
	return s
}

func clientSecretData(t *testing.T, c *Cluster, ns, name string) (*unstructured.Unstructured, map[string]string) {
	t.Helper()
	u, err := c.get(context.Background(), "v1", "secrets", ns, name)
	if err != nil {
		t.Fatal(ns, name, err)
	}
	out := map[string]string{}
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	for k := range data {
		out[k] = dataValue(t, u, k)
	}
	return u, out
}

func TestKeycloakClientsCreateAndKeepSecrets(t *testing.T) {
	f := newFakeKeycloak()
	s := keycloakClientSession(t, f)
	ctx := context.Background()
	for range 2 {
		if err := s.keycloakClients(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f.generated != 3 {
		t.Fatalf("secrets generated %d times, want once per client", f.generated)
	}
	argo := f.byClientID("aep-acme-argocd")
	if argo == nil || !argo.StandardFlowEnabled || argo.PublicClient || argo.ServiceAccountsEnabled || len(argo.RedirectURIs) != 1 || argo.RedirectURIs[0] != "https://argocd.acme.example/auth/callback" || argo.Attributes[KeycloakClientOwnerAttribute] != "acme" {
		t.Fatalf("argocd client %+v", argo)
	}
	if len(f.scopes) != 1 || f.scopes[0].Name != "groups" || !emitsGroups(f.scopes[0].ProtocolMappers) || len(f.defaultScopes[argo.ID]) == 0 || f.defaultScopes[argo.ID][0] != "scope-groups" {
		t.Fatalf("groups scope %+v %+v", f.scopes, f.defaultScopes)
	}
	for _, id := range []string{"aep-change-acme", "aep-acme-publisher"} {
		c := f.byClientID(id)
		if c == nil || c.StandardFlowEnabled || c.PublicClient || c.DirectAccessGrantsEnabled || !c.ServiceAccountsEnabled || c.Attributes[KeycloakClientOwnerAttribute] != "acme" {
			t.Fatalf("service client %s: %+v", id, c)
		}
	}
	u, data := clientSecretData(t, s.r.Management, "aep-system", "argocd-acme-oidc")
	if data["clientSecret"] != f.secrets[argo.ID] || u.GetLabels()[OwnerLabel] != "org-uid" || u.GetLabels()[KeycloakClientLabel] != "aep-acme-argocd" {
		t.Fatalf("argocd secret %v %v", u.GetLabels(), len(data))
	}
	_, data = clientSecretData(t, s.r.Management, "tenant-acme", "aep-change-acme")
	if data["client-id"] != "aep-change-acme" || data["client-secret"] != f.secrets[f.byClientID("aep-change-acme").ID] || !strings.HasSuffix(data["token-url"], "/realms/acme/protocol/openid-connect/token") {
		t.Fatal("change secret keys")
	}
	_, data = clientSecretData(t, s.tiers["nonprod"], "aep-system", PublisherStoreSecret)
	if data["client-secret"] != f.secrets[f.byClientID("aep-acme-publisher").ID] {
		t.Fatal("publisher secret")
	}
}

func TestKeycloakClientsAdoptHandMade(t *testing.T) {
	f := newFakeKeycloak()
	// An administrator's client with extra attributes and its own groups mapper.
	f.add(kcClient{ClientID: "aep-acme-argocd", Enabled: true, Protocol: "openid-connect", ClientAuthenticatorType: "client-secret", StandardFlowEnabled: true, DirectAccessGrantsEnabled: true,
		RedirectURIs: []string{"https://old/auth/callback"}, Attributes: map[string]string{"post.logout.redirect.uris": "+"}}, "hand-made")
	f.scopes = []kcClientScope{{ID: "existing-groups", Name: "groups", Protocol: "openid-connect"}}
	s := keycloakClientSession(t, f)
	ctx := context.Background()
	hand := secretObject("aep-system", "argocd-acme-oidc", map[string][]byte{"clientSecret": []byte("hand-made"), "rootCA": []byte("CA")})
	// The input contract labels hand-made Secrets with the organization name.
	hand.SetLabels(map[string]string{OwnerLabel: "acme"})
	if _, err := s.r.Management.resource("v1", "secrets", "aep-system").Create(ctx, hand, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	argo := f.byClientID("aep-acme-argocd")
	if f.secrets[argo.ID] != "hand-made" || argo.Attributes[KeycloakClientOwnerAttribute] != "acme" || argo.Attributes["post.logout.redirect.uris"] != "+" || argo.DirectAccessGrantsEnabled || argo.RedirectURIs[0] != "https://argocd.acme.example/auth/callback" {
		t.Fatalf("adopted client %+v", argo)
	}
	if len(f.scopes) != 1 || f.defaultScopes[argo.ID][0] != "existing-groups" || !emitsGroups(argo.ProtocolMappers) {
		t.Fatalf("existing groups scope without a mapper: scopes %+v client mappers %+v", f.scopes, argo.ProtocolMappers)
	}
	u, data := clientSecretData(t, s.r.Management, "aep-system", "argocd-acme-oidc")
	if data["clientSecret"] != "hand-made" || data["rootCA"] != "CA" || u.GetLabels()[OwnerLabel] != "org-uid" {
		t.Fatalf("adopted secret labels %v keys %d", u.GetLabels(), len(data))
	}
}

func TestKeycloakClientsRefuseForeignOwner(t *testing.T) {
	f := newFakeKeycloak()
	f.add(kcClient{ClientID: "aep-change-acme", Attributes: map[string]string{KeycloakClientOwnerAttribute: "other"}}, "theirs")
	s := keycloakClientSession(t, f)
	err := s.keycloakClients(context.Background())
	if err == nil || !strings.Contains(err.Error(), "belongs to organization other") || strings.Contains(err.Error(), "theirs") {
		t.Fatal(err)
	}
	if c := f.byClientID("aep-change-acme"); c.ServiceAccountsEnabled || f.secrets[c.ID] != "theirs" {
		t.Fatal("foreign client changed")
	}
}

func TestKeycloakClientsRemoveOwnedOnly(t *testing.T) {
	f := newFakeKeycloak()
	s := keycloakClientSession(t, f)
	ctx := context.Background()
	if err := s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	// A hand-made publisher client nobody adopted, while builds are off.
	s.o.Spec.Tiers["nonprod"].ArgoCD.Enabled = false
	s.r.Options.ChangeRelease = ""
	pub := f.byClientID("aep-acme-publisher")
	delete(pub.Attributes, KeycloakClientOwnerAttribute)
	s.o.Spec.VCS = nil
	if err := s.keycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	if f.byClientID("aep-acme-argocd") != nil || f.byClientID("aep-change-acme") != nil {
		t.Fatal("owned clients of disabled features kept")
	}
	if f.byClientID("aep-acme-publisher") == nil {
		t.Fatal("unowned client deleted")
	}
	if _, err := s.r.Management.get(ctx, "v1", "secrets", "aep-system", "argocd-acme-oidc"); !apierrors.IsNotFound(err) {
		t.Fatal("owned argocd secret kept", err)
	}
	if len(f.scopes) != 1 {
		t.Fatal("realm groups scope removed")
	}
	// Organization deletion removes owned clients only.
	pub.Attributes = map[string]string{KeycloakClientOwnerAttribute: "acme"}
	if err := s.deleteKeycloakClients(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.clients) != 0 {
		t.Fatal("owned client kept on deletion")
	}
}

func TestKeycloakClientsDisabled(t *testing.T) {
	s := integrationSession(t)
	s.r.Options.KeycloakEnabled, s.r.Options.KeycloakManageClients = true, false
	if err := s.keycloakClients(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.keycloakClientsMessage() != "Keycloak client management disabled" {
		t.Fatal(s.keycloakClientsMessage())
	}
}
