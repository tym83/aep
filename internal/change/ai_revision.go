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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireModelRevision(s api.ChangeRequestSpec, d map[string]any, _ time.Time) error {
	if s.Target.Environment != "prod" {
		return fmt.Errorf("model revision changes target prod")
	}
	if s.Operation == api.OperationModelPromote && s.Model != api.ModelNormal {
		return fmt.Errorf("model-promote requires normal approval")
	}
	allowed := []string{"revision", "digest", "namespace", "endpoint", "evaluation", "baselineEvaluation", "endpointSpec"}
	required := []string{"revision", "digest"}
	if s.Operation == api.OperationModelPromote {
		allowed = append(allowed, "model", "safetyEvaluation", "weight", "initial")
		required = append(required, "model", "evaluation", "safetyEvaluation")
		if d["initial"] != true {
			required = append(required, "baselineEvaluation")
		}
	}
	for k, v := range d {
		if k == "initial" {
			if s.Operation != api.OperationModelPromote || v != true {
				return fmt.Errorf("initial is only supported as true for model-promote")
			}
			continue
		}
		if !slices.Contains(allowed, k) {
			return fmt.Errorf("unknown model revision field %s", k)
		}
		if k == "endpointSpec" {
			if spec, ok := v.(map[string]any); !ok || len(spec) == 0 {
				return fmt.Errorf("endpointSpec must be a nonempty object")
			}
			continue
		}
		if k == "weight" {
			n, ok := v.(float64)
			if !ok || n < 1 || n > 100 || n != float64(int64(n)) {
				return fmt.Errorf("weight must be an integer from 1 to 100")
			}
			continue
		}
		str, ok := v.(string)
		if !ok || str == "" {
			return fmt.Errorf("desired.%s must be a nonempty string", k)
		}
		if k != "digest" && len(validation.IsDNS1123Label(str)) != 0 {
			return fmt.Errorf("desired.%s must be a DNS label", k)
		}
	}
	for _, k := range required {
		if d[k] == nil || d[k] == "" {
			return fmt.Errorf("desired.%s is required", k)
		}
	}
	if revision, _ := d["revision"].(string); len(revision) > 32 {
		return fmt.Errorf("revision name must be at most 32 characters")
	}
	digest, _ := d["digest"].(string)
	if !aiDigest.MatchString(digest) {
		return fmt.Errorf("desired.digest must be sha256")
	}
	if ns, ok := d["namespace"]; ok && ns != "tenant-"+s.Organization+"-prod" {
		return fmt.Errorf("namespace must match the organization production tier")
	}
	if endpoint, ok := d["endpoint"]; ok && endpoint != s.Target.Name {
		return fmt.Errorf("endpoint must match target.name")
	}
	if _, exists := d["initial"]; exists {
		return requireInitialEndpoint(d)
	}
	return nil
}

type modelRevisionHandler struct{ client client.Client }

func (h modelRevisionHandler) endpoint(ctx context.Context, cr *api.ChangeRequest) (*unstructured.Unstructured, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI handler requires a management client")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	if err := requireModelRevision(cr.Spec, d, time.Now()); err != nil {
		return nil, err
	}
	u := aiObject(cr, "InferenceEndpoint", cr.Spec.Target.Name)
	if err := h.client.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		return nil, err
	}
	return u, nil
}
func (h modelRevisionHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	if initialEndpoint(cr.Spec) {
		return h.initialBefore(ctx, cr, now)
	}
	u, err := h.endpoint(ctx, cr)
	if err != nil {
		return nil, err
	}
	state := map[string]any{"uid": string(u.GetUID()), "spec": u.Object["spec"]}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return []api.BindingSnapshot{{BindingKind: "InferenceEndpoint", Name: u.GetNamespace() + "/" + u.GetName(), Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)}}, nil
}
func (modelRevisionHandler) RollbackPlan(cr *api.ChangeRequest, _ []api.BindingSnapshot) *api.RollbackPlan {
	if initialEndpoint(cr.Spec) {
		return &api.RollbackPlan{Action: "none", Description: "No prior production revision exists; retire through a reviewed change if the initial endpoint must be withdrawn"}
	}
	return &api.RollbackPlan{Action: "restore-spec", Description: "Request model-rollback to a previously applied revision and digest; the before snapshot records original traffic weights"}
}

func desiredRevisions(endpoint *unstructured.Unstructured, s api.ChangeRequestSpec) ([]any, error) {
	d, err := DesiredMap(s)
	if err != nil {
		return nil, err
	}
	revisions, _, err := unstructured.NestedSlice(endpoint.Object, "spec", "revisions")
	if err != nil {
		return nil, err
	}
	target := -1
	for i, value := range revisions {
		rev, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid endpoint revision")
		}
		if rev["name"] == d["revision"] {
			target = i
			if s.Operation == api.OperationModelPromote {
				ref, _ := rev["model"].(map[string]any)
				if ref["name"] != d["model"] || (ref["kind"] != "Model" && ref["kind"] != "" && ref["kind"] != nil) {
					return nil, fmt.Errorf("revision model differs from evaluated model")
				}
			}
			if rev["digest"] != d["digest"] {
				return nil, fmt.Errorf("revision digest differs; revisions cannot be retargeted")
			}
		}
	}
	if target < 0 {
		if s.Operation == api.OperationModelRollback {
			return nil, fmt.Errorf("rollback revision is no longer in the endpoint")
		}
		revisions = append(revisions, map[string]any{"name": d["revision"], "digest": d["digest"], "model": map[string]any{"kind": "Model", "name": d["model"]}, "weight": int64(0)})
		target = len(revisions) - 1
	}
	weight := int64(100)
	if s.Operation == api.OperationModelPromote {
		weight = 10
		if v, ok := d["weight"].(float64); ok {
			weight = int64(v)
		}
	}
	total := int64(0)
	first := -1
	for i, v := range revisions {
		if i != target {
			rev := v.(map[string]any)
			w, _ := rev["weight"].(int64)
			if w > 0 && rev["mirror"] != true {
				total += w
				if first < 0 {
					first = i
				}
			}
		}
	}
	if weight < 100 && total == 0 {
		return nil, fmt.Errorf("canary requires an existing serving revision")
	}
	assigned := int64(0)
	for i, v := range revisions {
		rev := v.(map[string]any)
		if i == target {
			rev["weight"] = weight
			rev["mirror"] = false
			continue
		}
		w, _ := rev["weight"].(int64)
		next := int64(0)
		if total > 0 && rev["mirror"] != true {
			next = w * (100 - weight) / total
		}
		rev["weight"] = next
		assigned += next
	}
	if first >= 0 {
		rev := revisions[first].(map[string]any)
		rev["weight"] = rev["weight"].(int64) + 100 - weight - assigned
	}
	return revisions, nil
}

func (h modelRevisionHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	if initialEndpoint(cr.Spec) {
		return h.applyInitial(ctx, cr)
	}
	u, err := h.endpoint(ctx, cr)
	if err != nil {
		return Result{}, err
	}
	if u.GetAnnotations()["aep.aenix.io/applied-change"] == string(cr.UID) {
		spec, _, _ := unstructured.NestedMap(u.Object, "spec")
		if policy.Hash(spec) != u.GetAnnotations()["aep.aenix.io/applied-spec-hash"] {
			return Result{}, fmt.Errorf("endpoint drifted after applying the change")
		}
		return Result{Executed: true, Message: "Endpoint revision weights applied"}, nil
	}
	live, err := h.Before(ctx, nil, cr, time.Now())
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) == 0 || !SnapshotsEqual(cr.Status.Before, live) {
		return Result{}, fmt.Errorf("endpoint changed after approval; request a new change")
	}
	revisions, err := desiredRevisions(u, cr.Spec)
	if err != nil {
		return Result{}, err
	}
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	spec["revisions"] = revisions
	d, _ := DesiredMap(cr.Spec)
	if expected, ok := d["endpointSpec"].(map[string]any); ok && endpointSpecHash(expected) != endpointSpecHash(spec) {
		return Result{}, fmt.Errorf("declared endpoint spec differs from the supported revision change; unrelated fields cannot be changed through model promotion")
	}
	patch := aiObject(cr, "InferenceEndpoint", u.GetName())
	patch.SetUID(u.GetUID())
	patch.SetResourceVersion(u.GetResourceVersion())
	patch.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/applied-change": string(cr.UID), "aep.aenix.io/applied-spec-hash": policy.Hash(spec)})
	patch.Object["spec"] = map[string]any{"revisions": revisions}
	if err := h.client.Patch(ctx, patch, client.Apply, client.FieldOwner("aep-change"), client.ForceOwnership); err != nil {
		return Result{}, err
	}
	return Result{Executed: true, Message: "Endpoint revision weights applied"}, nil
}

// mirror=false is omitted by cozyai's typed exporter but explicit on promoted
// revisions. Normalize this API default before checking the reviewed document.
func endpointSpecHash(spec map[string]any) string {
	raw, _ := json.Marshal(spec)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	revisions, _ := normalized["revisions"].([]any)
	for _, item := range revisions {
		if rev, ok := item.(map[string]any); ok {
			if _, exists := rev["mirror"]; !exists {
				rev["mirror"] = false
			}
		}
	}
	return policy.Hash(normalized)
}
