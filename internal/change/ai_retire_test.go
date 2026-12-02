package change

import (
	"context"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func retirementRequest() *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Operation = api.OperationModelRetire
	cr.Spec.Desired = rawJSON(`{"uid":"model-uid","migrations":{"endpoint":{"revision":"replacement","digest":"sha256:` + strings.Repeat("b", 64) + `"}}}`)
	cr.Status.Approvals = []api.ChangeApproval{approval("approver", []string{GroupApprover("acme")}, DecisionApprove, testNow), approval("platform", []string{GroupPlatformTeam}, DecisionApprove, testNow)}
	return cr
}

func TestModelRetirementMigratesBeforeDelete(t *testing.T) {
	ctx := context.Background()
	cr := retirementRequest()
	model := aiObject(cr, "Model", "model")
	model.SetUID("model-uid")
	model.Object["spec"] = map[string]any{"description": "retire me"}
	endpoint := aiObject(cr, "InferenceEndpoint", "endpoint")
	endpoint.SetUID("endpoint-uid")
	endpoint.SetGeneration(1)
	endpoint.Object["spec"] = map[string]any{"publish": map[string]any{"name": "model"}, "revisions": []any{
		map[string]any{"name": "old", "model": map[string]any{"kind": "Model", "name": "model"}, "digest": "sha256:" + strings.Repeat("a", 64), "weight": int64(100)},
		map[string]any{"name": "replacement", "model": map[string]any{"kind": "Model", "name": "new-model"}, "digest": "sha256:" + strings.Repeat("b", 64), "weight": int64(0)},
	}}
	history := revisionRequest()
	history.Name = "previous"
	history.Spec.Operation = api.OperationModelRollback
	history.Spec.Desired = rawJSON(`{"revision":"replacement","digest":"sha256:` + strings.Repeat("b", 64) + `"}`)
	history.Status.Phase = api.PhaseApplied
	history.Status.TargetKey = TargetKey(history.Spec)
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	patches, deletes := 0, 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, endpoint, history).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			options := &client.PatchOptions{}
			for _, opt := range opts {
				opt.ApplyToPatch(options)
			}
			if options.FieldManager != "aep-change" {
				t.Fatal("wrong manager")
			}
			live := endpoint.DeepCopy()
			if err := c.Get(ctx, client.ObjectKeyFromObject(o), live); err != nil {
				return err
			}
			live.Object["spec"].(map[string]any)["revisions"] = o.(*unstructured.Unstructured).Object["spec"].(map[string]any)["revisions"]
			live.SetGeneration(2)
			patches++
			return c.Update(ctx, live)
		},
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			options := &client.DeleteOptions{}
			for _, opt := range opts {
				opt.ApplyToDelete(options)
			}
			if options.Preconditions == nil || *options.Preconditions.UID != "model-uid" || options.Preconditions.ResourceVersion == nil {
				t.Fatal("unguarded deletion")
			}
			deletes++
			return c.Delete(ctx, o, opts...)
		},
	}).Build()
	h := modelRetireHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	history.Status.Phase = api.PhasePending
	if err := c.Update(ctx, history); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Apply(ctx, nil, cr); err == nil || patches != 0 || deletes != 0 {
		t.Fatal("unapplied replacement accepted")
	}
	history.Status.Phase = api.PhaseApplied
	if err := c.Update(ctx, history); err != nil {
		t.Fatal(err)
	}
	extra := endpoint.DeepCopy()
	extra.SetName("new-consumer")
	extra.SetUID("new-uid")
	extra.SetResourceVersion("")
	if err := c.Create(ctx, extra); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Apply(ctx, nil, cr); err == nil || patches != 0 || deletes != 0 {
		t.Fatal("unreviewed consumer accepted")
	}
	underlying := c.(interface{ Unwrap() client.WithWatch }).Unwrap()
	if err := underlying.Delete(ctx, extra); err != nil {
		t.Fatal(err)
	}
	result, err := h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending || patches != 1 || deletes != 0 {
		t.Fatalf("migration %+v %v", result, err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending || deletes != 0 {
		t.Fatalf("readiness %+v %v", result, err)
	}
	live := endpoint.DeepCopy()
	_ = c.Get(ctx, client.ObjectKeyFromObject(endpoint), live)
	live.Object["status"] = map[string]any{"observedGeneration": int64(2), "conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(2), "reason": "Ready", "message": "ready", "lastTransitionTime": testNow.Format("2006-01-02T15:04:05Z")}}}
	if err := c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending || deletes != 1 {
		t.Fatalf("delete %+v %v deletes=%d", result, err, deletes)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Executed {
		t.Fatalf("complete %+v %v", result, err)
	}
	publish, _, _ := unstructured.NestedString(live.Object, "spec", "publish", "name")
	if publish != "model" {
		t.Fatal("consumer alias changed")
	}
}

func TestModelRetirementSeparationAndValidation(t *testing.T) {
	cr := retirementRequest()
	if err := ValidateSpec(cr.Spec, testNow); err != nil {
		t.Fatal(err)
	}
	phase, _, _ := EvaluateApprovals(cr.Spec, cr.Status.Approvals)
	if phase != api.PhaseApproved {
		t.Fatal(phase)
	}
	both := []string{GroupApprover("acme"), GroupPlatformTeam}
	for _, user := range []string{cr.Spec.Requester, "system:serviceaccount:a:b", "single-human"} {
		cr.Status.Approvals = []api.ChangeApproval{approval(user, both, DecisionApprove, testNow)}
		if phase, _, _ := EvaluateApprovals(cr.Spec, cr.Status.Approvals); phase != api.PhasePending {
			t.Fatal("one identity supplied both approvals")
		}
	}
	cr.Spec.Model = api.ModelStandard
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("standard retirement accepted")
	}
	if ok, _ := StandardEligible(cr.Spec, nil, policy.Default()); ok {
		t.Fatal("retirement automatically eligible")
	}
}

func TestModelReferencesIgnorePublishedAliases(t *testing.T) {
	if referencesModel(map[string]any{"publish": map[string]any{"name": "model"}}, "model") {
		t.Fatal("published alias is not a catalog reference")
	}
	if !referencesModel(map[string]any{"baseModel": map[string]any{"name": "model"}}, "model") {
		t.Fatal("default Model kind ignored")
	}
	if referencesModel(map[string]any{"baseModel": map[string]any{"kind": "ClusterModel", "name": "model"}}, "model") {
		t.Fatal("foreign model scope matched")
	}
}

func TestRetirementReviewedModelSpec(t *testing.T) {
	ctx := context.Background()
	cr := retirementRequest()
	cr.Spec.Desired = rawJSON(`{"uid":"model-uid","migrations":{},"modelSpec":{"description":"reviewed"}}`)
	model := aiObject(cr, "Model", "model")
	model.SetUID("model-uid")
	model.Object["spec"] = map[string]any{"description": "live"}
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model).Build()
	h := modelRetireHandler{c}
	if _, err := h.Before(ctx, nil, cr, testNow); err == nil || !strings.Contains(err.Error(), "reviewed Model spec") {
		t.Fatalf("mismatch accepted: %v", err)
	}
	cr.Spec.Desired = rawJSON(`{"uid":"model-uid","migrations":{},"modelSpec":{"description":"live"}}`)
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	cr.Spec.Desired = rawJSON(`{"uid":"model-uid","migrations":{},"modelSpec":{"description":"altered"}}`)
	if _, err := h.Apply(ctx, nil, cr); err == nil || !strings.Contains(err.Error(), "approved snapshot") {
		t.Fatalf("changed declaration accepted: %v", err)
	}
}
