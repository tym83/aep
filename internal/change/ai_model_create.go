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
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func validateModelCreation(s api.ChangeRequestSpec, d map[string]any) error {
	spec, creates := d["modelSpec"].(map[string]any)
	source, hasSource := d["sourceModel"].(string)
	_, hasSpecField := d["modelSpec"]
	_, hasSourceField := d["sourceModel"]
	if !hasSpecField && !hasSourceField {
		return nil
	}
	if !creates || len(spec) == 0 || !hasSource || source == "" || len(validation.IsDNS1123Label(source)) > 0 || s.Target.Environment != "prod" {
		return fmt.Errorf("initial Model creation requires modelSpec, a nonprod sourceModel and prod target")
	}
	requested, _ := d["trustRemoteCode"].(bool)
	actual, _ := spec["trustRemoteCode"].(bool)
	if requested != actual {
		return fmt.Errorf("trustRemoteCode must match the reviewed Model spec")
	}
	return nil
}

// Creation is authorized against the nonprod model's actual reconciled spec and
// digest. Credentials are references only; AEP never copies source Secrets.
func (h modelApproveHandler) creationBefore(ctx context.Context, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI management client required")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	if err = requireModelApprove(cr.Spec, d, now); err != nil {
		return nil, err
	}
	source := aiObject(cr, "Model", d["sourceModel"].(string))
	source.SetNamespace("tenant-" + cr.Spec.Organization + "-nonprod")
	if err = h.client.Get(ctx, client.ObjectKeyFromObject(source), source); err != nil {
		return nil, err
	}
	digest, _, _ := unstructured.NestedString(source.Object, "status", "digest")
	observed, _, _ := unstructured.NestedInt64(source.Object, "status", "observedGeneration")
	phase, _, _ := unstructured.NestedString(source.Object, "status", "phase")
	if source.GetUID() == "" || source.GetDeletionTimestamp() != nil || phase != "Ready" || observed < source.GetGeneration() || digest != d["digest"] {
		return nil, fmt.Errorf("nonprod source must be Ready at the requested digest and current generation")
	}
	spec, _ := source.Object["spec"].(map[string]any)
	if policy.Hash(spec) != policy.Hash(d["modelSpec"].(map[string]any)) {
		return nil, fmt.Errorf("reviewed Model spec differs from nonprod source")
	}
	target := aiObject(cr, "Model", cr.Spec.Target.Name)
	err = h.client.Get(ctx, client.ObjectKeyFromObject(target), target)
	if err == nil {
		if target.GetDeletionTimestamp() != nil || target.GetAnnotations()["aep.aenix.io/change-uid"] != string(cr.UID) || target.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || policy.Hash(map[string]any{"spec": target.Object["spec"]}) != policy.Hash(map[string]any{"spec": spec}) {
			return nil, fmt.Errorf("production Model already exists outside this creation change")
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	state := map[string]any{"sourceUID": string(source.GetUID()), "spec": spec, "digest": digest}
	raw, _ := json.Marshal(state)
	// Our own materialization does not invalidate the reviewed absent target.
	return []api.BindingSnapshot{
		{BindingKind: "ModelSource", Name: source.GetNamespace() + "/" + source.GetName(), Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)},
		{BindingKind: "Model", Name: target.GetNamespace() + "/" + target.GetName(), Exists: false, CapturedAt: metav1.NewTime(now)},
	}, nil
}
func (h modelApproveHandler) ensureCreatedModel(ctx context.Context, cr *api.ChangeRequest) (bool, error) {
	d, _ := DesiredMap(cr.Spec)
	target := aiObject(cr, "Model", cr.Spec.Target.Name)
	err := h.client.Get(ctx, client.ObjectKeyFromObject(target), target)
	if apierrors.IsNotFound(err) {
		target.Object["spec"] = d["modelSpec"]
		target.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/change-uid": string(cr.UID)})
		return false, h.client.Create(ctx, target, client.FieldOwner("aep-change"))
	}
	if err != nil {
		return false, err
	}
	// Re-check ownership/spec here as well, closing races after the before read.
	if target.GetDeletionTimestamp() != nil || target.GetAnnotations()["aep.aenix.io/change-uid"] != string(cr.UID) || policy.Hash(map[string]any{"spec": target.Object["spec"]}) != policy.Hash(map[string]any{"spec": d["modelSpec"]}) {
		return false, fmt.Errorf("production Model changed during creation")
	}
	digest, _, _ := unstructured.NestedString(target.Object, "status", "digest")
	observed, _, _ := unstructured.NestedInt64(target.Object, "status", "observedGeneration")
	if observed < target.GetGeneration() || digest == "" {
		return false, nil
	}
	if digest != d["digest"] {
		return false, fmt.Errorf("production Model digest differs from approved nonprod digest")
	}
	return true, nil
}
