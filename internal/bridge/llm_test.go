package bridge

import (
	"context"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func llmClaim() *api.ServiceClaim {
	c := testClaim()
	c.Spec.Kind = policy.LLMKind
	c.Spec.Parameters = map[string]ext.JSON{"model": {Raw: []byte(`"example"`)}}
	c.Spec.EnvironmentParameters = map[string]ext.JSON{"budgetMonthly": {Raw: []byte(`"10"`)}}
	return c
}

func TestLLMKeyDeliveryAndRetention(t *testing.T) {
	for _, tier := range []string{"nonprod", "prod"} {
		t.Run(tier, func(t *testing.T) {
			ctx := context.Background()
			c := llmClaim()
			r, d := harness(t, c)
			r.Tier = tier
			r.AllowedKinds = []string{policy.LLMKind}
			r.Policy.AI = &policy.AIConfig{GatewayURL: "https://ai.example/v1", AllowedModels: []string{"example"}, TokensMonthly: "100"}
			d.PrependReactor("create", "apikeys", func(a ktesting.Action) (bool, runtime.Object, error) {
				u := a.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured)
				u.SetUID("key-uid")
				u.SetGeneration(1)
				return false, nil, nil
			})
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			name := policy.Name(r.ClusterID, c.Namespace, c.Name, c.Spec.Resource.Name)
			key, err := d.Resource(AIKeys).Namespace(r.TenantNamespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ns, _, _ := unstructured.NestedString(key.Object, "spec", "secretTarget", "namespace")
			if ns != c.Namespace || key.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" {
				t.Fatal(key)
			}
			secret := &corev1.Secret{}
			if err := r.App.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Name + "-conn"}, secret); err != nil {
				t.Fatal(err)
			}
			if len(secret.Data) != 2 || string(secret.Data["model"]) != "example" || secret.Annotations["ai.aenix.io/apikey-uid"] != "key-uid" {
				t.Fatal("incorrect secret metadata or bridge wrote key material")
			}
			if (len(secret.OwnerReferences) == 0) != (tier == "prod") {
				t.Fatal("incorrect GC retention")
			}
			key.Object["status"] = map[string]any{"phase": "Active", "observedGeneration": int64(1)}
			if _, err := d.Resource(AIKeys).Namespace(r.TenantNamespace).Update(ctx, key, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			current := &api.ServiceClaim{}
			if err := r.App.Get(ctx, req.NamespacedName, current); err != nil {
				t.Fatal(err)
			}
			if !meta.IsStatusConditionTrue(current.Status.Conditions, "Ready") || current.Status.Connection.Host != "ai.example" || current.Status.Connection.Database != "example" {
				t.Fatal(current.Status)
			}
			if err := r.App.Delete(ctx, current); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			retained, err := d.Resource(AIKeys).Namespace(r.TenantNamespace).Get(ctx, name, metav1.GetOptions{})
			if tier == "prod" {
				if err != nil || retained.GetAnnotations()[Domain+"orphaned"] != "true" {
					t.Fatalf("not retained: %v", err)
				}
			} else if err == nil {
				t.Fatal("nonprod key not deleted")
			}
		})
	}
}

func TestLLMForeignKeyAndRevokedKey(t *testing.T) {
	for _, state := range []string{"foreign", "revoked"} {
		t.Run(state, func(t *testing.T) {
			c := llmClaim()
			r, d := harness(t, c)
			r.AllowedKinds = []string{policy.LLMKind}
			r.Policy.AI = &policy.AIConfig{GatewayURL: "https://ai.example/v1", TokensMonthly: "100"}
			name := policy.Name(r.ClusterID, c.Namespace, c.Name, c.Spec.Resource.Name)
			u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "APIKey"}}
			u.SetName(name)
			u.SetNamespace(r.TenantNamespace)
			annotations := map[string]string{Domain + "claim-uid": "foreign"}
			if state == "revoked" {
				annotations[Domain+"claim-uid"] = string(c.UID)
				annotations[Domain+"revoked"] = "true"
			}
			u.SetAnnotations(annotations)
			if _, err := d.Resource(AIKeys).Namespace(r.TenantNamespace).Create(context.Background(), u, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)}); err != nil {
				t.Fatal(err)
			}
			for _, a := range d.Actions() {
				if strings.Contains(a.GetVerb(), "update") {
					t.Fatal("modified protected APIKey")
				}
			}
			current := &api.ServiceClaim{}
			_ = r.App.Get(context.Background(), client.ObjectKeyFromObject(c), current)
			condition := meta.FindStatusCondition(current.Status.Conditions, "Ready")
			if condition == nil || condition.Status != metav1.ConditionFalse {
				t.Fatal(current.Status)
			}
		})
	}
}
