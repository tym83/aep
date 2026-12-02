package operator

import (
	"bytes"
	"os"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/crdcheck"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestAICRDSchema(t *testing.T) {
	path := "../../config/crd/aep.aenix.io_organizations.yaml"
	v, err := crdcheck.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../charts/aep-operator/crds/aep.aenix.io_organizations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("organization CRD copies differ")
	}
	for _, tc := range []struct {
		amount, logging string
		valid           bool
	}{
		{"500.00", "hashed", true}, {"-1", "hashed", false}, {"1e3", "hashed", false}, {"500.00", "plaintext", false},
	} {
		o := organization()
		o.Spec.AI = &api.AISpec{Tiers: map[string]api.AITierSpec{"nonprod": {TokensMonthly: tc.amount}}, ContentLogging: tc.logging}
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		if err != nil {
			t.Fatal(err)
		}
		u["apiVersion"], u["kind"] = "aep.aenix.io/v1alpha1", "Organization"
		delete(u, "status")
		if err := v.Validate(u, nil); (err == nil) != tc.valid {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestAIGPUQuota(t *testing.T) {
	for _, tc := range []struct {
		name, profile, quota, tier string
		gpu                        map[string]int64
		want                       string
	}{
		{"exact", "standard", "6", "prod", map[string]int64{"h100": 3}, ""},
		{"sum", "standard", "6", "prod", map[string]int64{"a100": 2, "h100": 2}, "tier prod class h100: requested 2, available 1"},
		{"remainder", "standard", "5", "nonprod", map[string]int64{"h100": 3}, ""},
		{"prod share", "standard", "5", "prod", map[string]int64{"h100": 3}, "tier prod class h100: requested 3, available 2"},
		{"small", "small", "5", "nonprod", map[string]int64{"h100": 5}, ""},
		{"missing quota", "standard", "", "prod", map[string]int64{"h100": 1}, "requested 1, available 0"},
		{"negative", "standard", "6", "prod", map[string]int64{"h100": -1}, "invalid GPU budget"},
		{"absent tier", "small", "6", "prod", map[string]int64{"h100": 1}, "not provisioned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &api.Organization{Spec: api.OrganizationSpec{Profile: tc.profile, Quotas: api.Quotas{"cpu": "8", "memory": "16Gi"}, AI: &api.AISpec{Tiers: map[string]api.AITierSpec{tc.tier: {GPU: tc.gpu, TokensMonthly: "500.00"}}}}}
			if tc.quota != "" {
				o.Spec.Quotas["gpu"] = tc.quota
			}
			err := ValidateAI(o)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			copy := o.DeepCopy()
			tier := copy.Spec.AI.Tiers[tc.tier]
			tier.GPU["h100"] = 99
			if o.Spec.AI.Tiers[tc.tier].GPU["h100"] == 99 {
				t.Fatal("AI GPU budgets alias after deepcopy")
			}
		})
	}
}
