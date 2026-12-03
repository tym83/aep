package bridge

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/kinds"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func (r *Reconciler) connectBucket(ctx context.Context, c *api.ServiceClaim, m kinds.Mapping, name string) (bool, error) {
	app, err := r.Dynamic.Resource(m.GVR()).Namespace(r.TenantNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if app.GetAnnotations()[Domain+"claim-uid"] != string(c.UID) || app.GetAnnotations()[Domain+"paused"] == "true" {
		return false, fmt.Errorf("bucket ownership or pause state changed")
	}
	users, _, _ := unstructured.NestedMap(app.Object, "spec", "users")
	if len(users) != 1 {
		return false, fmt.Errorf("bucket requires exactly one connection user")
	}
	var username string
	for user := range users {
		username = user
	}
	source := m.Release(name) + "-" + username + "-credentials"
	data := map[string][]byte{}
	for _, field := range []string{"accessKey", "secretKey", "endpoint", "bucketName"} {
		value, err := r.credential(ctx, source, field)
		if err != nil {
			return false, err
		}
		if len(value) == 0 {
			return false, fmt.Errorf("bucket credential field %s is empty", field)
		}
		data[field] = value
	}
	endpoint := string(data["endpoint"])
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false, fmt.Errorf("bucket endpoint must be an HTTPS origin")
	}
	data["endpoint"] = []byte(strings.TrimSuffix(endpoint, "/"))
	secret := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: outputMeta(c, c.Name+"-conn"), Type: corev1.SecretTypeOpaque, Data: data}
	if _, err := r.applyOutputs(ctx, c, secret); err != nil {
		return false, err
	}
	c.Status.Connection = &api.Connection{Host: u.Hostname(), Port: 443, Database: string(data["bucketName"]), Username: username, SecretName: secret.Name}
	return false, nil
}
