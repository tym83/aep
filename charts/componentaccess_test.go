package charts

import (
	"strings"
	"testing"
)

// The operator binds the ClusterRoles of the component charts in
// organization namespaces; the names on both sides must agree.
func TestComponentAccessClusterRoles(t *testing.T) {
	change := []string{"oidc.issuer=https://id.invalid", "oidc.audience=aep", "openchoreo.apiUrl=https://oc.invalid", "openchoreo.tokenUrl=https://id.invalid/token"}
	out, err := render(t, "aep-change", change...)
	if err != nil {
		t.Fatal(out, err)
	}
	for _, name := range []string{"default-test-ai-controller", "default-test-org-api", "default-test-org-controller"} {
		if !strings.Contains(out, "kind: ClusterRole\nmetadata:\n  name: "+name+"\n") {
			t.Fatalf("aep-change without organizations lacks ClusterRole %s:\n%s", name, out)
		}
	}
	if strings.Contains(out, `namespace: "tenant-`) {
		t.Fatal("aep-change renders per-organization Roles without organizations")
	}
	out, err = render(t, "aep-mcp", "oidc.issuer=https://id.invalid", "tls.existingSecret=mcp")
	if err != nil {
		t.Fatal(out, err)
	}
	if !strings.Contains(out, "name: aep-system-test-tenant\n") {
		t.Fatal("aep-mcp lacks its tenant ClusterRole")
	}
	out, err = render(t, "aep-operator", "aepcpKubeconfigSecret=cp/access", "componentAccess.change.release=test", "componentAccess.change.serviceAccountNamespace=default", "componentAccess.mcp.release=test")
	if err != nil {
		t.Fatal(out, err)
	}
	for _, want := range []string{
		`resourceNames: ["default-test-ai-controller","default-test-org-api","default-test-org-controller","aep-system-test-tenant"]`,
		`"--change-release=test"`, `"--change-service-account-namespace=default"`, `"--change-secret-name-template=aep-change-{org}"`,
		`"--mcp-release=test"`, `"--mcp-service-account-namespace=aep-system"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("aep-operator lacks %s", want)
		}
	}
	// Empty releases grant nothing: no bind rule, empty flags.
	out, err = render(t, "aep-operator", "aepcpKubeconfigSecret=cp/access", "componentAccess.change.release=", "componentAccess.mcp.release=")
	if err != nil {
		t.Fatal(out, err)
	}
	if strings.Contains(out, "-org-api") || !strings.Contains(out, `"--change-release="`) || !strings.Contains(out, `"--mcp-release="`) {
		t.Fatal("disabled component access still bound")
	}
}

// With the merge-request source enabled the operator binds its ClusterRole
// too; without the bind permission RBAC refuses the RoleBinding.
func TestComponentAccessGitOpsClusterRole(t *testing.T) {
	out, err := render(t, "aep-operator", "aepcpKubeconfigSecret=cp/access", "componentAccess.change.release=test", "componentAccess.change.serviceAccountNamespace=default", "componentAccess.change.gitops=true", "componentAccess.mcp.release=")
	if err != nil {
		t.Fatal(out, err)
	}
	if !strings.Contains(out, `resourceNames: ["default-test-ai-controller","default-test-org-api","default-test-org-controller","default-test-org-gitops"]`) {
		t.Fatal("aep-operator cannot bind the gitops source ClusterRole")
	}
}
