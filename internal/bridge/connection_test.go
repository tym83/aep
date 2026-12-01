package bridge

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Connection Secrets are written without any read, so the bridge needs no
// Secret read access in the application cluster; an admission denial of a
// foreign or other-claim Secret surfaces as a refusal to adopt.
func TestSecretOutputsAreNotRead(t *testing.T) {
	ctx := context.Background()
	c := testClaim()
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = discoveryv1.AddToScheme(s)
	applied, deny := 0, false
	a := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				t.Fatal("bridge read a Secret in the application cluster")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			options := &client.PatchOptions{}
			for _, o := range opts {
				o.ApplyToPatch(options)
			}
			if p.Type() != types.ApplyPatchType || options.FieldManager != Manager || options.Force == nil || !*options.Force {
				t.Fatal("Secret must be server-side applied by the bridge field manager")
			}
			if deny {
				return errors.NewInvalid(schema.GroupKind{Kind: "Secret"}, obj.GetName(), nil)
			}
			applied++
			return cl.Create(ctx, obj)
		},
	}).Build()
	r := &Reconciler{App: a}
	secret := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: outputMeta(c, c.Name+"-conn"), Data: map[string][]byte{"password": []byte("p")}}
	if _, e := r.applyOutputs(ctx, c, secret); e != nil || applied != 1 {
		t.Fatal(e, applied)
	}
	// The admission policy keys ownership on these two fields.
	if secret.Labels[Domain+"managed-by"] != "bridge" || secret.Annotations[Domain+"claim-uid"] != string(c.UID) {
		t.Fatal("Secret lacks the ownership metadata admission checks", secret.ObjectMeta)
	}
	deny = true
	other := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: outputMeta(c, "foreign")}
	if _, e := r.applyOutputs(ctx, c, other); e == nil || !errors.IsInvalid(e) || !strings.Contains(e.Error(), "refusing to adopt") {
		t.Fatal(e)
	}
}
