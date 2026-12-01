package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestUserGrantsCoverEveryRoleWithLeastPrivilege(t *testing.T) {
	got := map[string]UserGrant{}
	for _, g := range UserGrants {
		got[g.Role] = g
		for _, level := range []string{g.Organization, g.Nonprod, g.Prod} {
			if !slices.Contains([]string{"view", "use", "admin"}, level) {
				t.Fatalf("%s receives tenant level %q", g.Role, level)
			}
		}
	}
	for _, role := range roles {
		if _, ok := got[role]; !ok {
			t.Fatal("no grant for role", role)
		}
	}
	if d := got["developer"]; d.Prod != "view" || d.Organization != "view" || d.AppCluster != "view" {
		t.Fatalf("developers must only read prod, the parent tenant and tier clusters: %+v", d)
	}
	for _, role := range []string{"approver", "auditor"} {
		if g := got[role]; g.Nonprod != "view" || g.Prod != "view" || g.AppCluster != "view" {
			t.Fatalf("%s must only read: %+v", role, g)
		}
	}
}

func roleBinding(t *testing.T, c *Cluster, ns, name string) *unstructured.Unstructured {
	t.Helper()
	u, e := c.get(context.Background(), "rbac.authorization.k8s.io/v1", "rolebindings", ns, name)
	if e != nil {
		t.Fatalf("rolebinding %s/%s: %v", ns, name, e)
	}
	return u
}

func TestTenantAccessBindsGroupsAndPrunes(t *testing.T) {
	ctx := context.Background()
	stale := userBinding("RoleBinding", "tenant-acme-prod", "aep:developer:admin", "ClusterRole", "cozy:tenant:admin", nil)
	stale.SetLabels(map[string]string{OwnerLabel: "org-uid", UserAccessLabel: "true"})
	foreign := userBinding("RoleBinding", "tenant-acme-prod", "org-users", "ClusterRole", "cozy:tenant:admin", nil)
	dashboard := obj("rbac.authorization.k8s.io/v1", "Role", DashboardNamespace, dashboardRole, nil)
	mgmt, _, _ := fakeCluster([]runtime.Object{stale, foreign, dashboard}...)
	s := &session{o: organization(), r: &Reconciler{Management: mgmt}}
	for i := 0; i < 2; i++ {
		if e := s.tenantAccess(ctx, true); e != nil {
			t.Fatal(e)
		}
	}
	for ns, want := range map[string]string{"tenant-acme": "view", "tenant-acme-nonprod": "view", "tenant-acme-prod": "view"} {
		u := roleBinding(t, mgmt, ns, "aep:developer:"+want)
		if ref, _, _ := unstructured.NestedString(u.Object, "roleRef", "name"); ref != "cozy:tenant:"+want {
			t.Fatalf("%s developer bound to %s", ns, ref)
		}
		subjects, _, _ := unstructured.NestedSlice(u.Object, "subjects")
		var names []string
		for _, sub := range subjects {
			names = append(names, sub.(map[string]any)["name"].(string))
		}
		if !slices.Equal(names, []string{"aep-acme-developer", "/aep-acme-developer"}) {
			t.Fatalf("%s developer subjects %v", ns, names)
		}
	}
	roleBinding(t, mgmt, "tenant-acme-prod", "aep:platform:admin")
	roleBinding(t, mgmt, DashboardNamespace, "aep:acme:dashboard")
	if _, e := mgmt.get(ctx, "rbac.authorization.k8s.io/v1", "rolebindings", "tenant-acme-prod", "aep:developer:admin"); e == nil {
		t.Fatal("binding outside the mapping survived")
	}
	roleBinding(t, mgmt, "tenant-acme-prod", "org-users")

	// Without the Keycloak integration every owned user binding goes.
	if e := s.tenantAccess(ctx, false); e != nil {
		t.Fatal(e)
	}
	for _, ns := range []string{"tenant-acme", "tenant-acme-nonprod", "tenant-acme-prod", DashboardNamespace} {
		items, e := mgmt.list(ctx, "rbac.authorization.k8s.io/v1", "rolebindings", ns)
		if e != nil {
			t.Fatal(e)
		}
		for _, u := range items {
			if u.GetLabels()[OwnerLabel] == "org-uid" {
				t.Fatalf("owned binding %s/%s left after disabling", ns, u.GetName())
			}
		}
	}
	roleBinding(t, mgmt, "tenant-acme-prod", "org-users")
}

func TestTenantAccessSkipsMissingDashboardRole(t *testing.T) {
	mgmt, _, _ := fakeCluster()
	s := &session{o: organization(), r: &Reconciler{Management: mgmt}}
	if e := s.tenantAccess(context.Background(), true); e != nil {
		t.Fatal(e)
	}
	if _, e := mgmt.get(context.Background(), "rbac.authorization.k8s.io/v1", "rolebindings", DashboardNamespace, "aep:acme:dashboard"); e == nil {
		t.Fatal("dashboard bound without its Role")
	}
}

func TestAppClusterUserAccessFollowsKeycloak(t *testing.T) {
	ctx := context.Background()
	admin, _, _ := fakeCluster()
	s := &session{o: organization(), r: &Reconciler{Options: Options{KeycloakEnabled: true}}}
	if e := s.appClusterUserAccess(ctx, admin); e != nil {
		t.Fatal(e)
	}
	u, e := admin.get(ctx, "rbac.authorization.k8s.io/v1", "clusterrolebindings", "", "aep:user:developer:view")
	if e != nil {
		t.Fatal(e)
	}
	if ref, _, _ := unstructured.NestedString(u.Object, "roleRef", "name"); ref != "view" {
		t.Fatal("developer bound to", ref)
	}
	if _, e = admin.get(ctx, "rbac.authorization.k8s.io/v1", "clusterrolebindings", "", "aep:user:platform:cluster-admin"); e != nil {
		t.Fatal(e)
	}
	s.r.Options.KeycloakEnabled = false
	if e = s.appClusterUserAccess(ctx, admin); e != nil {
		t.Fatal(e)
	}
	if items, _ := admin.list(ctx, "rbac.authorization.k8s.io/v1", "clusterrolebindings", ""); len(items) != 0 {
		t.Fatalf("%d user bindings left after disabling", len(items))
	}
	off, _ := contractRevision("acme", false)
	on, _ := contractRevision("acme", true)
	if off == on {
		t.Fatal("enabling user access must reinstall the tier contract")
	}
}

func TestFederationMappersByProviderType(t *testing.T) {
	access := map[string][]string{"developer": {"AD-ACME-Dev"}, "auditor": {"Audit"}}
	oidc, e := FederationMappers("acme", access, "corp", "oidc", "groups")
	if e != nil || len(oidc) != 2 {
		t.Fatal(oidc, e)
	}
	dev := oidc[0]
	if dev.Name != "aep:acme:developer:AD-ACME-Dev" || dev.IdentityProviderMapper != "oidc-advanced-group-idp-mapper" || dev.Config["group"] != "/aep-acme-developer" || dev.Config["claims"] != `[{"key":"groups","value":"AD-ACME-Dev"}]` || dev.Config["syncMode"] != "FORCE" {
		t.Fatalf("oidc mapper %+v", dev)
	}
	saml, e := FederationMappers("acme", access, "corp", "saml", "memberOf")
	if e != nil || saml[0].IdentityProviderMapper != "saml-advanced-group-idp-mapper" || saml[0].Config["attributes"] != `[{"key":"memberOf","value":"AD-ACME-Dev"}]` {
		t.Fatal(saml, e)
	}
	if _, e = FederationMappers("acme", access, "corp", "github", "groups"); e == nil {
		t.Fatal("social providers have no group claim mapper")
	}
}

func TestKeycloakFederationMappersReconcile(t *testing.T) {
	s := integrationSession(t)
	ctx := context.Background()
	s.o.Spec.Access = map[string][]string{"developer": {"AD-ACME-Dev"}, "platform": {"AD-ACME-Ops"}, "auditor": {"AD-Audit"}}
	correct, _ := FederationMappers("acme", map[string][]string{"developer": {"AD-ACME-Dev"}}, "corp", "oidc", "groups")
	correct[0].ID = "m-dev"
	// Keycloak may store keys of its own beside ours.
	correct[0].Config["extra"] = "kept"
	existing := []idpMapper{correct[0],
		{ID: "m-ops", Name: "aep:acme:platform:AD-ACME-Ops", IdentityProviderAlias: "corp", IdentityProviderMapper: "oidc-advanced-group-idp-mapper", Config: map[string]string{"group": "/wrong"}},
		{ID: "m-old", Name: "aep:acme:admin:AD-Gone", IdentityProviderAlias: "corp", IdentityProviderMapper: "oidc-advanced-group-idp-mapper"},
		{ID: "m-other", Name: "aep:acme-x:developer:AD-X", IdentityProviderAlias: "corp"},
		{ID: "m-manual", Name: "department", IdentityProviderAlias: "corp"},
	}
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			fmt.Fprint(w, `{"access_token":"admin"}`)
		case r.URL.Path == "/admin/realms/acme/groups":
			w.WriteHeader(409)
		case r.Method == "GET" && r.URL.Path == "/admin/realms/acme/identity-provider/instances/corp":
			fmt.Fprint(w, `{"alias":"corp","providerId":"oidc"}`)
		case r.Method == "GET" && r.URL.Path == "/admin/realms/acme/identity-provider/instances/corp/mappers":
			_ = json.NewEncoder(w).Encode(existing)
		default:
			var m idpMapper
			_ = json.NewDecoder(r.Body).Decode(&m)
			calls = append(calls, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/admin/realms/acme/identity-provider/instances/corp/mappers")+" "+m.Name+" "+m.Config["group"])
			switch r.Method {
			case "POST":
				w.WriteHeader(201)
			default:
				w.WriteHeader(204)
			}
		}
	}))
	defer server.Close()
	s.r.Options.KeycloakEnabled = true
	s.r.Options.KeycloakURL = server.URL
	s.r.Options.KeycloakRealm = "acme"
	s.r.Options.KeycloakCredentialsSecret = "aep-system/git"
	s.r.Options.KeycloakIdPAlias = "corp"
	s.r.Options.KeycloakIdPGroupsClaim = "groups"
	if e := s.keycloak(ctx); e != nil {
		t.Fatal(e)
	}
	slices.Sort(calls)
	want := []string{
		"DELETE /m-old  ",
		"POST  aep:acme:auditor:AD-Audit /aep-acme-auditor",
		"PUT /m-ops aep:acme:platform:AD-ACME-Ops /aep-acme-platform",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %q, want %q", calls, want)
	}
}
