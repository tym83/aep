package policy

import (
	api "github.com/tym83/aep/api/v1alpha1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
)

func TestLLMPolicy(t *testing.T) {
	for _, tt := range []struct {
		name, model, budget string
		bad                 bool
	}{
		{"allowed", `"approved"`, `"10.25"`, false},
		{"exact boundary", `"approved"`, `"100.000000001"`, false},
		{"over budget", `"approved"`, `"100.000000002"`, true},
		{"negative", `"approved"`, `"-1"`, true},
		{"wrong model", `"foreign"`, `"1"`, true},
		{"numeric budget", `"approved"`, `1`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.AI = &AIConfig{GatewayURL: "https://ai.example/v1", AllowedModels: []string{"approved"}, TokensMonthly: "100.000000001"}
			c := &api.ServiceClaim{ObjectMeta: metav1.ObjectMeta{Name: "llm", Namespace: "dp-test"}, Spec: api.ServiceClaimSpec{Kind: LLMKind, Resource: api.ResourceIdentity{Project: "p", Name: "r", Environment: "dev"}, Parameters: map[string]ext.JSON{"model": {Raw: []byte(tt.model)}, "budgetMonthly": {Raw: []byte(tt.budget)}}}}
			_, err := Validate(c, cfg, []string{LLMKind})
			if (err != nil) != tt.bad {
				t.Fatalf("error=%v", err)
			}
			if _, err := Validate(c, cfg, nil); err == nil {
				t.Fatal("allowedKinds ignored")
			}
			cfg.AI = nil
			if _, err := Validate(c, cfg, []string{LLMKind}); err == nil {
				t.Fatal("disabled AI accepted")
			}
		})
	}
}

func TestOrganizationGatewayValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*api.AISpec)
	}{
		{"logging without guard", func(a *api.AISpec) { a.ContentLogging = "hashed" }},
		{"unacceptable risk", func(a *api.AISpec) {
			v := a.Tiers["nonprod"]
			v.Models.MaxRiskClass = "unacceptable"
			a.Tiers["nonprod"] = v
		}},
		{"duplicate providers", func(a *api.AISpec) { a.ExternalProviders = []string{"p", "p"} }},
		{"invalid guard", func(a *api.AISpec) { a.Guardrails.Policy = "../escape" }},
		{"duplicate models", func(a *api.AISpec) {
			v := a.Tiers["nonprod"]
			v.Models.Allowed = []string{"m", "m"}
			a.Tiers["nonprod"] = v
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &api.Organization{Spec: api.OrganizationSpec{Profile: "small", Quotas: api.Quotas{"cpu": "1", "memory": "1Gi"}, AI: &api.AISpec{Tiers: map[string]api.AITierSpec{"nonprod": {TokensMonthly: "1"}}}}}
			if err := ValidateOrganizationAI(o); err != nil {
				t.Fatal(err)
			}
			tc.mutate(o.Spec.AI)
			if ValidateOrganizationAI(o) == nil {
				t.Fatal("invalid policy accepted")
			}
		})
	}
}
