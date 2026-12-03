package change

import (
	"context"
	"encoding/json"
	api "github.com/tym83/aep/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
	"time"
)

func contentAccessRequest(now time.Time) *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Operation = api.OperationContentLogAccess
	cr.Spec.Target.Name = "payments"
	cr.Spec.Desired = rawJSON(`{"namespace":"tenant-acme-prod","systemUID":"system-uid"}`)
	cr.Spec.Window = &api.ChangeWindow{Start: metav1.NewTime(now.Add(-time.Minute)), End: metav1.NewTime(now.Add(time.Hour))}
	cr.Status.Approvals = []api.ChangeApproval{approval("auditor", []string{"aep-acme-auditor"}, DecisionApprove, now), approval("security", []string{GroupSecurity}, DecisionApprove, now)}
	return cr
}
func TestContentAccessLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	cr := contentAccessRequest(now)
	system := aiObject(cr, "AISystem", "payments")
	system.SetUID("system-uid")
	system.Object["spec"] = map[string]any{"contentLogging": "encrypted-full"}
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(system).Build()
	h := contentAccessHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, now)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r, e := h.Apply(ctx, nil, cr)
		if e != nil || !r.Executed {
			t.Fatalf("%+v %v", r, e)
		}
	}
	cr.Spec.Window.Start = metav1.NewTime(now.Add(time.Minute))
	if r, e := h.Apply(ctx, nil, cr); e != nil || !r.Pending {
		t.Fatalf("future window: %+v %v", r, e)
	}
	cr.Spec.Window.Start = metav1.NewTime(now.Add(-time.Hour))
	cr.Spec.Window.End = metav1.NewTime(now.Add(-time.Minute))
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("expired grant accepted")
	}
	cr.Spec.Window = contentAccessRequest(now).Spec.Window
	cr.Status.Approvals[0].User = cr.Spec.Requester
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("self approval accepted")
	}
	cr.Status.Approvals = contentAccessRequest(now).Status.Approvals
	system.SetUID("replacement")
	if err = c.Update(ctx, system); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("replacement system accepted")
	}
	r := &Reconciler{Client: c}
	bound, ok := r.handler(api.OperationContentLogAccess).(contentAccessHandler)
	if !ok || bound.client != c || !Implemented(api.OperationContentLogAccess) {
		t.Fatal("handler not wired")
	}
	if err = c.Get(ctx, client.ObjectKeyFromObject(system), system); err != nil {
		t.Fatal(err)
	}
	if len(system.Object["spec"].(map[string]any)) != 1 {
		t.Fatal("access changed AI system")
	}
}
func TestContentAccessValidation(t *testing.T) {
	for _, mutation := range []func(*api.ChangeRequest){
		func(c *api.ChangeRequest) { c.Spec.Window = nil },
		func(c *api.ChangeRequest) { c.Spec.Window.End = metav1.NewTime(testNow.Add(25 * time.Hour)) },
		func(c *api.ChangeRequest) { c.Spec.Requester = "service-account-bot" },
		func(c *api.ChangeRequest) {
			d, _ := DesiredMap(c.Spec)
			d["namespace"] = "tenant-other-prod"
			c.Spec.Desired.Raw, _ = json.Marshal(d)
		},
		func(c *api.ChangeRequest) {
			c.Spec.Desired = rawJSON(`{"namespace":"tenant-acme-prod","systemUID":""}`)
		},
	} {
		cr := contentAccessRequest(testNow)
		mutation(cr)
		if ValidateSpec(cr.Spec, testNow) == nil {
			t.Fatal("invalid content grant accepted")
		}
	}
}
