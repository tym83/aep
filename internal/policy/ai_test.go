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
