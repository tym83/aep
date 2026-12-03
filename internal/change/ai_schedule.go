package change

import (
	"context"
	"fmt"
	"math"
	"net/url"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// promotionSchedule uses production evaluation credentials, never copies
// credentials or addresses from the nonproduction candidate evaluation.
func (r *Reconciler) promotionSchedule(ctx context.Context, cr *api.ChangeRequest) (*unstructured.Unstructured, error) {
	// An initial endpoint has no prior production revision to roll back to.
	// Subsequent promotions require a completed production evaluation baseline.
	if cr.Spec.Operation != api.OperationModelPromote || initialEndpoint(cr.Spec) {
		return nil, nil
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	name, _ := d["baselineEvaluation"].(string)
	baseline := aiObject(cr, "Evaluation", name)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(baseline), baseline); err != nil {
		return nil, err
	}
	phase, _, _ := unstructured.NestedString(baseline.Object, "status", "phase")
	observed, _, _ := unstructured.NestedInt64(baseline.Object, "status", "observedGeneration")
	if phase != "Complete" || observed < baseline.GetGeneration() {
		return nil, fmt.Errorf("production baseline must be complete and synchronized")
	}
	template, ok, err := unstructured.NestedMap(baseline.Object, "spec")
	if err != nil || !ok {
		return nil, fmt.Errorf("baseline evaluation has no template")
	}
	for _, key := range []string{"gatewayURL", "bucketEndpoint"} {
		value, _ := template[key].(string)
		u, e := url.Parse(value)
		if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("production baseline requires valid HTTPS %s", key)
		}
	}
	credentials, _ := template["credentials"].(string)
	if credentials == "" || len(validation.IsDNS1123Subdomain(credentials)) > 0 {
		return nil, fmt.Errorf("production baseline requires workload credentials")
	}
	if template["endpoint"] != cr.Spec.Target.Name {
		return nil, fmt.Errorf("baseline endpoint does not match promotion")
	}
	template["revision"], template["digest"] = d["revision"], d["digest"]
	p := r.Policy.AIPromotion[cr.Spec.Organization]
	if err := p.Validate(); err != nil {
		return nil, err
	}
	metric := p.Metric
	if metric == "" {
		metric = "score"
	}
	// EvaluationSchedule currently accepts integer percentages; rounding down
	// preserves the configured upper bound rather than weakening it.
	schedule := aiObject(cr, "EvaluationSchedule", "aep-"+policy.Hash(map[string]any{"endpoint": cr.Spec.Target.Name})[:24])
	schedule.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/endpoint": cr.Spec.Target.Name, "aep.aenix.io/change-uid": string(cr.UID)})
	schedule.Object["spec"] = map[string]any{"organization": cr.Spec.Organization, "template": template, "baseline": name, "interval": "1m0s", "metric": metric, "maxRegressionPercent": int64(math.Floor(p.MaxRegressionPercent)), "lowerIsBetter": false, "suspended": false}
	live := schedule.DeepCopy()
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(live), live); err == nil {
		if live.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || live.GetAnnotations()["aep.aenix.io/endpoint"] != cr.Spec.Target.Name {
			return nil, fmt.Errorf("refusing to adopt a foreign EvaluationSchedule")
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	return schedule, nil
}

func (r *Reconciler) applyPromotionSchedule(ctx context.Context, wanted *unstructured.Unstructured) error {
	if wanted == nil {
		return nil
	}
	live := wanted.DeepCopy()
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(live), live)
	if apierrors.IsNotFound(err) {
		return r.Client.Create(ctx, wanted, client.FieldOwner("aep-change"))
	}
	if err != nil {
		return err
	}
	if live.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || live.GetAnnotations()["aep.aenix.io/endpoint"] != wanted.GetAnnotations()["aep.aenix.io/endpoint"] {
		return fmt.Errorf("refusing to adopt a foreign EvaluationSchedule")
	}
	actual, _, _ := unstructured.NestedMap(live.Object, "spec")
	desired, _, _ := unstructured.NestedMap(wanted.Object, "spec")
	if policy.Hash(actual) == policy.Hash(desired) && live.GetAnnotations()["aep.aenix.io/change-uid"] == wanted.GetAnnotations()["aep.aenix.io/change-uid"] {
		return nil
	}
	wanted.SetUID(live.GetUID())
	wanted.SetResourceVersion(live.GetResourceVersion())
	return r.Client.Patch(ctx, wanted, client.Apply, client.FieldOwner("aep-change"), client.ForceOwnership)
}

func (r *Reconciler) suspendRollbackSchedule(ctx context.Context, cr *api.ChangeRequest) error {
	if cr.Spec.Operation != api.OperationModelRollback {
		return nil
	}
	u := aiObject(cr, "EvaluationSchedule", "aep-"+policy.Hash(map[string]any{"endpoint": cr.Spec.Target.Name})[:24])
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if u.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || u.GetAnnotations()["aep.aenix.io/endpoint"] != cr.Spec.Target.Name {
		return fmt.Errorf("refusing to suspend a foreign EvaluationSchedule")
	}
	suspended, _, _ := unstructured.NestedBool(u.Object, "spec", "suspended")
	if suspended {
		return nil
	}
	patch := aiObject(cr, "EvaluationSchedule", u.GetName())
	patch.SetUID(u.GetUID())
	patch.SetResourceVersion(u.GetResourceVersion())
	patch.Object["spec"] = map[string]any{"suspended": true}
	return r.Client.Patch(ctx, patch, client.Apply, client.FieldOwner("aep-change"), client.ForceOwnership)
}
