package bridge

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/tym83/aep/internal/kinds"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDataApplicationConnections(t *testing.T) {
	for _, kind := range []string{"Bucket", "Qdrant"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			c := testClaim()
			c.Spec.Kind = kind
			c.Spec.Parameters = nil
			if kind == "Bucket" {
				c.Spec.EnvironmentParameters = nil
				c.Spec.Parameters = map[string]ext.JSON{"users": {Raw: []byte(`{"app":{}}`)}}
			}
			r, d := harness(t, c)
			r.AllowedKinds = []string{kind}
			c = reconcile(t, r, c)
			app := boundApp(t, r, c)
			m := kinds.Table[kind]
			name := m.Secret(app.GetName())
			fields := map[string]string{"api-key": "test-key"}
			if kind == "Bucket" {
				name = m.Release(app.GetName()) + "-app-credentials"
				fields = map[string]string{"accessKey": "access", "secretKey": "secret", "endpoint": "s3.example", "bucketName": "physical-bucket"}
			} else {
				svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: m.Service(app.GetName()), Namespace: r.TenantNamespace}, Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.1"}}
				if err := r.Management.Create(ctx, svc); err != nil {
					t.Fatal(err)
				}
			}
			data := map[string]any{}
			for k, v := range fields {
				data[k] = base64.StdEncoding.EncodeToString([]byte(v))
			}
			sec := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "core.cozystack.io/v1alpha1", "kind": "TenantSecret", "data": data}}
			sec.SetNamespace(r.TenantNamespace)
			sec.SetName(name)
			// Missing credentials must fail closed. Bucket uses TenantSecret; Qdrant
			// uses only the exact native Secret named by its verified application.
			if _, err := r.connect(ctx, c, m, app.GetName()); err == nil {
				t.Fatal("missing TenantSecret accepted")
			}
			if _, err := d.Resource(TenantSecrets).Namespace(r.TenantNamespace).Create(ctx, sec, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if kind == "Qdrant" {
				if _, err := r.connect(ctx, c, m, app.GetName()); err == nil {
					t.Fatal("Qdrant must not take credentials from a different source")
				}
				source := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: r.TenantNamespace, Name: name}, Data: map[string][]byte{"api-key": []byte("test-key")}}
				if err := r.Management.Create(ctx, source); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.connect(ctx, c, m, app.GetName()); err != nil {
				t.Fatal(err)
			}
			output := &corev1.Secret{}
			if err := r.App.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: c.Name + "-conn"}, output); err != nil {
				t.Fatal(err)
			}
			if kind == "Bucket" {
				if string(output.Data["endpoint"]) != "https://s3.example" || string(output.Data["bucketName"]) != "physical-bucket" || len(output.Data) != 4 {
					t.Fatal("incorrect bucket outputs")
				}
			} else if string(output.Data["api_key"]) != "test-key" || string(output.Data["endpoint"]) != "http://db.dp-test.svc.cluster.local:6333" || len(output.Data) != 2 {
				t.Fatal("incorrect Qdrant outputs")
			}
			for _, action := range d.Actions() {
				if action.GetResource().Resource == "secrets" {
					t.Fatal("read management Secret")
				}
			}
		})
	}
}
