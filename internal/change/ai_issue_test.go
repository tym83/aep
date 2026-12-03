package change

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func issueRequest() *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Operation = api.OperationAPIKeyIssue
	cr.Spec.Target.Name = "app-key"
	cr.Spec.Desired = rawJSON(`{"owner":"app","project":"payments","component":"chat","allowedModels":["approved"],"budgetMonthly":"10.00","secretNamespace":"dp-payments","secretName":"llm-conn"}`)
	return cr
}
func TestAIKeyIssue(t *testing.T) {
	t.Run("generated", func(t *testing.T) { testAIKeyIssue(t, false) })
	t.Run("external", func(t *testing.T) { testAIKeyIssue(t, true) })
}
func testAIKeyIssue(t *testing.T, external bool) {
	ctx := context.Background()
	cr := issueRequest()
	desired, _ := DesiredMap(cr.Spec)
	if external {
		delete(desired, "secretNamespace")
		delete(desired, "secretName")
		desired["externalSecretRef"] = map[string]any{"name": "vault-key", "key": "OPENAI_API_KEY"}
	}
	desired["expiresAt"] = "2099-01-01T03:00:00+03:00"
	desired["limits"] = map[string]any{"requestsPerMinute": int64(60), "tokensPerMinute": int64(9223372036854775807), "maxConcurrency": int64(2)}
	desired["allowedCIDRs"] = []string{"192.0.2.0/24", "2001:db8::/32"}
	cr.Spec.Desired.Raw, _ = json.Marshal(desired)
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	org := &api.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme", UID: "org-uid"}, Spec: api.OrganizationSpec{AI: &api.AISpec{Tiers: map[string]api.AITierSpec{"prod": {TokensMonthly: "10", Models: api.AIModels{Allowed: []string{"approved"}}}}}}}
	org.Status.Conditions = []metav1.Condition{{Type: "AIReady", Status: metav1.ConditionTrue, ObservedGeneration: org.Generation}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(org).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			switch value := object.(type) {
			case *api.Organization:
			case *unstructured.Unstructured:
				if value.GetKind() != "APIKey" {
					t.Fatalf("unexpected material/resource read: %s", value.GetKind())
				}
			default:
				t.Fatalf("unexpected material/resource read: %T", object)
			}
			return c.Get(ctx, key, object, opts...)
		},
	}).Build()
	h := aiKeyIssueHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	cr.Status.Approvals = []api.ChangeApproval{approval(cr.Spec.Requester, []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	if _, err := h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("self issuance accepted")
	}
	cr.Status.Approvals = []api.ChangeApproval{approval("bob", []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	result, err := h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending {
		t.Fatalf("%+v %v", result, err)
	}
	key := aiObject(cr, "APIKey", "app-key")
	if err := c.Get(ctx, client.ObjectKeyFromObject(key), key); err != nil {
		t.Fatal(err)
	}
	spec := key.Object["spec"].(map[string]any)
	if spec["expiresAt"] != "2099-01-01T00:00:00Z" {
		t.Fatal("expiry was dropped or not normalized", spec)
	}
	limits := spec["limits"].(map[string]any)
	if limits["tokensPerMinute"] != int64(9223372036854775807) || limits["requestsPerMinute"] != int64(60) || limits["maxConcurrency"] != int64(2) {
		t.Fatal("limits changed", limits)
	}
	cidrs := spec["allowedCIDRs"].([]any)
	if len(cidrs) != 2 || cidrs[0] != "192.0.2.0/24" || cidrs[1] != "2001:db8::/32" {
		t.Fatal("CIDRs changed", cidrs)
	}
	if external {
		ref := spec["externalSecretRef"].(map[string]any)
		if ref["name"] != "vault-key" || ref["key"] != "OPENAI_API_KEY" || spec["secretTarget"] != nil || key.GetNamespace() != "tenant-acme-prod" {
			t.Fatal("incorrect external reference", spec)
		}
	} else {
		target := spec["secretTarget"].(map[string]any)
		if target["cluster"] != "workload" || target["namespace"] != "dp-payments" || target["key"] != "api_key" || spec["externalSecretRef"] != nil {
			t.Fatal("incorrect generated target", spec)
		}
	}
	if key.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" {
		t.Fatal("missing GitOps ownership")
	}
	if _, has := key.Object["data"]; has {
		t.Fatal("key material in declaration")
	}
	key.Object["status"] = map[string]any{"phase": "Active", "observedGeneration": int64(0)}
	if err := c.Update(ctx, key); err != nil {
		t.Fatal(err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Executed {
		t.Fatalf("%+v %v", result, err)
	}
	tier := org.Spec.AI.Tiers["prod"]
	tier.TokensMonthly = "9"
	org.Spec.AI.Tiers["prod"] = tier
	if err := c.Get(ctx, client.ObjectKey{Name: "acme"}, org); err != nil {
		t.Fatal(err)
	}
	org.Spec.AI.Tiers["prod"] = tier
	if err := c.Update(ctx, org); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("policy decrease ignored")
	}
}
func TestAIKeyIssueValidation(t *testing.T) {
	cr := issueRequest()
	if err := ValidateSpec(cr.Spec, testNow); err != nil {
		t.Fatal(err)
	}
	if ok, _ := StandardEligible(cr.Spec, nil, policy.Default()); ok {
		t.Fatal("issuance cannot be standard")
	}
	cr.Spec.Desired = rawJSON(`{"owner":"app","project":"p","component":"c","allowedModels":["*"],"budgetMonthly":"1","secretNamespace":"dp-p","secretName":"key"}`)
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("wildcard model admitted")
	}
	cr = issueRequest()
	cr.Spec.Model = api.ModelEmergency
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("emergency issuance admitted")
	}
}

func TestAIKeyIssueExpiryValidation(t *testing.T) {
	for _, value := range []any{"", "tomorrow", 42, nil, testNow.Format(time.RFC3339), testNow.Add(-time.Second).Format(time.RFC3339), "2099-01-01T00:00:00.5Z"} {
		cr := issueRequest()
		d, _ := DesiredMap(cr.Spec)
		d["expiresAt"] = value
		cr.Spec.Desired.Raw, _ = json.Marshal(d)
		if err := ValidateSpec(cr.Spec, testNow); err == nil {
			t.Fatalf("accepted expiry %v", value)
		}
	}
}

func TestAIKeyIssueExpiresDuringApproval(t *testing.T) {
	ctx := context.Background()
	cr := issueRequest()
	now := time.Now().UTC().Truncate(time.Second)
	d, _ := DesiredMap(cr.Spec)
	d["expiresAt"] = now.Add(-time.Minute).Format(time.RFC3339)
	cr.Spec.Desired.Raw, _ = json.Marshal(d)
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	org := &api.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme", UID: "org-uid"}, Spec: api.OrganizationSpec{AI: &api.AISpec{Tiers: map[string]api.AITierSpec{"prod": {TokensMonthly: "10"}}}}}
	org.Status.Conditions = []metav1.Condition{{Type: "AIReady", Status: metav1.ConditionTrue}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(org).Build()
	h := aiKeyIssueHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	cr.Status.Approvals = []api.ChangeApproval{approval("bob", []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	if _, err := h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("issued expired key")
	}
	key := aiObject(cr, "APIKey", cr.Spec.Target.Name)
	if err := c.Get(ctx, client.ObjectKeyFromObject(key), key); err == nil {
		t.Fatal("expired key created")
	}
}

func TestAIKeyRestrictionsValidation(t *testing.T) {
	for _, extra := range []string{
		`"limits":null`, `"limits":[]`, `"limits":{"requestsPerMinute":0}`,
		`"limits":{"tokensPerMinute":-1}`, `"limits":{"maxConcurrency":1.5}`,
		`"limits":{"maxConcurrency":2147483648}`, `"limits":{"tokensPerMinute":9223372036854775808}`,
		`"limits":{"unknown":1}`, `"limits":{"tokensPerMinute":"100"}`, `"limits":{"tokensPerMinute":null}`,
		`"allowedCIDRs":null`, `"allowedCIDRs":"192.0.2.0/24"`, `"allowedCIDRs":["invalid"]`,
		`"allowedCIDRs":["192.0.2.1/24","192.0.2.0/24"]`, `"allowedCIDRs":["2001:db8::/129"]`,
	} {
		t.Run(extra, func(t *testing.T) {
			cr := issueRequest()
			raw := cr.Spec.Desired.Raw
			cr.Spec.Desired = rawJSON(string(raw[:len(raw)-1]) + "," + extra + "}")
			if err := ValidateSpec(cr.Spec, testNow); err == nil {
				t.Fatal("accepted invalid restrictions")
			}
		})
	}
}

func TestAIKeyMaterialSourceValidation(t *testing.T) {
	for _, ref := range []any{nil, "secret", map[string]any{"name": "s"}, map[string]any{"name": "s", "key": "k", "namespace": "other"}, map[string]any{"name": "../secret", "key": "k"}, map[string]any{"name": "secret", "key": ""}, map[string]any{"name": "secret", "key": "../key"}} {
		cr := issueRequest()
		d, _ := DesiredMap(cr.Spec)
		delete(d, "secretNamespace")
		delete(d, "secretName")
		d["externalSecretRef"] = ref
		cr.Spec.Desired.Raw, _ = json.Marshal(d)
		if err := ValidateSpec(cr.Spec, testNow); err == nil {
			t.Fatalf("accepted invalid ref %v", ref)
		}
	}
	cr := issueRequest()
	d, _ := DesiredMap(cr.Spec)
	d["externalSecretRef"] = map[string]any{"name": "s", "key": "k"}
	cr.Spec.Desired.Raw, _ = json.Marshal(d)
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("accepted two material sources")
	}
	delete(d, "externalSecretRef")
	delete(d, "secretNamespace")
	delete(d, "secretName")
	cr.Spec.Desired.Raw, _ = json.Marshal(d)
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("accepted no material source")
	}
}
