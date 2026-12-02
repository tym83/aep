package change

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func revisionRequest() *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Operation = api.OperationModelPromote
	cr.Spec.Target.Name = "endpoint"
	cr.Spec.Desired = rawJSON(`{"revision":"next","digest":"sha256:` + strings.Repeat("a", 64) + `","model":"model","evaluation":"candidate","baselineEvaluation":"baseline","safetyEvaluation":"safety"}`)
	return cr
}

func TestModelRevisionWeightsAndStandardRollback(t *testing.T) {
	cr := revisionRequest()
	endpoint := aiObject(cr, "InferenceEndpoint", "endpoint")
	endpoint.Object["spec"] = map[string]any{"revisions": []any{map[string]any{"name": "old", "digest": "sha256:" + strings.Repeat("b", 64), "weight": int64(100)}}}
	revisions, err := desiredRevisions(endpoint, cr.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(revisions) != 2 || revisions[0].(map[string]any)["weight"] != int64(90) || revisions[1].(map[string]any)["weight"] != int64(10) {
		t.Fatal(revisions)
	}
	endpoint.Object["spec"].(map[string]any)["revisions"] = revisions
	history := []api.ChangeRequest{{ObjectMeta: metav1.ObjectMeta{Name: "promoted"}, Spec: cr.Spec, Status: api.ChangeRequestStatus{Phase: api.PhaseApplied, TargetKey: TargetKey(cr.Spec)}}}
	cr.Spec.Operation = api.OperationModelRollback
	cr.Spec.Model = api.ModelStandard
	cr.Spec.Desired = rawJSON(`{"revision":"next","digest":"sha256:` + strings.Repeat("a", 64) + `"}`)
	if err := ValidateSpec(cr.Spec, testNow); err != nil {
		t.Fatal(err)
	}
	if ok, _ := StandardEligible(cr.Spec, history, policy.Default()); !ok {
		t.Fatal("applied rollback not standard")
	}
	revisions, err = desiredRevisions(endpoint, cr.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if revisions[0].(map[string]any)["weight"] != int64(0) || revisions[1].(map[string]any)["weight"] != int64(100) {
		t.Fatal(revisions)
	}
	cr.Spec.Desired = rawJSON(`{"revision":"next","digest":"sha256:` + strings.Repeat("c", 64) + `"}`)
	if ok, _ := StandardEligible(cr.Spec, history, policy.Default()); ok {
		t.Fatal("different digest standard")
	}
	if _, err := desiredRevisions(endpoint, cr.Spec); err == nil {
		t.Fatal("revision retargeted")
	}
}

func promotionFixture(t *testing.T) (*api.ChangeRequest, client.Client) {
	t.Helper()
	cr := revisionRequest()
	digest := "sha256:" + strings.Repeat("a", 64)
	oldDigest := "sha256:" + strings.Repeat("b", 64)
	objects := []client.Object{}
	for _, tier := range []string{"nonprod", "prod"} {
		m := aiObject(cr, "Model", "model")
		m.SetNamespace("tenant-acme-" + tier)
		m.SetGeneration(1)
		m.Object["status"] = map[string]any{"observedGeneration": int64(1), "digest": digest, "signedBy": "trusted", "aibomURI": "s3://artifacts/bom"}
		objects = append(objects, m)
	}
	for _, name := range []string{"candidate", "baseline", "safety"} {
		e := aiObject(cr, "Evaluation", name)
		e.SetGeneration(1)
		e.SetNamespace("tenant-acme-nonprod")
		kind, revision, pin := "general", "next", digest
		scores := map[string]any{"score": float64(90)}
		if name == "baseline" {
			e.SetNamespace("tenant-acme-prod")
			revision = "old"
			pin = oldDigest
		}
		if name == "safety" {
			kind = "safety"
			scores = map[string]any{"failure_rate": float64(0)}
		}
		e.Object["spec"] = map[string]any{"endpoint": "endpoint", "revision": revision, "digest": pin, "suite": map[string]any{"kind": kind, "bucket": "dataset", "key": "test", "versionID": "v1", "sha256": strings.Repeat("c", 64)}}
		e.Object["status"] = map[string]any{"observedGeneration": int64(1), "phase": "Complete", "scores": scores}
		objects = append(objects, e)
	}
	endpoint := aiObject(cr, "InferenceEndpoint", "endpoint")
	endpoint.Object["spec"] = map[string]any{"revisions": []any{map[string]any{"name": "old", "digest": oldDigest, "weight": int64(100)}}}
	objects = append(objects, endpoint)
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return cr, fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.ChangeRequest{}).WithObjects(objects...).Build()
}

func TestAIPromotionAutomaticConditions(t *testing.T) {
	ctx := context.Background()
	cr, c := promotionFixture(t)
	if got := AIPromotionFailures(ctx, c, cr, policy.AIPromotionPolicy{}); len(got) > 0 {
		t.Fatal(got)
	}
	candidate := aiObject(cr, "Evaluation", "candidate")
	candidate.SetNamespace("tenant-acme-nonprod")
	if err := c.Get(ctx, client.ObjectKeyFromObject(candidate), candidate); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(candidate.Object, float64(72), "status", "scores", "score")
	if err := c.Update(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	failures := AIPromotionFailures(ctx, c, cr, policy.AIPromotionPolicy{MaxRegressionPercent: 5})
	if len(failures) != 1 || !strings.Contains(failures[0], "candidate=72 baseline=90 regression=20%") || !strings.Contains(failures[0], "maximum=5%") {
		t.Fatal(failures)
	}
	r := &Reconciler{Client: c}
	cr.Status.Approvals = []api.ChangeApproval{approval("bob", []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	phase, _, _ := r.evaluateAIOrOrdinaryApprovals(ctx, cr)
	if phase != api.PhasePending {
		t.Fatalf("failed automatic checks must wait, got %s", phase)
	}
	cr.Status.Approvals = append(cr.Status.Approvals, approval("sec", []string{GroupSecurity}, DecisionApprove, testNow))
	phase, _, _ = r.evaluateAIOrOrdinaryApprovals(ctx, cr)
	if phase != api.PhaseApproved {
		t.Fatal(phase)
	}
	// Later missing evidence is surfaced numerically, not turned into rejection.
	if err := c.Delete(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	failures = AIPromotionFailures(ctx, c, cr, policy.AIPromotionPolicy{})
	if !strings.Contains(strings.Join(failures, ";"), "available=0, required=1") {
		t.Fatal(failures)
	}
}

func TestAIPromotionFourEyes(t *testing.T) {
	cr := revisionRequest()
	combined := []string{GroupApprover("acme"), GroupSecurity}
	for _, user := range []string{"alice", "bob", "system:serviceaccount:test:robot"} {
		approvals := []api.ChangeApproval{approval(user, combined, DecisionApprove, testNow), approval(user, combined, DecisionApprove, testNow)}
		phase, _, _ := EvaluateAIPromotionApprovals(cr.Spec, approvals, true)
		if phase != api.PhasePending {
			t.Fatalf("%s bypassed distinct humans", user)
		}
	}
	approvals := []api.ChangeApproval{approval("bob", []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	phase, _, _ := EvaluateAIPromotionApprovals(cr.Spec, approvals, false)
	if phase != api.PhaseApproved {
		t.Fatal(phase)
	}
	phase, _, _ = EvaluateApprovals(cr.Spec, approvals)
	if phase != api.PhasePending {
		t.Fatal("ordinary approval evaluation bypassed automatic conditions")
	}
}

func TestPromotionRechecksConditionsBeforeApply(t *testing.T) {
	ctx := context.Background()
	cr, c := promotionFixture(t)
	cr.SetCreationTimestamp(metav1.NewTime(testNow))
	cr.Status.Phase = api.PhaseApplying
	cr.Status.Approvals = []api.ChangeApproval{approval("bob", []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	if err := c.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	candidate := aiObject(cr, "Evaluation", "candidate")
	candidate.SetNamespace("tenant-acme-nonprod")
	if err := c.Get(ctx, client.ObjectKeyFromObject(candidate), candidate); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(candidate.Object, float64(70), "status", "scores", "score")
	if err := c.Update(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: c}
	if _, err := r.applying(ctx, cr, testNow); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(cr.Status.Conditions, "AIAutomaticConditions")
	if cr.Status.Phase != api.PhasePending || condition == nil || condition.Reason != "SecurityApprovalRequired" {
		t.Fatalf("%+v", cr.Status)
	}
	endpoint := aiObject(cr, "InferenceEndpoint", "endpoint")
	if err := c.Get(ctx, client.ObjectKeyFromObject(endpoint), endpoint); err != nil {
		t.Fatal(err)
	}
	revisions, _, _ := unstructured.NestedSlice(endpoint.Object, "spec", "revisions")
	if len(revisions) != 1 {
		t.Fatal("promoted without security review")
	}
}

func TestRevisionApplyUsesChangeManagerAndStaleGuard(t *testing.T) {
	ctx := context.Background()
	cr := revisionRequest()
	endpoint := aiObject(cr, "InferenceEndpoint", "endpoint")
	endpoint.SetUID("endpoint-uid")
	endpoint.Object["spec"] = map[string]any{"revisions": []any{map[string]any{"name": "old", "digest": "sha256:" + strings.Repeat("b", 64), "weight": int64(100)}}}
	patches := 0
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(endpoint).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		options := &client.PatchOptions{}
		for _, opt := range opts {
			opt.ApplyToPatch(options)
		}
		if options.FieldManager != "aep-change" || obj.GetNamespace() != "tenant-acme-prod" {
			t.Fatal("wrong writer or namespace")
		}
		live := endpoint.DeepCopy()
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			return err
		}
		live.Object["spec"].(map[string]any)["revisions"] = obj.(*unstructured.Unstructured).Object["spec"].(map[string]any)["revisions"]
		live.SetAnnotations(obj.GetAnnotations())
		patches++
		return c.Update(ctx, live)
	}}).Build()
	h := modelRevisionHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.Apply(ctx, nil, cr)
	if err != nil || !res.Executed {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = h.Apply(ctx, nil, cr)
	if err != nil || !res.Executed || patches != 1 {
		t.Fatalf("retry %+v %v patches=%d", res, err, patches)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(endpoint), endpoint); err != nil {
		t.Fatal(err)
	}
	endpoint.Object["spec"].(map[string]any)["suspended"] = true
	if err := c.Update(ctx, endpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("post-apply drift ignored")
	}
}

func TestGitOpsEndpointSpecMatchesOnlyRevisionChange(t *testing.T) {
	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprint(drift), func(t *testing.T) {
			ctx := context.Background()
			cr := revisionRequest()
			endpoint := aiObject(cr, "InferenceEndpoint", "endpoint")
			endpoint.SetUID("endpoint-uid")
			endpoint.Object["spec"] = map[string]any{"suspended": false, "revisions": []any{map[string]any{"name": "stable", "digest": "sha256:" + strings.Repeat("b", 64), "weight": int64(100)}}}
			revisions, err := desiredRevisions(endpoint, cr.Spec)
			if err != nil {
				t.Fatal(err)
			}
			expected := map[string]any{"suspended": drift, "revisions": revisions}
			d, _ := DesiredMap(cr.Spec)
			d["endpointSpec"] = expected
			raw, _ := json.Marshal(d)
			cr.Spec.Desired = rawJSON(string(raw))
			patches := 0
			c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(endpoint).WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				patches++
				return nil
			}}).Build()
			h := modelRevisionHandler{c}
			cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
			if err != nil {
				t.Fatal(err)
			}
			result, err := h.Apply(ctx, nil, cr)
			if drift {
				if err == nil || patches != 0 {
					t.Fatal("unrelated GitOps changes applied")
				}
			} else if err != nil || !result.Executed || patches != 1 {
				t.Fatalf("%+v %v", result, err)
			}
		})
	}
}
