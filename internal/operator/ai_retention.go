package operator

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Retained data applications and usable AI keys must not disappear merely
// because all ServiceClaims were removed before organization teardown.
func (s *session) retainedAIDataServices(ctx context.Context, tier string) error {
	ns := TenantNamespace(s.o.Name, tier)
	for _, resource := range []string{"buckets", "qdrants"} {
		items, err := s.r.Management.list(ctx, appsAPI, resource, ns)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if len(items) > 0 {
			return pending("retained %s %s/%s blocks tenant deletion", resource, ns, items[0].GetName())
		}
	}
	keys, err := s.r.Management.list(ctx, aiAPI, "apikeys", ns)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	for _, key := range keys {
		phase, _, _ := unstructured.NestedString(key.Object, "status", "phase")
		observed, _, _ := unstructured.NestedInt64(key.Object, "status", "observedGeneration")
		if phase != "Expired" || observed < key.GetGeneration() {
			return pending("APIKey %s/%s must be revoked before tenant deletion", ns, key.GetName())
		}
	}
	return nil
}
