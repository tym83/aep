package change

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func initialEndpoint(s api.ChangeRequestSpec) bool {
	d, _ := DesiredMap(s)
	return d["initial"] == true
}
func requireInitialEndpoint(d map[string]any) error {
	if d["initial"] != true {
		return fmt.Errorf("initial must be true when present")
	}
	spec, ok := d["endpointSpec"].(map[string]any)
	if !ok {
		return fmt.Errorf("initial promotion requires endpointSpec")
	}
	revisions, ok := spec["revisions"].([]any)
	if !ok || len(revisions) != 1 {
		return fmt.Errorf("initial endpoint requires exactly one revision")
	}
	rev, ok := revisions[0].(map[string]any)
	if !ok {
		return fmt.Errorf("invalid initial revision")
	}
	model, _ := rev["model"].(map[string]any)
	if rev["name"] != d["revision"] || rev["digest"] != d["digest"] || rev["weight"] != float64(100) || d["weight"] != float64(100) || rev["mirror"] == true || model["name"] != d["model"] || (model["kind"] != nil && model["kind"] != "Model") {
		return fmt.Errorf("initial endpoint requires the evaluated Model and digest at weight 100 without mirroring")
	}
	return nil
}
func endpointCurrentReady(u *unstructured.Unstructured) bool {
	state, _, _ := unstructured.NestedString(u.Object, "status", "state")
	observed, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return state == "Ready" && observed >= u.GetGeneration() && u.GetDeletionTimestamp() == nil
}
func (h modelRevisionHandler) initialBefore(ctx context.Context, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI management client required")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	if err = requireModelRevision(cr.Spec, d, now); err != nil {
		return nil, err
	}
	source := aiObject(cr, "InferenceEndpoint", cr.Spec.Target.Name)
	source.SetNamespace("tenant-" + cr.Spec.Organization + "-nonprod")
	if err = h.client.Get(ctx, client.ObjectKeyFromObject(source), source); err != nil {
		return nil, err
	}
	spec, _ := source.Object["spec"].(map[string]any)
	if source.GetUID() == "" || !endpointCurrentReady(source) || endpointSpecHash(spec) != endpointSpecHash(d["endpointSpec"].(map[string]any)) {
		return nil, fmt.Errorf("initial endpoint must match the current Ready nonprod endpoint spec")
	}
	model := aiObject(cr, "Model", d["model"].(string))
	if err = h.client.Get(ctx, client.ObjectKeyFromObject(model), model); err != nil {
		return nil, err
	}
	digest, _, _ := unstructured.NestedString(model.Object, "status", "digest")
	phase, _, _ := unstructured.NestedString(model.Object, "status", "phase")
	observed, _, _ := unstructured.NestedInt64(model.Object, "status", "observedGeneration")
	if model.GetUID() == "" || model.GetDeletionTimestamp() != nil || phase != "Ready" || observed < model.GetGeneration() || digest != d["digest"] {
		return nil, fmt.Errorf("production Model must be current and Ready at the evaluated digest")
	}
	target := aiObject(cr, "InferenceEndpoint", cr.Spec.Target.Name)
	err = h.client.Get(ctx, client.ObjectKeyFromObject(target), target)
	if err == nil {
		actual, _ := target.Object["spec"].(map[string]any)
		if target.GetDeletionTimestamp() != nil || target.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || target.GetAnnotations()["aep.aenix.io/applied-change"] != string(cr.UID) || endpointSpecHash(actual) != endpointSpecHash(spec) {
			return nil, fmt.Errorf("production endpoint exists outside this initial change")
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	state := map[string]any{"sourceUID": string(source.GetUID()), "spec": spec, "modelUID": string(model.GetUID()), "modelDigest": digest}
	raw, _ := json.Marshal(state)
	return []api.BindingSnapshot{
		{BindingKind: "InferenceEndpointSource", Name: source.GetNamespace() + "/" + source.GetName(), Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)},
		{BindingKind: "InferenceEndpoint", Name: target.GetNamespace() + "/" + target.GetName(), Exists: false, CapturedAt: metav1.NewTime(now)},
	}, nil
}
func (h modelRevisionHandler) applyInitial(ctx context.Context, cr *api.ChangeRequest) (Result, error) {
	phase, _, _ := EvaluateAIPromotionApprovals(cr.Spec, cr.Status.Approvals, true)
	if phase != api.PhaseApproved {
		return Result{}, fmt.Errorf("initial promotion requires distinct approver and security humans")
	}
	live, err := h.initialBefore(ctx, cr, time.Now())
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) != 2 || !SnapshotsEqual(cr.Status.Before, live) {
		return Result{}, fmt.Errorf("initial endpoint source changed after review")
	}
	d, _ := DesiredMap(cr.Spec)
	spec := d["endpointSpec"].(map[string]any)
	target := aiObject(cr, "InferenceEndpoint", cr.Spec.Target.Name)
	err = h.client.Get(ctx, client.ObjectKeyFromObject(target), target)
	if apierrors.IsNotFound(err) {
		target.Object["spec"] = spec
		target.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/applied-change": string(cr.UID), "aep.aenix.io/applied-spec-hash": policy.Hash(spec)})
		if err = h.client.Create(ctx, target, client.FieldOwner("aep-change")); err != nil {
			return Result{}, err
		}
		return Result{Pending: true, Message: "Initial endpoint created; waiting for cozyai readiness"}, nil
	}
	if err != nil {
		return Result{}, err
	}
	actual, _ := target.Object["spec"].(map[string]any)
	if target.GetAnnotations()["aep.aenix.io/applied-change"] != string(cr.UID) || endpointSpecHash(actual) != endpointSpecHash(spec) {
		return Result{}, fmt.Errorf("initial endpoint changed during creation")
	}
	if !endpointCurrentReady(target) {
		return Result{Pending: true, Message: "Waiting for initial endpoint readiness"}, nil
	}
	return Result{Executed: true, Message: "Initial production endpoint Ready; establish a production evaluation baseline before subsequent canary promotion"}, nil
}
