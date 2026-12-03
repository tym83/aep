package change

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"github.com/tym83/aep/internal/policy"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireModelRetire(s api.ChangeRequestSpec, d map[string]any, _ time.Time) error {
	if s.Model != api.ModelNormal || s.Target.Environment != "prod" {
		return fmt.Errorf("model-retire requires normal production approval")
	}
	if len(d) < 2 || len(d) > 3 {
		return fmt.Errorf("model-retire requires uid and migrations")
	}
	for key, value := range d {
		if key == "uid" || key == "migrations" {
			continue
		}
		if key != "modelSpec" {
			return fmt.Errorf("unknown retirement field %s", key)
		}
		if spec, ok := value.(map[string]any); !ok || len(spec) == 0 {
			return fmt.Errorf("modelSpec must be a nonempty object")
		}
	}
	if uid, ok := d["uid"].(string); !ok || uid == "" || len(uid) > 128 {
		return fmt.Errorf("model uid is required")
	}
	migrations, ok := d["migrations"].(map[string]any)
	if !ok || len(migrations) > 128 {
		return fmt.Errorf("migrations must map at most 128 endpoints to prior production revisions")
	}
	for name, value := range migrations {
		migration, ok := value.(map[string]any)
		if !ok || len(migration) != 2 || len(validation.IsDNS1123Label(name)) > 0 {
			return fmt.Errorf("invalid endpoint migration")
		}
		revision, ok := migration["revision"].(string)
		if !ok || revision == "" || len(revision) > 32 || len(validation.IsDNS1123Label(revision)) > 0 {
			return fmt.Errorf("migration revision required")
		}
		digest, ok := migration["digest"].(string)
		if !ok || !aiDigest.MatchString(digest) {
			return fmt.Errorf("migration digest must be sha256")
		}
	}
	return nil
}

type modelRetireHandler struct{ client client.Client }

type retireState struct {
	UID       string                    `json:"uid"`
	Spec      map[string]any            `json:"spec"`
	Endpoints map[string]retireEndpoint `json:"endpoints"`
}
type retireEndpoint struct {
	UID  string         `json:"uid"`
	Spec map[string]any `json:"spec"`
}

func referencesModel(v any, name string) bool {
	switch x := v.(type) {
	case map[string]any:
		if x["name"] == name && x["kind"] == "Model" {
			return true
		}
		for _, key := range []string{"model", "baseModel"} {
			if ref, ok := x[key].(map[string]any); ok && ref["name"] == name && (ref["kind"] == nil || ref["kind"] == "" || ref["kind"] == "Model") {
				return true
			}
		}
		for _, value := range x {
			if referencesModel(value, name) {
				return true
			}
		}
	case []any:
		for _, value := range x {
			if referencesModel(value, name) {
				return true
			}
		}
	}
	return false
}
func (h modelRetireHandler) inventory(ctx context.Context, cr *api.ChangeRequest) (retireState, error) {
	var state retireState
	if h.client == nil {
		return state, fmt.Errorf("AI management client required")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return state, err
	}
	if err := requireModelRetire(cr.Spec, d, time.Now()); err != nil {
		return state, err
	}
	model := aiObject(cr, "Model", cr.Spec.Target.Name)
	err = h.client.Get(ctx, client.ObjectKeyFromObject(model), model)
	if err != nil && !apierrors.IsNotFound(err) {
		return state, err
	}
	if err == nil && string(model.GetUID()) != d["uid"] {
		return state, fmt.Errorf("model UID changed")
	}
	state.UID = string(model.GetUID())
	state.Spec, _, _ = unstructured.NestedMap(model.Object, "spec")
	state.Endpoints = map[string]retireEndpoint{}
	for _, kind := range []string{"Model", "InferenceEndpoint"} {
		list := &unstructured.UnstructuredList{}
		list.SetAPIVersion("ai.aenix.io/v1alpha1")
		list.SetKind(kind + "List")
		if err := h.client.List(ctx, list, client.InNamespace(model.GetNamespace())); err != nil {
			return state, err
		}
		for _, object := range list.Items {
			spec, _, _ := unstructured.NestedMap(object.Object, "spec")
			if !referencesModel(spec, model.GetName()) {
				continue
			}
			if kind == "Model" {
				return state, fmt.Errorf("dependent model %s must be migrated before retirement", object.GetName())
			}
			adapters, _, _ := unstructured.NestedSlice(object.Object, "spec", "loraAdapters")
			if referencesModel(adapters, model.GetName()) {
				return state, fmt.Errorf("endpoint %s adapter must be migrated before retirement", object.GetName())
			}
			state.Endpoints[object.GetName()] = retireEndpoint{UID: string(object.GetUID()), Spec: spec}
		}
	}
	return state, nil
}
func (h modelRetireHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	state, err := h.inventory(ctx, cr)
	if err != nil {
		return nil, err
	}
	if state.UID == "" {
		return nil, fmt.Errorf("model is absent")
	}
	d, _ := DesiredMap(cr.Spec)
	if declared, ok := d["modelSpec"].(map[string]any); ok && policy.Hash(declared) != policy.Hash(state.Spec) {
		return nil, fmt.Errorf("reviewed Model spec differs from the current model")
	}
	migrations := d["migrations"].(map[string]any)
	if len(migrations) != len(state.Endpoints) {
		return nil, fmt.Errorf("migrations must cover exactly the model's endpoint consumers")
	}
	for name := range state.Endpoints {
		if migrations[name] == nil {
			return nil, fmt.Errorf("missing migration for endpoint %s", name)
		}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return []api.BindingSnapshot{{BindingKind: "ModelRetirement", Name: cr.Spec.Target.Name, Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(map[string]any{"state": state}), CapturedAt: metav1.NewTime(now)}}, nil
}
func (modelRetireHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "none", Description: "Retired model objects are not recreated automatically; request a new model and reviewed promotion"}
}

func (h modelRetireHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	if phase, _, _ := EvaluateApprovals(cr.Spec, cr.Status.Approvals); phase != api.PhaseApproved {
		return Result{}, fmt.Errorf("model retirement requires distinct approver and platform approvals")
	}
	if len(cr.Status.Before) != 1 || cr.Status.Before[0].Spec == nil {
		return Result{}, fmt.Errorf("retirement snapshot required")
	}
	var before retireState
	if err := json.Unmarshal(cr.Status.Before[0].Spec.Raw, &before); err != nil {
		return Result{}, err
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return Result{}, err
	}
	if err := requireModelRetire(cr.Spec, d, time.Now()); err != nil {
		return Result{}, err
	}
	if declared, ok := d["modelSpec"].(map[string]any); ok && policy.Hash(declared) != policy.Hash(before.Spec) {
		return Result{}, fmt.Errorf("reviewed Model spec differs from the approved snapshot")
	}
	if before.UID != d["uid"] {
		return Result{}, fmt.Errorf("retirement UID changed")
	}
	state, err := h.inventory(ctx, cr)
	if err != nil {
		return Result{}, err
	}
	if state.UID != "" && policy.Hash(state.Spec) != policy.Hash(before.Spec) {
		return Result{}, fmt.Errorf("model changed after retirement approval")
	}
	for name := range state.Endpoints {
		if _, ok := before.Endpoints[name]; !ok {
			return Result{}, fmt.Errorf("new model consumer %s requires a new approval", name)
		}
	}
	var history api.ChangeRequestList
	if err := h.client.List(ctx, &history, client.InNamespace(cr.Namespace)); err != nil {
		return Result{}, err
	}
	names := make([]string, 0, len(before.Endpoints))
	for name := range before.Endpoints {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		snapshot := before.Endpoints[name]
		endpoint := aiObject(cr, "InferenceEndpoint", name)
		if err := h.client.Get(ctx, client.ObjectKeyFromObject(endpoint), endpoint); err != nil {
			return Result{}, err
		}
		if string(endpoint.GetUID()) != snapshot.UID {
			return Result{}, fmt.Errorf("endpoint %s recreated", name)
		}
		migration, ok := d["migrations"].(map[string]any)[name].(map[string]any)
		if !ok {
			return Result{}, fmt.Errorf("approved endpoint migration missing")
		}
		rollback := cr.Spec
		rollback.Operation = api.OperationModelRollback
		rollback.Model = api.ModelStandard
		rollback.Target.Name = name
		raw, _ := json.Marshal(migration)
		rollback.Desired = &ext.JSON{Raw: raw}
		if ok, _ := StandardEligible(rollback, history.Items, policy.Default()); !ok {
			return Result{}, fmt.Errorf("endpoint %s replacement was never applied in production", name)
		}
		monitorChange := cr.DeepCopy()
		monitorChange.Spec.Operation = api.OperationModelRollback
		monitorChange.Spec.Target.Name = name
		if err := (&Reconciler{Client: h.client}).suspendRollbackSchedule(ctx, monitorChange); err != nil {
			return Result{}, err
		}
		current, _, _ := unstructured.NestedMap(endpoint.Object, "spec")
		expectedEndpoint := endpoint.DeepCopy()
		expectedEndpoint.Object["spec"] = snapshot.Spec
		revisions, err := desiredRevisions(expectedEndpoint, rollback)
		if err != nil {
			return Result{}, err
		}
		kept := []any{}
		for _, v := range revisions {
			if referencesModel(v, cr.Spec.Target.Name) {
				if v.(map[string]any)["name"] == migration["revision"] {
					return Result{}, fmt.Errorf("replacement references retiring model")
				}
				continue
			}
			kept = append(kept, v)
		}
		if len(kept) == 0 {
			return Result{}, fmt.Errorf("replacement still references the retiring model")
		}
		expected := map[string]any{}
		for k, v := range snapshot.Spec {
			expected[k] = v
		}
		expected["revisions"] = kept
		if endpointSpecHash(current) != endpointSpecHash(expected) {
			if endpointSpecHash(current) != endpointSpecHash(snapshot.Spec) {
				return Result{}, fmt.Errorf("endpoint %s changed after approval", name)
			}
			patch := aiObject(cr, "InferenceEndpoint", name)
			patch.SetUID(endpoint.GetUID())
			patch.SetResourceVersion(endpoint.GetResourceVersion())
			patch.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/retirement-change": string(cr.UID)})
			patch.Object["spec"] = map[string]any{"revisions": kept}
			annotations := endpoint.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations["ai.aenix.io/managed-by"] = "gitops"
			annotations["aep.aenix.io/retirement-change"] = string(cr.UID)
			operations := []map[string]any{
				{"op": "test", "path": "/metadata/uid", "value": string(endpoint.GetUID())},
				{"op": "test", "path": "/metadata/resourceVersion", "value": endpoint.GetResourceVersion()},
				{"op": "replace", "path": "/spec/revisions", "value": kept},
				{"op": "add", "path": "/metadata/annotations", "value": annotations},
			}
			raw, _ := json.Marshal(operations)
			if err := h.client.Patch(ctx, patch, client.RawPatch(types.JSONPatchType, raw), client.FieldOwner("aep-change")); err != nil {
				return Result{}, err
			}
			return Result{Pending: true, Message: "Waiting for migrated endpoint readiness"}, nil
		}
		conditionsRaw, _, _ := unstructured.NestedSlice(endpoint.Object, "status", "conditions")
		conditions := []metav1.Condition{}
		raw, _ = json.Marshal(conditionsRaw)
		_ = json.Unmarshal(raw, &conditions)
		observed, _, _ := unstructured.NestedInt64(endpoint.Object, "status", "observedGeneration")
		ready := meta.FindStatusCondition(conditions, "Ready")
		if observed < endpoint.GetGeneration() || ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration < endpoint.GetGeneration() {
			return Result{Pending: true, Message: "Waiting for migrated endpoint readiness"}, nil
		}
	}
	// Re-list after all migrations. Deletion is never based solely on the snapshot.
	latest, err := h.inventory(ctx, cr)
	if err != nil {
		return Result{}, err
	}
	if len(latest.Endpoints) > 0 {
		return Result{Pending: true, Message: "Waiting for model consumers to migrate"}, nil
	}
	model := aiObject(cr, "Model", cr.Spec.Target.Name)
	if err := h.client.Get(ctx, client.ObjectKeyFromObject(model), model); err != nil {
		if apierrors.IsNotFound(err) {
			return Result{Executed: true, Message: "Model retired after consumer migration"}, nil
		}
		return Result{}, err
	}
	if string(model.GetUID()) != before.UID {
		return Result{}, fmt.Errorf("model recreated before retirement")
	}
	finalSpec, _, _ := unstructured.NestedMap(model.Object, "spec")
	if policy.Hash(finalSpec) != policy.Hash(before.Spec) {
		return Result{}, fmt.Errorf("model changed before deletion")
	}
	uid, rv := types.UID(before.UID), model.GetResourceVersion()
	if err := h.client.Delete(ctx, model, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}}); err != nil {
		return Result{}, err
	}
	return Result{Pending: true, Message: "Waiting for model retirement finalizers"}, nil
}

func evaluateRetirementApprovals(s api.ChangeRequestSpec, approvals []api.ChangeApproval) (api.ChangePhase, string, string) {
	approvers, platforms := map[string]bool{}, map[string]bool{}
	for _, a := range approvals {
		if a.User == s.Requester || IsServiceAccount(a.User) || a.Source == "system" || (a.Source == ApprovalSourceVCS && !IsVCSSourced(s)) {
			continue
		}
		p, q := HasGroup(a.Groups, GroupApprover(s.Organization)), HasGroup(a.Groups, GroupPlatformTeam)
		if !p && !q {
			continue
		}
		if a.Decision == DecisionReject {
			return api.PhaseRejected, "Rejected", "model retirement rejected"
		}
		if a.Decision != DecisionApprove {
			continue
		}
		if p {
			approvers[a.User] = true
		}
		if q {
			platforms[a.User] = true
		}
	}
	for a := range approvers {
		for p := range platforms {
			if a != p {
				return api.PhaseApproved, "Approved", "distinct organization approver and platform approved"
			}
		}
	}
	return api.PhasePending, "PendingApproval", "waiting for distinct organization approver and platform approvals"
}
