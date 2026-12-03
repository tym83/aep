package change

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"github.com/tym83/aep/internal/policy"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireCredentialRotate(s api.ChangeRequestSpec, d map[string]any, now time.Time) error {
	if s.Target.Kind == "AI" {
		return requireAIKeyRevoke(s, d, now)
	}
	if s.Target.Project == "" {
		return fmt.Errorf("target.project is required for Resource targets")
	}
	return nil
}

func (r *Reconciler) aiWorkload(ctx context.Context, namespace string) (client.Client, error) {
	if r.AIWorkload != nil {
		return r.AIWorkload(ctx, namespace)
	}
	secret := &corev1.Secret{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "kubernetes-apps-admin-kubeconfig"}, secret); err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(secret.Data["super-admin.svc"])
	if err != nil {
		return nil, fmt.Errorf("invalid tier workload kubeconfig")
	}
	if cfg.ExecProvider != nil || cfg.AuthProvider != nil {
		return nil, fmt.Errorf("workload credential must not execute an external authentication plugin")
	}
	cfg.Timeout = 30 * time.Second
	cfg.QPS = 5
	cfg.Burst = 10
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

type aiKeyRotateHandler struct {
	client   client.Client
	workload func(context.Context, string) (client.Client, error)
}

func rotationTarget(key *unstructured.Unstructured) (namespace, name, field string, err error) {
	cluster, _, _ := unstructured.NestedString(key.Object, "spec", "secretTarget", "cluster")
	namespace, _, _ = unstructured.NestedString(key.Object, "spec", "secretTarget", "namespace")
	name, _, _ = unstructured.NestedString(key.Object, "spec", "secretTarget", "name")
	field, _, _ = unstructured.NestedString(key.Object, "spec", "secretTarget", "key")
	if field == "" {
		field = "OPENAI_API_KEY"
	}
	if cluster != "workload" || !strings.HasPrefix(namespace, "dp-") || len(validation.IsDNS1123Label(namespace)) > 0 || name == "" || len(validation.IsDNS1123Subdomain(name)) > 0 || len(validation.IsConfigMapKey(field)) > 0 {
		err = fmt.Errorf("AI rotation requires a generated workload Secret in a dp-* namespace")
	}
	return
}

func (h aiKeyRotateHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	if cr.Spec.Target.Kind != "AI" {
		return nil, nil
	}
	key, err := (aiKeyRevokeHandler{h.client}).key(ctx, cr)
	if err != nil {
		return nil, err
	}
	if _, _, _, err := rotationTarget(key); err != nil {
		return nil, err
	}
	keyID, _, _ := unstructured.NestedString(key.Object, "status", "keyID")
	phase, _, _ := unstructured.NestedString(key.Object, "status", "phase")
	observed, _, _ := unstructured.NestedInt64(key.Object, "status", "observedGeneration")
	if observed < key.GetGeneration() || keyID == "" || phase != "Active" || key.GetAnnotations()["aep.aenix.io/revoked"] == "true" {
		return nil, fmt.Errorf("only active, synchronized AI keys can rotate")
	}
	state := map[string]any{"uid": string(key.GetUID()), "spec": key.Object["spec"], "keyID": keyID}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return []api.BindingSnapshot{{BindingKind: "APIKey", Name: key.GetNamespace() + "/" + key.GetName(), Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)}}, nil
}
func (aiKeyRotateHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "none", Description: "Old key material is never restored; rotate again or revoke the key"}
}

func (h aiKeyRotateHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	if cr.Spec.Target.Kind != "AI" {
		return Result{}, ErrNotImplemented
	}
	key, err := (aiKeyRevokeHandler{h.client}).key(ctx, cr)
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) != 1 || cr.Status.Before[0].Spec == nil {
		return Result{}, fmt.Errorf("AI rotation requires a before snapshot")
	}
	var before struct {
		UID   string         `json:"uid"`
		Spec  map[string]any `json:"spec"`
		KeyID string         `json:"keyID"`
	}
	if err := json.Unmarshal(cr.Status.Before[0].Spec.Raw, &before); err != nil {
		return Result{}, err
	}
	spec, _, _ := unstructured.NestedMap(key.Object, "spec")
	if before.UID != string(key.GetUID()) || before.KeyID == "" || policy.Hash(spec) != policy.Hash(before.Spec) || key.GetAnnotations()["aep.aenix.io/revoked"] == "true" {
		return Result{}, fmt.Errorf("APIKey changed after rotation approval")
	}
	phase, _, _ := unstructured.NestedString(key.Object, "status", "phase")
	observed, _, _ := unstructured.NestedInt64(key.Object, "status", "observedGeneration")
	keyID, _, _ := unstructured.NestedString(key.Object, "status", "keyID")
	if phase == "Expired" {
		return Result{}, fmt.Errorf("expired AI keys cannot rotate")
	}
	if keyID != "" && keyID != before.KeyID && phase == "Active" && observed >= key.GetGeneration() {
		return Result{Executed: true, Message: "AI key rotated and synchronized; previous key revoked by cozyai"}, nil
	}
	ns, name, field, err := rotationTarget(key)
	if err != nil {
		return Result{}, err
	}
	if h.workload == nil {
		return Result{}, fmt.Errorf("workload resolver unavailable")
	}
	remote, err := h.workload(ctx, key.GetNamespace())
	if err != nil {
		return Result{}, err
	}
	// Request metadata only. Key material must never be included in snapshots,
	// controller logs or a response to the change requester.
	metadata := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}}
	if err := remote.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, metadata); err != nil {
		if apierrors.IsNotFound(err) {
			return Result{Pending: true, Message: "Waiting for cozyai to replace missing key Secret"}, nil
		}
		return Result{}, err
	}
	if metadata.Annotations["ai.aenix.io/apikey-uid"] != string(key.GetUID()) {
		return Result{}, fmt.Errorf("refusing to rotate a Secret owned by another APIKey")
	}
	const marker = "aep.aenix.io/rotation-change"
	if metadata.Annotations[marker] == string(cr.UID) {
		return Result{Pending: true, Message: "Waiting for cozyai to synchronize the replacement key"}, nil
	}
	pointer := strings.ReplaceAll(strings.ReplaceAll(field, "~", "~0"), "/", "~1")
	ops := []map[string]any{
		{"op": "test", "path": "/metadata/resourceVersion", "value": metadata.ResourceVersion},
		{"op": "test", "path": "/metadata/annotations/ai.aenix.io~1apikey-uid", "value": string(key.GetUID())},
		{"op": "add", "path": "/metadata/annotations/aep.aenix.io~1rotation-change", "value": string(cr.UID)},
		{"op": "add", "path": "/data/" + pointer, "value": ""},
	}
	raw, err := json.Marshal(ops)
	if err != nil {
		return Result{}, err
	}
	metadata.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	if err := remote.Patch(ctx, metadata, client.RawPatch(types.JSONPatchType, raw), client.FieldOwner("aep-change")); err != nil {
		return Result{}, err
	}
	return Result{Pending: true, Message: "Replacement requested; cozyai revokes the old key before generating new material"}, nil
}
