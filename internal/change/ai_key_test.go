package change

import (
	"context"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func revokeRequest() *api.ChangeRequest {
	s := promoteSpec(api.ModelStandard, "")
	s.Operation = api.OperationAPIKeyRevoke
	s.Target = api.ChangeTarget{Kind: "AI", Name: "key", Environment: "prod"}
	s.Desired = rawJSON(`{"uid":"key-uid"}`)
	return &api.ChangeRequest{ObjectMeta: metav1.ObjectMeta{UID: "change-uid"}, Spec: s}
}

func TestAIKeyRevoke(t *testing.T) {
	ctx := context.Background()
	cr := revokeRequest()
	key := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "APIKey", "spec": map[string]any{"allowedModels": []any{"model"}}}}
	key.SetName("key")
	key.SetNamespace("tenant-acme-prod")
	key.SetUID("key-uid")
	key.SetGeneration(1)
	patched := 0
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(key).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
		options := &client.PatchOptions{}
		for _, opt := range opts {
			opt.ApplyToPatch(options)
		}
		if p.Type() != types.ApplyPatchType || options.FieldManager != "aep-change" {
			t.Fatal("wrong field manager")
		}
		u := o.(*unstructured.Unstructured)
		live := key.DeepCopy()
		if err := c.Get(ctx, client.ObjectKeyFromObject(u), live); err != nil {
			return err
		}
		expiry, _, _ := unstructured.NestedString(u.Object, "spec", "expiresAt")
		_ = unstructured.SetNestedField(live.Object, expiry, "spec", "expiresAt")
		live.SetAnnotations(u.GetAnnotations())
		live.SetGeneration(2)
		patched++
		return c.Update(ctx, live)
	}}).Build()
	h := aiKeyRevokeHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending || patched != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending || patched != 1 {
		t.Fatalf("retry: %+v %v", result, err)
	}
	current := key.DeepCopy()
	if err := c.Get(ctx, client.ObjectKeyFromObject(key), current); err != nil {
		t.Fatal(err)
	}
	current.Object["status"] = map[string]any{"phase": "Expired", "observedGeneration": int64(2)}
	if err := c.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Executed || patched != 1 {
		t.Fatalf("completed: %+v %v", result, err)
	}
	models, _, _ := unstructured.NestedStringSlice(current.Object, "spec", "allowedModels")
	if len(models) != 1 {
		t.Fatal("unrelated fields lost")
	}
	cr.Spec.Desired = rawJSON(`{"uid":"replacement"}`)
	if _, err := h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("retargeted UID accepted")
	}
}

func TestAIKeyRevokeValidationAndStandard(t *testing.T) {
	cr := revokeRequest()
	if err := ValidateSpec(cr.Spec, testNow); err != nil {
		t.Fatal(err)
	}
	if ok, _ := StandardEligible(cr.Spec, nil, policy.Default()); !ok {
		t.Fatal("revocation not standard")
	}
	cr.Spec.Target.Environment = "foreign"
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("unknown tier accepted")
	}
	cr.Spec.Target.Environment = "prod"
	cr.Spec.Desired = rawJSON(`{"uid":"x","namespace":"tenant-other-prod"}`)
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("namespace override accepted")
	}
}
