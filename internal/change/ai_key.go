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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireAIKeyRevoke(s api.ChangeRequestSpec, d map[string]any, _ time.Time) error {
	if s.Target.Environment != "prod" && s.Target.Environment != "nonprod" {
		return fmt.Errorf("AI target environment must be prod or nonprod")
	}
	uid, ok := d["uid"].(string)
	if len(d) != 1 || !ok || uid == "" || len(uid) > 128 {
		return fmt.Errorf("apikey-revoke requires only the target APIKey uid")
	}
	return nil
}

type aiKeyRevokeHandler struct{ client client.Client }

func (h aiKeyRevokeHandler) key(ctx context.Context, cr *api.ChangeRequest) (*unstructured.Unstructured, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI handler requires a management client")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, err
	}
	if err := requireAIKeyRevoke(cr.Spec, d, time.Now()); err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("ai.aenix.io/v1alpha1")
	u.SetKind("APIKey")
	ns := "tenant-" + cr.Spec.Organization + "-" + cr.Spec.Target.Environment
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: ns, Name: cr.Spec.Target.Name}, u); err != nil {
		return nil, err
	}
	if string(u.GetUID()) != d["uid"] {
		return nil, fmt.Errorf("APIKey UID changed; request a new approval")
	}
	return u, nil
}

func (h aiKeyRevokeHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	u, err := h.key(ctx, cr)
	if err != nil {
		return nil, err
	}
	// UID prevents deleting/recreating a key from silently retargeting approval.
	snapshot := map[string]any{"uid": string(u.GetUID()), "spec": u.Object["spec"]}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	return []api.BindingSnapshot{{BindingKind: "APIKey", Name: u.GetNamespace() + "/" + u.GetName(), Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(snapshot), CapturedAt: metav1.NewTime(now)}}, nil
}

func (aiKeyRevokeHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "none", Description: "Revoked credentials are never restored; issue a new APIKey through an approved change"}
}

func (h aiKeyRevokeHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	key, err := h.key(ctx, cr)
	if err != nil {
		return Result{}, err
	}
	const revoked = "aep.aenix.io/revoked"
	const changeRef = "aep.aenix.io/revoked-by-change"
	const expired = "1970-01-01T00:00:00Z"
	expiry, _, _ := unstructured.NestedString(key.Object, "spec", "expiresAt")
	if key.GetAnnotations()[revoked] == "true" && key.GetAnnotations()[changeRef] == string(cr.UID) && expiry == expired {
		phase, _, _ := unstructured.NestedString(key.Object, "status", "phase")
		observed, _, _ := unstructured.NestedInt64(key.Object, "status", "observedGeneration")
		if phase != "Expired" || observed < key.GetGeneration() {
			return Result{Pending: true, Message: "Waiting for cozyai runtime revocation"}, nil
		}
		return Result{Executed: true, Message: "AI key revocation synchronized"}, nil
	}
	live, err := h.Before(ctx, nil, cr, time.Now())
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) == 0 || !SnapshotsEqual(cr.Status.Before, live) {
		return Result{}, fmt.Errorf("APIKey changed after approval; request a new change")
	}
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "APIKey", "spec": map[string]any{"expiresAt": expired}}}
	u.SetNamespace(key.GetNamespace())
	u.SetName(key.GetName())
	u.SetUID(key.GetUID())
	u.SetResourceVersion(key.GetResourceVersion())
	u.SetAnnotations(map[string]string{revoked: "true", changeRef: string(cr.UID), "ai.aenix.io/managed-by": "gitops"})
	if err := h.client.Patch(ctx, u, client.Apply, client.FieldOwner("aep-change"), client.ForceOwnership); err != nil {
		return Result{}, err
	}
	return Result{Pending: true, Message: "AI key expired; waiting for cozyai runtime revocation"}, nil
}
