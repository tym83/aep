package change

import (
	"context"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func budgetRequest() *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Operation = api.OperationAIBudgetChange
	cr.Spec.Target.Name = "acme"
	cr.Spec.Desired = rawJSON(`{"gpu":{"h100":1},"tokensMonthly":"5.00"}`)
	return cr
}

func TestAIBudgetApplyPreservesPolicyAndRemovesClasses(t *testing.T) {
	ctx := context.Background()
	cr := budgetRequest()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	org := &api.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme", UID: "org-uid"}, Spec: api.OrganizationSpec{Profile: "standard", Quotas: api.Quotas{"cpu": "2", "memory": "4Gi", "gpu": "4"}, AI: &api.AISpec{ContentLogging: "hashed", Tiers: map[string]api.AITierSpec{"prod": {GPU: map[string]int64{"a100": 1, "h100": 1}, TokensMonthly: "10", Models: api.AIModels{RequireSigned: true}}}}}}
	patches := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(org).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
		options := &client.PatchOptions{}
		for _, opt := range opts {
			opt.ApplyToPatch(options)
		}
		if options.FieldManager != "aep-change" {
			t.Fatal("wrong field manager")
		}
		patches++
		return c.Patch(ctx, o, p, opts...)
	}}).Build()
	h := aiBudgetHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.Apply(ctx, nil, cr)
	if err != nil || !result.Executed {
		t.Fatalf("%+v %v", result, err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "acme"}, org); err != nil {
		t.Fatal(err)
	}
	tier := org.Spec.AI.Tiers["prod"]
	if len(tier.GPU) != 1 || tier.GPU["h100"] != 1 || tier.TokensMonthly != "5.00" || !tier.Models.RequireSigned || org.Spec.AI.ContentLogging != "hashed" || org.Spec.Quotas["gpu"] != "4" {
		t.Fatalf("%+v", org.Spec)
	}
	if _, err := h.Apply(ctx, nil, cr); err != nil || patches != 1 {
		t.Fatalf("retry: %v patches=%d", err, patches)
	}
	cr.Spec.Desired = rawJSON(`{"gpu":{"h100":3}}`)
	if _, err := h.Before(ctx, nil, cr, testNow); err == nil {
		t.Fatal("exceeded tier share")
	}
}

func TestAIBudgetApprovalsAndStandardCeilings(t *testing.T) {
	cr := budgetRequest()
	if err := ValidateSpec(cr.Spec, testNow); err != nil {
		t.Fatal(err)
	}
	if _, ok := EligibleRole(cr.Spec, []string{GroupApprover("acme"), GroupSecurity}); ok {
		t.Fatal("budget accepted without platform")
	}
	if role, ok := EligibleRole(cr.Spec, []string{GroupPlatformTeam}); !ok || role != RolePlatform {
		t.Fatal("platform not eligible")
	}
	cfg := policy.Default()
	cfg.AIBudgetStandard = map[string]map[string]policy.AIBudgetCeiling{"acme": {"prod": {GPU: map[string]int64{"h100": 1}, TokensMonthly: "5.00"}}}
	cr.Spec.Model = api.ModelStandard
	if ok, _ := StandardEligible(cr.Spec, nil, cfg); !ok {
		t.Fatal("within-ceiling change rejected")
	}
	cr.Spec.Desired = rawJSON(`{"tokensMonthly":"5.000000001"}`)
	if ok, _ := StandardEligible(cr.Spec, nil, cfg); ok {
		t.Fatal("rounded excess admitted")
	}
	cr.Spec.Desired = rawJSON(`{"tokensMonthly":"1/2"}`)
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("fraction accepted as decimal")
	}
	cr.Spec.Desired = rawJSON(`{"gpu":{"unknown":1}}`)
	if ok, _ := StandardEligible(cr.Spec, nil, cfg); ok {
		t.Fatal("unknown class standard")
	}
}
