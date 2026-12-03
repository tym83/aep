package change

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"github.com/tym83/aep/internal/policy"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireContentAccess(s api.ChangeRequestSpec, d map[string]any, now time.Time) error {
	if err := requireAIPolicyApproval(s, d, now); err != nil {
		return err
	}
	if IsServiceAccount(s.Requester) {
		return fmt.Errorf("content access requires a human requester")
	}
	uid, ok := d["systemUID"].(string)
	if (len(d) != 2 && len(d) != 3) || !ok || uid == "" || len(uid) > 128 || d["namespace"] != "tenant-"+s.Organization+"-"+s.Target.Environment {
		return fmt.Errorf("content access requires systemUID and the exact organization tier namespace")
	}
	for key := range d {
		if key != "namespace" && key != "systemUID" && key != "systemSpec" {
			return fmt.Errorf("unknown content access field %s", key)
		}
	}
	if value, exists := d["systemSpec"]; exists {
		if spec, ok := value.(map[string]any); !ok || len(spec) == 0 {
			return fmt.Errorf("systemSpec must be a nonempty object")
		}
	}
	w := s.Window
	if w == nil || !w.Start.Before(&w.End) || w.End.Sub(w.Start.Time) > 24*time.Hour || !w.End.After(now) {
		return fmt.Errorf("content access requires an unexpired window of at most 24 hours")
	}
	return nil
}

type contentAccessHandler struct{ client client.Client }

func (h contentAccessHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI management client required")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	if err = requireContentAccess(cr.Spec, d, now); err != nil {
		return nil, err
	}
	if cr.Namespace != "tenant-"+cr.Spec.Organization {
		return nil, fmt.Errorf("content authorizer requires the tenant organization namespace")
	}
	u := aiObject(cr, "AISystem", cr.Spec.Target.Name)
	if err = h.client.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		return nil, err
	}
	if string(u.GetUID()) != d["systemUID"] || u.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("AI system UID changed or system is deleting")
	}
	spec, _ := u.Object["spec"].(map[string]any)
	if reviewed, ok := d["systemSpec"].(map[string]any); ok && policy.Hash(reviewed) != policy.Hash(spec) {
		return nil, fmt.Errorf("AI system differs from reviewed Git declaration")
	}
	if spec["contentLogging"] != "encrypted-full" {
		return nil, fmt.Errorf("AI system has no encrypted content log")
	}
	state := map[string]any{"uid": string(u.GetUID()), "spec": spec}
	raw, _ := json.Marshal(state)
	return []api.BindingSnapshot{{BindingKind: "AISystem", Name: u.GetNamespace() + "/" + u.GetName(), Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)}}, nil
}
func (contentAccessHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "expire-grant", Description: "Access expires at window.end; deleting the ChangeRequest invalidates the authorization. Content already read cannot be recalled."}
}
func (h contentAccessHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	now := time.Now()
	live, err := h.Before(ctx, nil, cr, now)
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) != 1 || !SnapshotsEqual(cr.Status.Before, live) {
		return Result{}, fmt.Errorf("AI system changed after content-access review")
	}
	phase, _, _ := evaluateAIPolicyApprovals(cr.Spec, cr.Status.Approvals)
	if phase != api.PhaseApproved {
		return Result{}, fmt.Errorf("content access requires distinct auditor and security approvals")
	}
	if now.Before(cr.Spec.Window.Start.Time) {
		return Result{Pending: true, Message: "Waiting for content access window"}, nil
	}
	// The cozyai authorizer consumes this ChangeRequest directly. No duplicate
	// grant object, bearer credential or content material is created by AEP.
	return Result{Executed: true, Message: "Time-bounded content access recorded for the requesting human and AI system UID"}, nil
}
