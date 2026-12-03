package bridge

import (
	"context"
	"fmt"
	"net/url"
	"reflect"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var AIKeys = schema.GroupVersionResource{Group: "ai.aenix.io", Version: "v1alpha1", Resource: "apikeys"}

func (r *Reconciler) llmSecret(c *api.ServiceClaim, uid, model string) *corev1.Secret {
	m := outputMeta(c, c.Name+"-conn")
	// Retention starts at creation: GC must never erase retained key material
	// and cause cozyai to regenerate it after a production claim disappears.
	if policy.Retain(r.Tier, r.TierDeletionPolicy, c.Spec.DeletionPolicy) {
		m.OwnerReferences = nil
	}
	m.Annotations["ai.aenix.io/apikey-uid"] = uid
	return &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: m, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"base_url": []byte(r.Policy.AI.GatewayURL), "model": []byte(model)}}
}

func (r *Reconciler) reconcileLLM(ctx context.Context, c *api.ServiceClaim, desired map[string]any) (ctrl.Result, error) {
	name := policy.Name(r.ClusterID, c.Namespace, c.Name, c.Spec.Resource.Name)
	keys := r.Dynamic.Resource(AIKeys).Namespace(r.TenantNamespace)
	key, err := keys.Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return r.reportError(ctx, c, "ManagementUnavailable", err)
	}
	exists := err == nil
	if exists && key.GetAnnotations()[Domain+"claim-uid"] != string(c.UID) {
		return r.report(ctx, c, "NameConflict", "APIKey belongs to another claim")
	}
	if exists && (key.GetAnnotations()[Domain+"paused"] == "true" || key.GetAnnotations()[Domain+"revoked"] == "true") {
		return r.report(ctx, c, "Paused", "APIKey lifecycle is controlled by an approved change")
	}
	if !controllerutil.ContainsFinalizer(c, Finalizer) {
		base := c.DeepCopy()
		controllerutil.AddFinalizer(c, Finalizer)
		if err := r.App.Patch(ctx, c, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, err
		}
	}
	model := desired["model"].(string)
	spec := map[string]any{
		"owner":   map[string]any{"kind": "service", "name": c.Spec.Resource.Name},
		"project": c.Spec.Resource.Project, "component": c.Spec.Resource.Name,
		"allowedModels": []any{model},
		"budget":        map[string]any{"amount": desired["budgetMonthly"], "period": "month"},
		"secretTarget":  map[string]any{"cluster": "workload", "namespace": c.Namespace, "name": c.Name + "-conn", "key": "api_key"},
	}
	if system, ok := desired["aisystem"]; ok {
		spec["aisystem"] = system
	}
	hash := policy.Hash(spec)
	if exists {
		// Never undo changes made by the production lifecycle handler. Mutable
		// claims cannot silently change the identity or permissions of a key.
		oldHash := key.GetAnnotations()[Domain+"claim-spec-hash"]
		oldSpec, _, _ := unstructured.NestedMap(key.Object, "spec")
		if oldHash != hash {
			return r.report(ctx, c, "ParameterNotAllowed", "LLM key parameters are immutable; use an approved key lifecycle change")
		}
		if !reflect.DeepEqual(oldSpec, spec) {
			return r.report(ctx, c, "Paused", "APIKey specification differs from its bridge binding")
		}
	} else {
		if _, err := r.applyOutputs(ctx, c, r.llmSecret(c, "pending", model)); err != nil {
			return r.reportError(ctx, c, "ConnectionUnavailable", err)
		}
		key = &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "APIKey", "spec": spec}}
		key.SetName(name)
		key.SetNamespace(r.TenantNamespace)
		key.SetAnnotations(map[string]string{Domain + "claim-uid": string(c.UID), Domain + "claim-ref": c.Namespace + "/" + c.Name, Domain + "claim-spec-hash": hash, "ai.aenix.io/managed-by": "gitops"})
		key.SetLabels(map[string]string{Domain + "organization": r.Organization, Domain + "tier": r.Tier, Domain + "managed-by": "bridge", Domain + "project": c.Spec.Resource.Project})
		key, err = keys.Create(ctx, key, metav1.CreateOptions{FieldManager: Manager})
		if err != nil {
			return r.reportError(ctx, c, "ApplyFailed", err)
		}
	}
	if key.GetUID() == "" {
		return r.report(ctx, c, "Pending", "Waiting for APIKey identity")
	}
	if _, err := r.applyOutputs(ctx, c, r.llmSecret(c, string(key.GetUID()), model)); err != nil {
		return r.reportError(ctx, c, "ConnectionUnavailable", err)
	}
	c.Status.Application = &api.ApplicationReference{Kind: policy.LLMKind, Name: name, Namespace: r.TenantNamespace, UID: string(key.GetUID())}
	c.Status.AppliedSpecHash = hash
	gateway, _ := url.Parse(r.Policy.AI.GatewayURL)
	c.Status.Connection = &api.Connection{Host: gateway.Hostname(), Port: 443, Database: model, SecretName: c.Name + "-conn"}
	observed, _, _ := unstructured.NestedInt64(key.Object, "status", "observedGeneration")
	phase, _, _ := unstructured.NestedString(key.Object, "status", "phase")
	if phase != "Active" || observed < key.GetGeneration() {
		return r.report(ctx, c, "Pending", "Waiting for cozyai to activate the key and write its Secret")
	}
	r.set(c, "Ready", metav1.ConditionTrue, "Healthy", "AI key is active")
	return r.save(ctx, c)
}

func (r *Reconciler) finalizeLLM(ctx context.Context, c *api.ServiceClaim) (ctrl.Result, error) {
	name := policy.Name(r.ClusterID, c.Namespace, c.Name, c.Spec.Resource.Name)
	if ref := c.Status.Application; ref != nil {
		if ref.Kind != policy.LLMKind || ref.Namespace != r.TenantNamespace || ref.Name != name {
			return r.report(ctx, c, "NameConflict", "APIKey binding points outside the claim")
		}
	}
	keys := r.Dynamic.Resource(AIKeys).Namespace(r.TenantNamespace)
	key, err := keys.Get(ctx, name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	if err == nil {
		if key.GetAnnotations()[Domain+"claim-uid"] != string(c.UID) {
			return r.report(ctx, c, "NameConflict", "Refusing to finalize another claim's APIKey")
		}
		if policy.Retain(r.Tier, r.TierDeletionPolicy, c.Spec.DeletionPolicy) {
			annotations := key.GetAnnotations()
			annotations[Domain+"orphaned"] = "true"
			key.SetAnnotations(annotations)
			if _, err = keys.Update(ctx, key, metav1.UpdateOptions{FieldManager: Manager}); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			uid, rv := key.GetUID(), key.GetResourceVersion()
			if err = keys.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}}); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("delete AI key: %w", err)
			}
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}
	base := c.DeepCopy()
	controllerutil.RemoveFinalizer(c, Finalizer)
	return ctrl.Result{}, r.App.Patch(ctx, c, client.MergeFrom(base))
}
