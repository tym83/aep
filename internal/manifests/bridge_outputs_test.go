package manifests

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func bridgeAppClusterSources(t *testing.T) map[string][]byte {
	t.Helper()
	bundle := []byte{}
	for _, p := range []string{"../../config/app-cluster/rbac.yaml", "../../config/app-cluster/admission.yaml"} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		bundle = append(append(bundle, b...), []byte("\n---\n")...)
	}
	sources := map[string][]byte{"bundle": bundle}
	if _, err := exec.LookPath("helm"); err == nil {
		b, err := exec.Command("helm", "template", "aep-bridge", "../../charts/aep-bridge-appcluster").CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, b)
		}
		sources["chart"] = b
	}
	return sources
}

// The bridge writes connection Secrets without reading them, so its
// cluster-wide role must not grant any Secret read verb.
func TestBridgeClusterRoleHasNoSecretReads(t *testing.T) {
	for source, raw := range bridgeAppClusterSources(t) {
		t.Run(source, func(t *testing.T) {
			found := false
			for _, d := range decode(t, raw) {
				u := unstructured.Unstructured{Object: d}
				if u.GetKind() != "ClusterRole" || u.GetName() != "aep-bridge" {
					continue
				}
				found = true
				rules, _, _ := unstructured.NestedSlice(d, "rules")
				for _, r := range rules {
					rule := r.(map[string]any)
					resources := fmt.Sprint(rule["resources"])
					if !strings.Contains(resources, "secrets") && !strings.Contains(resources, "*") {
						continue
					}
					if fmt.Sprint(rule["resources"]) != "[secrets]" || fmt.Sprint(rule["verbs"]) != "[create patch]" {
						t.Fatalf("bridge Secret access must be create and patch only: %v", rule)
					}
				}
			}
			if !found {
				t.Fatal("bridge ClusterRole not found")
			}
		})
	}
}

// Without a read in the bridge, the outputs admission policy alone must keep
// the bridge from adopting a foreign Secret or another claim's Secret, while
// still letting it create new outputs and update its own, including Secrets
// written by earlier bridge versions.
func TestBridgeOutputsAdmission(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("request", cel.DynType), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	meta := func(managed bool, uid string) map[string]any {
		m := map[string]any{"name": "db-conn", "namespace": "dp-test"}
		if managed {
			m["labels"] = map[string]any{"aep.aenix.io/managed-by": "bridge"}
		}
		if uid != "" {
			m["annotations"] = map[string]any{"aep.aenix.io/claim-uid": uid}
		}
		return m
	}
	secret := func(managed bool, uid string) map[string]any {
		return map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": meta(managed, uid)}
	}
	cases := []struct {
		name     string
		ns       string
		old, obj map[string]any
		allowed  bool
	}{
		{"create own output", "dp-test", nil, secret(true, "a"), true},
		{"update own output", "dp-test", secret(true, "a"), secret(true, "a"), true},
		{"foreign unlabelled Secret", "dp-test", secret(false, ""), secret(true, "a"), false},
		{"foreign Secret with a claim annotation only", "dp-test", secret(false, "a"), secret(true, "a"), false},
		{"another claim's output", "dp-test", secret(true, "b"), secret(true, "a"), false},
		{"bridge-labelled Secret without claim UID", "dp-test", secret(true, ""), secret(true, "a"), false},
		{"output without claim UID", "dp-test", nil, secret(true, ""), false},
		{"output without management label", "dp-test", nil, secret(false, "a"), false},
		{"outside dp- namespaces", "kube-system", nil, secret(true, "a"), false},
	}
	for source, raw := range bridgeAppClusterSources(t) {
		var validations []any
		for _, d := range decode(t, raw) {
			u := unstructured.Unstructured{Object: d}
			if u.GetKind() == "ValidatingAdmissionPolicy" && strings.HasSuffix(u.GetName(), "-outputs") {
				rules, _, _ := unstructured.NestedSlice(d, "spec", "matchConstraints", "resourceRules")
				if !slices.ContainsFunc(rules, func(r any) bool {
					return strings.Contains(fmt.Sprint(r.(map[string]any)["resources"]), "secrets")
				}) {
					t.Fatal("outputs policy must cover Secrets")
				}
				validations, _, _ = unstructured.NestedSlice(d, "spec", "validations")
			}
		}
		if len(validations) == 0 {
			t.Fatalf("%s: outputs policy not found", source)
		}
		var programs []cel.Program
		for _, v := range validations {
			ast, issues := env.Compile(v.(map[string]any)["expression"].(string))
			if issues != nil && issues.Err() != nil {
				t.Fatal(issues.Err())
			}
			prg, err := env.Program(ast)
			if err != nil {
				t.Fatal(err)
			}
			programs = append(programs, prg)
		}
		for _, tc := range cases {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				op := "CREATE"
				var old any
				if tc.old != nil {
					op, old = "UPDATE", tc.old
				}
				allowed := true
				for _, prg := range programs {
					out, _, err := prg.Eval(map[string]any{"request": map[string]any{"operation": op, "namespace": tc.ns}, "object": tc.obj, "oldObject": old})
					if err != nil {
						t.Fatal(err)
					}
					allowed = allowed && out.Value() == true
				}
				if allowed != tc.allowed {
					t.Fatalf("allowed = %v, want %v", allowed, tc.allowed)
				}
			})
		}
	}
}
