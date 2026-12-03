package change

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"github.com/tym83/aep/internal/policy"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var aiDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func requireModelApprove(s api.ChangeRequestSpec, d map[string]any, now time.Time) error {
	if s.Model != api.ModelNormal {
		return fmt.Errorf("model-approve requires normal human approval")
	}
	if s.Target.Environment != "prod" && s.Target.Environment != "nonprod" {
		return fmt.Errorf("AI target environment must be prod or nonprod")
	}
	digest, ok := d["digest"].(string)
	if !ok || !aiDigest.MatchString(digest) {
		return fmt.Errorf("desired.digest must be a sha256 digest")
	}
	for k, v := range d {
		switch k {
		case "digest", "modelSpec", "sourceModel":
		case "expiresAt":
			value, ok := v.(string)
			expiry, err := time.Parse(time.RFC3339, value)
			if !ok || err != nil || !expiry.After(now) {
				return fmt.Errorf("expiresAt must be a future RFC3339 timestamp")
			}
		case "trustRemoteCode":
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("trustRemoteCode must be boolean")
			}
		default:
			return fmt.Errorf("unknown model-approve field %s", k)
		}
	}
	return validateModelCreation(s, d)
}

func aiObject(cr *api.ChangeRequest, kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("ai.aenix.io/v1alpha1")
	u.SetKind(kind)
	u.SetNamespace("tenant-" + cr.Spec.Organization + "-" + cr.Spec.Target.Environment)
	u.SetName(name)
	return u
}

type modelApproveHandler struct{ client client.Client }

func (h modelApproveHandler) model(ctx context.Context, cr *api.ChangeRequest) (*unstructured.Unstructured, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI handler requires a management client")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	if err := requireModelApprove(cr.Spec, d, time.Now()); err != nil {
		return nil, err
	}
	u := aiObject(cr, "Model", cr.Spec.Target.Name)
	if err := h.client.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		return nil, err
	}
	digest, _, _ := unstructured.NestedString(u.Object, "status", "digest")
	observed, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	if digest != d["digest"] || observed < u.GetGeneration() {
		return nil, fmt.Errorf("model digest or observed generation does not match the requested approval")
	}
	return u, nil
}

func (h modelApproveHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	if d, err := DesiredMap(cr.Spec); err == nil && d["modelSpec"] != nil {
		return h.creationBefore(ctx, cr, now)
	}
	u, err := h.model(ctx, cr)
	if err != nil {
		return nil, err
	}
	d, _ := DesiredMap(cr.Spec)
	state := map[string]any{"uid": string(u.GetUID()), "spec": u.Object["spec"], "digest": d["digest"]}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return []api.BindingSnapshot{{BindingKind: "Model", Name: u.GetNamespace() + "/" + u.GetName(), Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)}}, nil
}

func (modelApproveHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "none", Description: "Revoke the ModelApproval through a reviewed policy change; existing consumers require migration before retirement"}
}

func (h modelApproveHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	live, err := h.Before(ctx, nil, cr, time.Now())
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) == 0 || !SnapshotsEqual(cr.Status.Before, live) {
		return Result{}, fmt.Errorf("model changed after approval; request a new change")
	}
	phase, _, _ := EvaluateApprovals(cr.Spec, cr.Status.Approvals)
	if phase != api.PhaseApproved {
		return Result{}, fmt.Errorf("model approval requires an eligible human decision")
	}
	var approver string
	for _, a := range cr.Status.Approvals {
		role, ok := EligibleRole(cr.Spec, a.Groups)
		if ok && role == RoleApprover && a.User != cr.Spec.Requester && !IsServiceAccount(a.User) && a.Source != "system" && (a.Source != ApprovalSourceVCS || IsVCSSourced(cr.Spec)) && a.Decision == DecisionApprove {
			approver = a.User
			break
		}
	}
	if approver == "" {
		return Result{}, fmt.Errorf("model approval requires an organization approver")
	}
	d, _ := DesiredMap(cr.Spec)
	if d["modelSpec"] != nil {
		ready, err := h.ensureCreatedModel(ctx, cr)
		if err != nil {
			return Result{}, err
		}
		if !ready {
			return Result{Pending: true, Message: "Waiting for production Model acquisition and digest verification"}, nil
		}
	}
	trust, _ := d["trustRemoteCode"].(bool)
	u := aiObject(cr, "ModelApproval", "aep-"+string(cr.UID))
	u.Object["spec"] = map[string]any{"model": map[string]any{"kind": "Model", "name": cr.Spec.Target.Name}, "digest": d["digest"], "trustRemoteCode": trust, "approvedBy": approver, "changeRequest": cr.Namespace + "/" + cr.Name, "reason": cr.Spec.Justification}
	if expiry, ok := d["expiresAt"]; ok {
		u.Object["spec"].(map[string]any)["expiresAt"] = expiry
	}
	u.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/change-uid": string(cr.UID)})
	old := u.DeepCopy()
	err = h.client.Get(ctx, client.ObjectKeyFromObject(u), old)
	if err == nil {
		if old.GetAnnotations()["aep.aenix.io/change-uid"] != string(cr.UID) || policy.Hash(old.Object["spec"].(map[string]any)) != policy.Hash(u.Object["spec"].(map[string]any)) {
			return Result{}, fmt.Errorf("ModelApproval name belongs to a different change or specification")
		}
		valid, _, _ := unstructured.NestedBool(old.Object, "status", "valid")
		if !valid {
			return Result{Pending: true, Message: "Waiting for cozyai to validate ModelApproval"}, nil
		}
		return Result{Executed: true, Message: "Model digest approved and validated by cozyai"}, nil
	}
	if !apierrors.IsNotFound(err) {
		return Result{}, err
	}
	// A normal create refuses racing adoption; the field manager is shared with
	// subsequent approved AI changes and never with Flux's production writer.
	if err := h.client.Create(ctx, u, client.FieldOwner("aep-change")); err != nil {
		return Result{}, err
	}
	return Result{Pending: true, Message: "ModelApproval created; waiting for cozyai validation"}, nil
}
