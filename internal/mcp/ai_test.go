package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func TestAIToolsScopeAndProjection(t *testing.T) {
	s := fixture(t)
	c := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		resource("ai.aenix.io", "v1alpha1", "models"):        "ModelList",
		resource("ai.aenix.io", "v1alpha1", "usagepolicies"): "UsagePolicyList",
	}, object("ai.aenix.io/v1alpha1", "Model", "tenant-acme-prod", "llama", map[string]any{
		"spec": map[string]any{"secret": "private"}, "status": map[string]any{"phase": "Ready", "key": "secret-material"},
	}), object("ai.aenix.io/v1alpha1", "Model", "tenant-other-prod", "foreign", nil),
		object("ai.aenix.io/v1alpha1", "UsagePolicy", "tenant-acme-prod", "default", map[string]any{
			"spec": map[string]any{"currency": "USD"}, "status": map[string]any{"spent": "12.50", "state": "OK"},
		}))
	s.Client = c
	for _, name := range []string{"ai_usage", "model_status"} {
		for _, args := range []Args{{Org: "other", Tier: "prod"}, {Org: "acme", Tier: "../prod"}, {Org: "acme"}} {
			c.ClearActions()
			if _, err := s.query(scoped(), name, args); err == nil || len(c.Actions()) != 0 {
				t.Fatal("invalid scope accessed backend")
			}
		}
		out, err := s.query(scoped(), name, Args{Org: "acme", Tier: "prod"})
		if err != nil || len(out.Rows) != 1 {
			t.Fatalf("%s: %+v %v", name, out, err)
		}
		b, _ := json.Marshal(out)
		for _, secret := range []string{"private", "secret-material", "foreign"} {
			if strings.Contains(string(b), secret) {
				t.Fatal("unsafe projection")
			}
		}
		for _, a := range c.Actions() {
			if a.GetVerb() != "list" || a.GetNamespace() != "tenant-acme-prod" {
				t.Fatal("unsafe action")
			}
		}
	}
}
