package change

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"github.com/tym83/aep/internal/policy"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireGuardrail(s api.ChangeRequestSpec, d map[string]any, now time.Time) error {
	if err := requireAIPolicyApproval(s, d, now); err != nil {
		return err
	}
	p, ok := d["policy"].(map[string]any)
	if !ok || len(d) != 1 {
		return fmt.Errorf("guardrail-change requires only a policy object")
	}
	for k := range p {
		if !slices.Contains([]string{"model", "tier", "aiSystem", "pii", "injection", "timeoutMillis", "streamMillis"}, k) {
			return fmt.Errorf("unknown guardrail policy field %s", k)
		}
	}
	model, _ := p["model"].(string)
	system, _ := p["aiSystem"].(string)
	if model == "" || len(model) > 253 || system == "" || len(validation.IsDNS1123Label(system)) > 0 || p["tier"] != s.Target.Environment {
		return fmt.Errorf("policy requires model, aiSystem and matching tier")
	}
	pii, ok := p["pii"].(map[string]any)
	if !ok || len(pii) > 16 {
		return fmt.Errorf("policy.pii must be an object of at most 16 actions")
	}
	for name, value := range pii {
		action, ok := value.(string)
		if name == "" || !ok || !slices.Contains([]string{"allow", "mask", "block"}, action) {
			return fmt.Errorf("invalid PII action for %s", name)
		}
	}
	if p["injection"] != "block" && p["injection"] != "allow" {
		return fmt.Errorf("policy.injection must be block or allow")
	}
	for key, bounds := range map[string][2]float64{"timeoutMillis": {50, 2000}, "streamMillis": {100, 30000}} {
		n, ok := p[key].(float64)
		if !ok || n < bounds[0] || n > bounds[1] || n != float64(int64(n)) {
			return fmt.Errorf("policy.%s must be an integer between %.0f and %.0f", key, bounds[0], bounds[1])
		}
	}
	return nil
}

type guardrailHandler struct{ client client.Client }

func (h guardrailHandler) read(ctx context.Context, cr *api.ChangeRequest) (*unstructured.Unstructured, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI management client required")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	if err = requireGuardrail(cr.Spec, d, time.Now()); err != nil {
		return nil, err
	}
	u := aiObject(cr, "AIGuardrails", cr.Spec.Target.Name)
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("ai.aenix.io/v1alpha1")
	list.SetKind("AIGuardrailsList")
	if err = h.client.List(ctx, list, client.InNamespace(u.GetNamespace())); err != nil {
		return nil, err
	}
	for _, other := range list.Items {
		model, _, _ := unstructured.NestedString(other.Object, "spec", "model")
		if other.GetName() != u.GetName() && other.GetDeletionTimestamp() == nil && model == d["policy"].(map[string]any)["model"] {
			return nil, fmt.Errorf("model already has guardrail policy %s", other.GetName())
		}
	}
	err = h.client.Get(ctx, client.ObjectKeyFromObject(u), u)
	if apierrors.IsNotFound(err) {
		return u, nil
	}
	if err != nil {
		return nil, err
	}
	if u.GetDeletionTimestamp() != nil || u.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" {
		return nil, fmt.Errorf("guardrail policy is deleting or not GitOps-managed")
	}
	return u, nil
}
func guardrailSnapshot(u *unstructured.Unstructured, now time.Time) []api.BindingSnapshot {
	_, exists := u.Object["spec"]
	state := map[string]any{"uid": string(u.GetUID()), "spec": u.Object["spec"]}
	raw, _ := json.Marshal(state)
	return []api.BindingSnapshot{{BindingKind: "AIGuardrails", Name: u.GetNamespace() + "/" + u.GetName(), Exists: exists, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)}}
}
func (h guardrailHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	u, err := h.read(ctx, cr)
	if err != nil {
		return nil, err
	}
	return guardrailSnapshot(u, now), nil
}
func (guardrailHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "restore-spec", Description: "Request a security-approved guardrail-change using the previous policy; never silently remove filtering"}
}
func (h guardrailHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	phase, _, _ := evaluateAIPolicyApprovals(cr.Spec, cr.Status.Approvals)
	if phase != api.PhaseApproved {
		return Result{}, fmt.Errorf("guardrail change requires human security approval")
	}
	u, err := h.read(ctx, cr)
	if err != nil {
		return Result{}, err
	}
	d, _ := DesiredMap(cr.Spec)
	wanted := d["policy"].(map[string]any)
	if u.GetAnnotations()["aep.aenix.io/change-uid"] == string(cr.UID) && policy.Hash(map[string]any{"policy": u.Object["spec"]}) == policy.Hash(map[string]any{"policy": wanted}) {
		return Result{Executed: true, Message: "Guardrail policy persisted for cozyai request-time resolution"}, nil
	}
	if len(cr.Status.Before) != 1 || !SnapshotsEqual(cr.Status.Before, guardrailSnapshot(u, time.Now())) {
		return Result{}, fmt.Errorf("guardrail policy changed after review")
	}
	annotations := u.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations["ai.aenix.io/managed-by"] = "gitops"
	annotations["aep.aenix.io/change-uid"] = string(cr.UID)
	if !cr.Status.Before[0].Exists {
		u.Object["spec"] = wanted
		u.SetAnnotations(annotations)
		err = h.client.Create(ctx, u, client.FieldOwner("aep-change"))
	} else {
		patch, _ := json.Marshal([]map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": string(u.GetUID())},
			{"op": "test", "path": "/metadata/resourceVersion", "value": u.GetResourceVersion()},
			{"op": "add", "path": "/metadata/annotations", "value": annotations},
			{"op": "replace", "path": "/spec", "value": wanted},
		})
		err = h.client.Patch(ctx, u, client.RawPatch(types.JSONPatchType, patch), client.FieldOwner("aep-change"))
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Executed: true, Message: "Guardrail policy persisted for cozyai request-time resolution"}, nil
}
