package manifests

import (
	"os/exec"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func renderAPIChart(t *testing.T, chart, fixture string, extra ...string) []map[string]any {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm unavailable")
	}
	args := []string{"template", "test", "../../charts/" + chart, "--namespace", "management", "--include-crds", "-f", "../../charts/ci/" + fixture}
	args = append(args, extra...)
	raw, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm: %v: %s", err, raw)
	}
	return decode(t, raw)
}

// Check the security boundary, including nondefault namespace/Secret templates.
func TestChangeChartRBAC(t *testing.T) {
	docs := renderAPIChart(t, "aep-change", "change.yaml", "-f", "../../charts/ci/change-tls.yaml")
	roles, clusterRoles, orgClusterRoles, crds := 0, 0, 0, 0
	aiRoles := 0
	for _, doc := range docs {
		switch doc["kind"] {
		case "ClusterRoleBinding":
			if doc["roleRef"].(map[string]any)["name"] == "management-test-ai-controller" {
				t.Fatal("AI role must only be bound in tier namespaces")
			}
		case "CustomResourceDefinition":
			if doc["metadata"].(map[string]any)["name"] != "changerequests.aep.aenix.io" {
				t.Fatal("unexpected bundled CRD")
			}
			crds++
		case "Role", "ClusterRole":
			var role rbacv1.Role
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(doc, &role); err != nil {
				t.Fatal(err)
			}
			if doc["kind"] == "ClusterRole" && (role.Name == "management-test-org-api" || role.Name == "management-test-org-controller") {
				// Bound by the operator in organization namespaces; the
				// per-organization credential Secret is a separate Role.
				orgClusterRoles++
				for _, rule := range role.Rules {
					if slices.Contains(rule.Resources, "secrets") || (role.Name == "management-test-org-api" && !slices.Equal(rule.APIGroups, []string{"aep.aenix.io"})) {
						t.Fatalf("%s grants more than organization ChangeRequest rights: %v", role.Name, rule)
					}
				}
			} else if doc["kind"] == "ClusterRole" && role.Name == "management-test-ai-controller" {
				aiRoles++
				expected := map[string][]string{"aisystems": {"get"}, "aiguardrails": {"get", "list", "create", "patch"}, "usagepolicies": {"get"}, "apikeys": {"get", "create", "patch"}, "models": {"get", "list", "create", "delete"}, "modelapprovals": {"get", "create", "patch"}, "inferenceendpoints": {"get", "list", "create", "patch"}, "evaluations": {"get"}, "evaluationschedules": {"get", "create", "patch"}}
				if len(role.Rules) != len(expected)+1 {
					t.Fatal("unexpected AI role rules")
				}
				for _, rule := range role.Rules {
					if slices.Equal(rule.Resources, []string{"secrets"}) {
						if !slices.Equal(rule.APIGroups, []string{""}) || !slices.Equal(rule.ResourceNames, []string{"kubernetes-apps-admin-kubeconfig"}) || !slices.Equal(rule.Verbs, []string{"get"}) {
							t.Fatal("rotation resolver credential is not name bound")
						}
						continue
					}
					if slices.Equal(rule.Resources, []string{"usagepolicies"}) && !slices.Equal(rule.ResourceNames, []string{"default"}) {
						t.Fatal("usage policy read must be name bound")
					}
					if len(rule.Resources) != 1 || !slices.Equal(rule.APIGroups, []string{"ai.aenix.io"}) || !slices.Equal(rule.Verbs, expected[rule.Resources[0]]) {
						t.Fatalf("unexpected AI privilege: %+v", rule)
					}
				}
			} else if doc["kind"] == "ClusterRole" {
				clusterRoles++
				if len(role.Rules) != 2 || !slices.Equal(role.Rules[0].APIGroups, []string{"aep.aenix.io"}) ||
					!slices.Equal(role.Rules[0].Resources, []string{"changerequests", "organizations"}) ||
					!slices.Equal(role.Rules[0].Verbs, []string{"get", "list", "watch"}) {
					t.Fatal("unexpected change-controller discovery permissions")
				}
				if !slices.Equal(role.Rules[1].APIGroups, []string{"aep.aenix.io"}) || !slices.Equal(role.Rules[1].Resources, []string{"organizations"}) || !slices.Equal(role.Rules[1].Verbs, []string{"patch"}) {
					t.Fatal("budget writer must only patch Organizations")
				}

			} else {
				roles++
				if !slices.Contains([]string{"org-acme", "org-example", "change-leases"}, role.Namespace) {
					t.Fatalf("unexpected RBAC namespace %q", role.Namespace)
				}
			}
			for _, rule := range role.Rules {
				for _, items := range [][]string{rule.APIGroups, rule.Resources, rule.Verbs, rule.ResourceNames} {
					if slices.Contains(items, "*") {
						t.Fatal("wildcard privilege")
					}
				}
				if slices.Contains(rule.Resources, "secrets") {
					if role.Name == "management-test-ai-controller" {
						continue
					}
					want := "credentials-" + role.Namespace[len("org-"):]
					if !slices.Equal(rule.ResourceNames, []string{want}) || !slices.Equal(rule.Verbs, []string{"get"}) {
						t.Fatal("credentials must be restricted to an exact Secret and get only")
					}
				}
				if role.Name == "management-test-acme-api" || role.Name == "management-test-example-api" {
					if !slices.Equal(rule.APIGroups, []string{"aep.aenix.io"}) {
						t.Fatal("API must not have credentials or lease permissions")
					}
				}
			}
		}
	}
	if roles != 5 || clusterRoles != 1 || orgClusterRoles != 2 || crds != 1 || aiRoles != 1 {
		t.Fatalf("incomplete RBAC/CRD: roles=%d clusterRoles=%d orgClusterRoles=%d crds=%d", roles, clusterRoles, orgClusterRoles, crds)
	}
}

func TestAPIChartIngress(t *testing.T) {
	for chart, fixture := range map[string]string{"aep-change": "change.yaml", "aep-read-api": "read.yaml"} {
		t.Run(chart, func(t *testing.T) {
			for _, enabled := range []bool{false, true} {
				var extra []string
				if enabled {
					extra = []string{"-f", "../../charts/ci/ingress.yaml"}
				}
				docs := renderAPIChart(t, chart, fixture, extra...)
				services := map[string]bool{}
				var ingress map[string]any
				for _, doc := range docs {
					if doc["kind"] == "Service" {
						services[doc["metadata"].(map[string]any)["name"].(string)] = true
					}
					if doc["kind"] == "Ingress" {
						ingress = doc
					}
				}
				if (ingress != nil) != enabled {
					t.Fatal("ingress enabled setting ignored")
				}
				if !enabled {
					continue
				}
				spec := ingress["spec"].(map[string]any)
				rule := spec["rules"].([]any)[0].(map[string]any)
				path := rule["http"].(map[string]any)["paths"].([]any)[0].(map[string]any)
				backend := path["backend"].(map[string]any)["service"].(map[string]any)
				if !services[backend["name"].(string)] {
					t.Fatal("ingress does not target a rendered Service")
				}
				tls := spec["tls"].([]any)[0].(map[string]any)
				annotations := ingress["metadata"].(map[string]any)["annotations"].(map[string]any)
				if spec["ingressClassName"] != "nginx" || rule["host"] != "api.example.org" ||
					tls["secretName"] != "api-tls" || tls["hosts"].([]any)[0] != rule["host"] ||
					annotations["cert-manager.io/cluster-issuer"] != "letsencrypt" {
					t.Fatal("ingress routing or certificate settings lost")
				}
			}
		})
	}
}
