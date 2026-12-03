package change

import (
	"context"
	"encoding/json"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func guardrailRequest() *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Operation = api.OperationGuardrailChange
	cr.Spec.Target.Name = "bank"
	cr.Spec.Desired = rawJSON(`{"policy":{"model":"chat","tier":"prod","aiSystem":"payments","pii":{"IBAN":"mask"},"injection":"block","timeoutMillis":1000,"streamMillis":5000}}`)
	cr.Status.Approvals = []api.ChangeApproval{approval("security", []string{GroupSecurity}, DecisionApprove, testNow)}
	return cr
}
func guardrailClient() client.Client {
	s := runtime.NewScheme()
	s.AddKnownTypeWithName(schema.GroupVersionKind{Group: "ai.aenix.io", Version: "v1alpha1", Kind: "AIGuardrails"}, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(schema.GroupVersionKind{Group: "ai.aenix.io", Version: "v1alpha1", Kind: "AIGuardrailsList"}, &unstructured.UnstructuredList{})
	return fake.NewClientBuilder().WithScheme(s).Build()
}
func TestGuardrailLifecycle(t *testing.T) {
	ctx := context.Background()
	cr := guardrailRequest()
	c := guardrailClient()
	h := guardrailHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if cr.Status.Before[0].Exists {
		t.Fatal("unexpected policy")
	}
	for i := 0; i < 2; i++ {
		r, e := h.Apply(ctx, nil, cr)
		if e != nil || !r.Executed {
			t.Fatalf("%+v %v", r, e)
		}
	}
	u := aiObject(cr, "AIGuardrails", "bank")
	if err = c.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		t.Fatal(err)
	}
	if u.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || u.Object["spec"].(map[string]any)["tier"] != "prod" {
		t.Fatal(u)
	}
	u.SetUID("policy-uid")
	if err = c.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	cr.UID = "second-change"
	d, _ := DesiredMap(cr.Spec)
	d["policy"].(map[string]any)["injection"] = "allow"
	cr.Spec.Desired.Raw, _ = json.Marshal(d)
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if r, e := h.Apply(ctx, nil, cr); e != nil || !r.Executed {
		t.Fatalf("%+v %v", r, e)
	}
	if err = c.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		t.Fatal(err)
	}
	if u.Object["spec"].(map[string]any)["injection"] != "allow" {
		t.Fatal("update lost")
	}
	cr.UID = "third-change"
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	u.Object["spec"].(map[string]any)["injection"] = "block"
	if err = c.Update(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("overwrote concurrent policy change")
	}
	cr.Status.Approvals[0].User = cr.Spec.Requester
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("self approved")
	}
}
func TestGuardrailRejectsForeignAndAmbiguous(t *testing.T) {
	ctx := context.Background()
	cr := guardrailRequest()
	c := guardrailClient()
	h := guardrailHandler{c}
	d, _ := DesiredMap(cr.Spec)
	u := aiObject(cr, "AIGuardrails", "bank")
	u.Object["spec"] = d["policy"]
	if err := c.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Before(ctx, nil, cr, testNow); err == nil {
		t.Fatal("adopted foreign policy")
	}
	u.SetName("duplicate")
	u.SetResourceVersion("")
	if err := c.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Target.Name = "new-policy"
	if _, err := h.Before(ctx, nil, cr, testNow); err == nil {
		t.Fatal("accepted ambiguous model binding")
	}
}
func TestGuardrailValidation(t *testing.T) {
	for _, field := range []string{"tier", "injection", "timeoutMillis", "aiSystem", "unknown"} {
		cr := guardrailRequest()
		d, _ := DesiredMap(cr.Spec)
		d["policy"].(map[string]any)[field] = "invalid/value"
		cr.Spec.Desired.Raw, _ = json.Marshal(d)
		if ValidateSpec(cr.Spec, testNow) == nil {
			t.Fatalf("accepted invalid %s", field)
		}
	}
}

func TestGuardrailHandlerWiring(t *testing.T) {
	c := guardrailClient()
	r := &Reconciler{Client: c}
	h, ok := r.handler(api.OperationGuardrailChange).(guardrailHandler)
	if !ok || h.client != c || !Implemented(api.OperationGuardrailChange) {
		t.Fatal("guardrail client not wired")
	}
}
