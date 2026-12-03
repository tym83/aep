package change

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func initialEndpointRequest() *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Operation = api.OperationModelPromote
	cr.Spec.Target.Name = "chat"
	cr.Spec.Desired = rawJSON(`{"initial":true,"revision":"first","digest":"sha256:` + strings.Repeat("a", 64) + `","model":"model","weight":100,"evaluation":"quality","safetyEvaluation":"safety","endpointSpec":{"publish":{"name":"chat"},"revisions":[{"name":"first","model":{"kind":"Model","name":"model"},"digest":"sha256:` + strings.Repeat("a", 64) + `","weight":100}]}}`)
	cr.Status.Approvals = []api.ChangeApproval{approval("approver", []string{GroupApprover("acme")}, DecisionApprove, testNow), approval("security", []string{GroupSecurity}, DecisionApprove, testNow)}
	return cr
}
func initialEndpointObjects(cr *api.ChangeRequest) (*unstructured.Unstructured, *unstructured.Unstructured) {
	d, _ := DesiredMap(cr.Spec)
	source := aiObject(cr, "InferenceEndpoint", "chat")
	source.SetNamespace("tenant-acme-nonprod")
	source.SetUID("source-endpoint")
	source.SetGeneration(1)
	source.Object["spec"] = d["endpointSpec"]
	source.Object["status"] = map[string]any{"state": "Ready", "observedGeneration": int64(1)}
	model := aiObject(cr, "Model", "model")
	model.SetUID("production-model")
	model.SetGeneration(1)
	model.Object["status"] = map[string]any{"phase": "Ready", "observedGeneration": int64(1), "digest": d["digest"]}
	return source, model
}
func TestInitialEndpointLifecycle(t *testing.T) {
	ctx := context.Background()
	cr := initialEndpointRequest()
	source, model := initialEndpointObjects(cr)
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(source, model).Build()
	h := modelRevisionHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(cr.Status.Before) != 2 || cr.Status.Before[1].Exists {
		t.Fatal("incorrect absent target snapshot")
	}
	decisions := cr.Status.Approvals
	cr.Status.Approvals = decisions[:1]
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("initial creation without security")
	}
	cr.Status.Approvals = decisions
	for i := 0; i < 2; i++ {
		r, e := h.Apply(ctx, nil, cr)
		if e != nil || !r.Pending {
			t.Fatalf("%+v %v", r, e)
		}
	}
	target := aiObject(cr, "InferenceEndpoint", "chat")
	if err = c.Get(ctx, client.ObjectKeyFromObject(target), target); err != nil {
		t.Fatal(err)
	}
	if target.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" {
		t.Fatal("missing ownership")
	}
	target.SetGeneration(1)
	target.Object["status"] = map[string]any{"state": "Ready", "observedGeneration": int64(0)}
	if err = c.Update(ctx, target); err != nil {
		t.Fatal(err)
	}
	if r, e := h.Apply(ctx, nil, cr); e != nil || !r.Pending {
		t.Fatalf("stale Ready: %+v %v", r, e)
	}
	target.Object["status"].(map[string]any)["observedGeneration"] = int64(1)
	if err = c.Update(ctx, target); err != nil {
		t.Fatal(err)
	}
	if r, e := h.Apply(ctx, nil, cr); e != nil || !r.Executed {
		t.Fatalf("%+v %v", r, e)
	}
	reconciler := &Reconciler{Client: c}
	if schedule, e := reconciler.promotionSchedule(ctx, cr); e != nil || schedule != nil {
		t.Fatalf("initial endpoint cannot auto-rollback without prior revision: %v %v", schedule, e)
	}
	failures := AIPromotionFailures(ctx, c, cr, policy.AIPromotionPolicy{})
	if !strings.Contains(strings.Join(failures, ";"), "initial production baseline revisions=0, required=1") {
		t.Fatal(failures)
	}
}
func TestInitialEndpointRejectsDrift(t *testing.T) {
	for _, mode := range []string{"source UID", "source spec", "model UID", "foreign target"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			cr := initialEndpointRequest()
			source, model := initialEndpointObjects(cr)
			c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(source, model).Build()
			h := modelRevisionHandler{c}
			var err error
			cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "source UID":
				source.SetUID("replacement")
			case "source spec":
				source.Object["spec"].(map[string]any)["description"] = "changed"
			case "model UID":
				model.SetUID("replacement")
			case "foreign target":
				target := aiObject(cr, "InferenceEndpoint", "chat")
				target.Object["spec"] = source.Object["spec"]
				if err = c.Create(ctx, target); err != nil {
					t.Fatal(err)
				}
			}
			if err = c.Update(ctx, source); err != nil {
				t.Fatal(err)
			}
			if err = c.Update(ctx, model); err != nil {
				t.Fatal(err)
			}
			if _, err = h.Apply(ctx, nil, cr); err == nil {
				t.Fatal("accepted drift or adoption")
			}
		})
	}
}
func TestInitialEndpointValidation(t *testing.T) {
	for _, mode := range []string{"weight", "missing spec", "rollback", "false"} {
		cr := initialEndpointRequest()
		d, _ := DesiredMap(cr.Spec)
		switch mode {
		case "weight":
			d["weight"] = float64(10)
		case "missing spec":
			delete(d, "endpointSpec")
		case "rollback":
			cr.Spec.Operation = api.OperationModelRollback
		case "false":
			d["initial"] = false
		}
		cr.Spec.Desired.Raw, _ = json.Marshal(d)
		if ValidateSpec(cr.Spec, testNow) == nil {
			t.Fatal("accepted invalid initial deployment", mode)
		}
	}
}
