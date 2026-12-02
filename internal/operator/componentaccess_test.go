package operator

import (
	"context"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func componentOptions() Options {
	return Options{ChangeRelease: "aep-change", ChangeNamespace: "aep-system", ChangeSecretNameTemplate: "aep-change-{org}", MCPRelease: "cozystack-mcp", MCPNamespace: "aep-system"}
}

func rbacNames(t *testing.T, c *Cluster, r, ns string) []string {
	t.Helper()
	items, e := c.list(context.Background(), "rbac.authorization.k8s.io/v1", r, ns)
	if e != nil {
		t.Fatal(e)
	}
	var names []string
	for _, u := range items {
		names = append(names, u.GetName())
	}
	slices.Sort(names)
	return names
}

func TestComponentAccessGrantsChangeAndMCP(t *testing.T) {
	ctx := context.Background()
	mgmt, _, _ := fakeCluster()
	s := &session{o: organization(), r: &Reconciler{Management: mgmt, Options: componentOptions()}}
	for i := 0; i < 2; i++ {
		if e := s.componentAccess(ctx); e != nil {
			t.Fatal(e)
		}
	}
	for component, sa := range map[string]string{"api": "aep-change-api", "controller": "aep-change-controller"} {
		u := roleBinding(t, mgmt, "tenant-acme", "aep:aep-system-aep-change-org-"+component)
		ref, _, _ := unstructured.NestedStringMap(u.Object, "roleRef")
		if ref["kind"] != "ClusterRole" || ref["name"] != "aep-system-aep-change-org-"+component {
			t.Fatalf("%s bound to %v", component, ref)
		}
		subjects, _, _ := unstructured.NestedSlice(u.Object, "subjects")
		if len(subjects) != 1 || subjects[0].(map[string]any)["name"] != sa || subjects[0].(map[string]any)["namespace"] != "aep-system" {
			t.Fatalf("%s subjects %v", component, subjects)
		}
		if u.GetLabels()[OwnerLabel] != "org-uid" || u.GetLabels()[ComponentAccessLabel] != "true" {
			t.Fatalf("%s labels %v", component, u.GetLabels())
		}
	}
	role, e := mgmt.get(ctx, "rbac.authorization.k8s.io/v1", "roles", "tenant-acme", "aep:aep-system-aep-change-credentials")
	if e != nil {
		t.Fatal(e)
	}
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	if len(rules) != 1 || !slices.Equal(rules[0].(map[string]any)["resourceNames"].([]any), []any{"aep-change-acme"}) || !slices.Equal(rules[0].(map[string]any)["verbs"].([]any), []any{"get"}) {
		t.Fatalf("credential rules %v", rules)
	}
	credentials := roleBinding(t, mgmt, "tenant-acme", "aep:aep-system-aep-change-credentials")
	if subjects, _, _ := unstructured.NestedSlice(credentials.Object, "subjects"); subjects[0].(map[string]any)["name"] != "aep-change-controller" {
		t.Fatalf("credential subjects %v", subjects)
	}
	for _, ns := range []string{"tenant-acme-nonprod", "tenant-acme-prod"} {
		u := roleBinding(t, mgmt, ns, "aep:aep-system-cozystack-mcp-tenant")
		if ref, _, _ := unstructured.NestedString(u.Object, "roleRef", "name"); ref != "aep-system-cozystack-mcp-tenant" {
			t.Fatalf("%s mcp bound to %s", ns, ref)
		}
		ai := roleBinding(t, mgmt, ns, "aep:aep-system-aep-change-ai-controller")
		if ref, _, _ := unstructured.NestedString(ai.Object, "roleRef", "name"); ref != "aep-system-aep-change-ai-controller" {
			t.Fatal(ref)
		}
		if names := rbacNames(t, mgmt, "rolebindings", ns); len(names) != 2 {
			t.Fatalf("%s bindings %v", ns, names)
		}
	}
	if names := rbacNames(t, mgmt, "rolebindings", "tenant-acme"); len(names) != 3 {
		t.Fatalf("tenant-acme bindings %v", names)
	}
}

func TestComponentAccessPrunesRenamedAndDisabled(t *testing.T) {
	ctx := context.Background()
	foreign := obj("rbac.authorization.k8s.io/v1", "RoleBinding", "tenant-acme", "aep-system-aep-change-acme-api", nil)
	foreign.Object["roleRef"] = M{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "aep-system-aep-change-acme-api"}
	mgmt, _, _ := fakeCluster([]runtime.Object{foreign}...)
	s := &session{o: organization(), r: &Reconciler{Management: mgmt, Options: componentOptions()}}
	if e := s.componentAccess(ctx); e != nil {
		t.Fatal(e)
	}
	// A renamed release binds the new ClusterRole and drops the old binding.
	s.r.Options.ChangeRelease = "change"
	if e := s.componentAccess(ctx); e != nil {
		t.Fatal(e)
	}
	want := []string{"aep-system-aep-change-acme-api", "aep:aep-system-change-credentials", "aep:aep-system-change-org-api", "aep:aep-system-change-org-controller"}
	if got := rbacNames(t, mgmt, "rolebindings", "tenant-acme"); !slices.Equal(got, want) {
		t.Fatalf("renamed bindings %v", got)
	}
	if got := rbacNames(t, mgmt, "roles", "tenant-acme"); !slices.Equal(got, []string{"aep:aep-system-change-credentials"}) {
		t.Fatalf("renamed roles %v", got)
	}
	// Disabling both components removes every owned grant and keeps the
	// chart-owned binding.
	s.r.Options.ChangeRelease, s.r.Options.MCPRelease = "", ""
	if e := s.componentAccess(ctx); e != nil {
		t.Fatal(e)
	}
	if got := rbacNames(t, mgmt, "rolebindings", "tenant-acme"); !slices.Equal(got, []string{"aep-system-aep-change-acme-api"}) {
		t.Fatalf("disabled bindings %v", got)
	}
	if got := rbacNames(t, mgmt, "roles", "tenant-acme"); len(got) != 0 {
		t.Fatalf("disabled roles %v", got)
	}
	for _, ns := range []string{"tenant-acme-nonprod", "tenant-acme-prod"} {
		if got := rbacNames(t, mgmt, "rolebindings", ns); len(got) != 0 {
			t.Fatalf("%s disabled bindings %v", ns, got)
		}
	}
}

func TestComponentAccessRunsRightAfterTenants(t *testing.T) {
	s := &session{o: organization(), r: &Reconciler{}}
	steps := organizationStepPolicy(s.o, s.steps())
	if steps[0].name != "TenantsReady" || steps[1].name != ComponentAccessCondition || !steps[1].nonBlocking || !steps[1].holdsReady {
		t.Fatalf("component access step %+v", steps[1])
	}
	if !slices.Contains(conditionTypes, ComponentAccessCondition) {
		t.Fatal("component access has no condition")
	}
}
