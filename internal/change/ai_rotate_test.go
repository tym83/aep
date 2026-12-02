package change

import (
	"context"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestAIKeyRotation(t *testing.T) {
	ctx := context.Background()
	cr := revokeRequest()
	cr.Spec.Operation = api.OperationCredentialRotate
	key := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "ai.aenix.io/v1alpha1", "kind": "APIKey",
		"spec":   map[string]any{"secretTarget": map[string]any{"cluster": "workload", "namespace": "dp-consumer", "name": "llm-conn", "key": "api_key"}},
		"status": map[string]any{"phase": "Active", "keyID": "old-id", "observedGeneration": int64(1)},
	}}
	key.SetName("key")
	key.SetNamespace("tenant-acme-prod")
	key.SetUID("key-uid")
	key.SetGeneration(1)
	management := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(key).Build()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "llm-conn", Namespace: "dp-consumer", Annotations: map[string]string{"ai.aenix.io/apikey-uid": "key-uid"}}, Data: map[string][]byte{"api_key": []byte("sensitive-old"), "model": []byte("model"), "base_url": []byte("https://ai.example")}}
	patches := 0
	remote := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if _, ok := o.(*metav1.PartialObjectMetadata); !ok {
				t.Fatal("rotation requested secret material")
			}
			return c.Get(ctx, k, o, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
			if _, ok := o.(*metav1.PartialObjectMetadata); !ok {
				t.Fatal("patch response can expose material")
			}
			options := &client.PatchOptions{}
			for _, opt := range opts {
				opt.ApplyToPatch(options)
			}
			if options.FieldManager != "aep-change" || p.Type() != types.JSONPatchType {
				t.Fatal("unsafe patch")
			}
			data, err := p.Data(o)
			if err != nil {
				return err
			}
			if strings.Contains(string(data), "sensitive") {
				t.Fatal("material in patch")
			}
			// The fake metadata patch cannot modify data fields; apply the same patch
			// to the stored Secret to model the API server's full-object mutation.
			live := &corev1.Secret{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(o), live); err != nil {
				return err
			}
			patches++
			return c.Patch(ctx, live, p, opts...)
		},
	}).Build()
	h := aiKeyRotateHandler{management, func(_ context.Context, ns string) (client.Client, error) {
		if ns != "tenant-acme-prod" {
			t.Fatal(ns)
		}
		return remote, nil
	}}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cr.Status.Before[0].Spec.Raw), "sensitive") {
		t.Fatal("material in snapshot")
	}
	result, err := h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending || patches != 1 {
		t.Fatalf("first: %+v %v patches=%d", result, err, patches)
	}
	// Simulate replacement material written before the controller status update.
	live := &corev1.Secret{}
	// Use the underlying fake to avoid the metadata-only assertion on test reads.
	inspect := remote.(interface{ Unwrap() client.WithWatch }).Unwrap()
	if err := inspect.Get(ctx, client.ObjectKeyFromObject(secret), live); err != nil {
		t.Fatal(err)
	}
	if len(live.Data["api_key"]) != 0 || string(live.Data["model"]) != "model" || string(live.Data["base_url"]) != "https://ai.example" {
		t.Fatalf("unexpected mutation: %v", live.Data)
	}
	live.Data["api_key"] = []byte("sensitive-new")
	if err := inspect.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending || patches != 1 {
		t.Fatalf("retry: %+v %v", result, err)
	}
	current := key.DeepCopy()
	_ = management.Get(ctx, client.ObjectKeyFromObject(key), current)
	_ = unstructured.SetNestedField(current.Object, "new-id", "status", "keyID")
	if err := management.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Executed || patches != 1 {
		t.Fatalf("completed: %+v %v", result, err)
	}
	current.SetUID("recreated")
	if err := management.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("recreated key accepted")
	}
}

func TestAIRotationTargetConfinement(t *testing.T) {
	for _, target := range []map[string]any{
		{"cluster": "management", "namespace": "dp-consumer", "name": "key"},
		{"cluster": "workload", "namespace": "tenant-other-prod", "name": "key"},
		{"cluster": "workload", "namespace": "dp-consumer", "name": "../key"},
		{"cluster": "workload", "namespace": "dp-consumer", "name": "key", "key": "../token"},
	} {
		key := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"secretTarget": target}}}
		if _, _, _, err := rotationTarget(key); err == nil {
			t.Fatalf("unsafe target accepted: %v", target)
		}
	}
	cr := revokeRequest()
	cr.Spec.Operation = api.OperationCredentialRotate
	if err := ValidateSpec(cr.Spec, testNow); err != nil {
		t.Fatal(err)
	}
	cr.Spec.Desired = rawJSON(`{"uid":"key-uid","namespace":"dp-other"}`)
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("namespace override accepted")
	}
	cr.Spec.Target.Kind = "Resource"
	if _, err := (aiKeyRotateHandler{}).Apply(context.Background(), nil, cr); err != ErrNotImplemented {
		t.Fatal(err)
	}
}
