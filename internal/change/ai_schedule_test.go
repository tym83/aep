package change

import (
	"context"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestPromotionEvaluationSchedule(t *testing.T) {
	ctx := context.Background()
	cr, c := promotionFixture(t)
	baseline := aiObject(cr, "Evaluation", "baseline")
	if err := c.Get(ctx, client.ObjectKeyFromObject(baseline), baseline); err != nil {
		t.Fatal(err)
	}
	spec := baseline.Object["spec"].(map[string]any)
	spec["gatewayURL"] = "https://ai.example"
	spec["bucketEndpoint"] = "https://s3.example"
	spec["credentials"] = "production-evaluator"
	if err := c.Update(ctx, baseline); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: c, Policy: policy.Default()}
	r.Policy.AIPromotion = map[string]policy.AIPromotionPolicy{"acme": {Metric: "score", MaxRegressionPercent: 2.9}}
	schedule, err := r.promotionSchedule(ctx, cr)
	if err != nil {
		t.Fatal(err)
	}
	template, _, _ := unstructured.NestedMap(schedule.Object, "spec", "template")
	if template["credentials"] != "production-evaluator" || template["revision"] != "next" || template["endpoint"] != "endpoint" {
		t.Fatal(template)
	}
	threshold, _, _ := unstructured.NestedInt64(schedule.Object, "spec", "maxRegressionPercent")
	if threshold != 2 {
		t.Fatal(threshold)
	}
	if err := r.applyPromotionSchedule(ctx, schedule); err != nil {
		t.Fatal(err)
	}
	if err := r.applyPromotionSchedule(ctx, schedule.DeepCopy()); err != nil {
		t.Fatal("retry", err)
	}
	current := schedule.DeepCopy()
	if err := c.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
		t.Fatal(err)
	}
	current.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "api"})
	if err := c.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := r.applyPromotionSchedule(ctx, schedule.DeepCopy()); err == nil {
		t.Fatal("foreign monitor adopted")
	}
	cr.Spec.Operation = api.OperationModelRollback
	if err := r.suspendRollbackSchedule(ctx, cr); err == nil {
		t.Fatal("foreign monitor suspended")
	}
	cr.Spec.Operation = api.OperationModelPromote
	delete(spec, "credentials")
	baseline.Object["spec"] = spec
	if err := c.Update(ctx, baseline); err != nil {
		t.Fatal(err)
	}
	if _, err := r.promotionSchedule(ctx, cr); err == nil {
		t.Fatal("nonproduction credentials fallback allowed")
	}
}

func TestRollbackSuspendsEvaluationSchedule(t *testing.T) {
	ctx := context.Background()
	cr, c := promotionFixture(t)
	name := "aep-" + policy.Hash(map[string]any{"endpoint": cr.Spec.Target.Name})[:24]
	monitor := aiObject(cr, "EvaluationSchedule", name)
	monitor.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/endpoint": cr.Spec.Target.Name})
	monitor.Object["spec"] = map[string]any{"suspended": false, "baseline": "baseline", "template": map[string]any{"revision": "next"}}
	if err := c.Create(ctx, monitor); err != nil {
		t.Fatal(err)
	}
	patches := 0
	wrapped := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
		options := &client.PatchOptions{}
		for _, opt := range opts {
			opt.ApplyToPatch(options)
		}
		if options.FieldManager != "aep-change" {
			t.Fatal("wrong manager")
		}
		live := monitor.DeepCopy()
		if err := c.Get(ctx, client.ObjectKeyFromObject(o), live); err != nil {
			return err
		}
		_ = unstructured.SetNestedField(live.Object, true, "spec", "suspended")
		patches++
		return c.Update(ctx, live)
	}})
	r := &Reconciler{Client: wrapped}
	cr.Spec.Operation = api.OperationModelRollback
	if err := r.suspendRollbackSchedule(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if err := r.suspendRollbackSchedule(ctx, cr); err != nil {
		t.Fatal(err)
	}
	if patches != 1 {
		t.Fatal("non-idempotent suspension")
	}
	live := monitor.DeepCopy()
	_ = c.Get(ctx, client.ObjectKeyFromObject(monitor), live)
	baseline, _, _ := unstructured.NestedString(live.Object, "spec", "baseline")
	if baseline != "baseline" {
		t.Fatal("baseline lost")
	}
}
