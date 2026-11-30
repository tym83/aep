package operator

import (
	"context"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
)

// Releases go in reverse dependency order: removing kgateway (and its CRDs)
// before the data plane leaves the data plane release impossible to uninstall.
func TestDeleteOwnedReleasesFollowsDependencies(t *testing.T) {
	ns := "tenant-acme-nonprod"
	hr := func(name string, deps ...string) *unstructured.Unstructured {
		u := obj(helmAPI, "HelmRelease", ns, name, nil)
		u.SetLabels(map[string]string{OwnerLabel: "org-uid"})
		u.SetUID(types.UID("uid-" + name))
		if len(deps) > 0 {
			var d []any
			for _, n := range deps {
				d = append(d, map[string]any{"name": n})
			}
			u.Object["spec"] = map[string]any{"dependsOn": d}
		}
		return u
	}
	mgmt, dyn, _ := fakeCluster([]runtime.Object{
		hr("aep-kgateway-crds"),
		hr("aep-kgateway", "aep-kgateway-crds"),
		hr("aep-openchoreo-data-plane", "aep-kgateway"),
		hr("aep-strimzi-kafka-operator", "aep-openchoreo-data-plane"),
		hr("aep-kyverno"),
	}...)
	s := &session{o: organization(), r: &Reconciler{Management: mgmt}}
	var rounds [][]string
	for i := 0; i < 10; i++ {
		dyn.ClearActions()
		err := s.deleteOwnedReleases(context.Background(), ns)
		var deleted []string
		for _, a := range dyn.Actions() {
			if a.GetVerb() == "delete" {
				deleted = append(deleted, a.(ktesting.DeleteAction).GetName())
			}
		}
		slices.Sort(deleted)
		if err == nil {
			if len(deleted) != 0 {
				t.Fatal("deleted without reporting progress", deleted)
			}
			break
		}
		rounds = append(rounds, deleted)
	}
	want := [][]string{
		{"aep-kyverno", "aep-strimzi-kafka-operator"},
		{"aep-openchoreo-data-plane"},
		{"aep-kgateway"},
		{"aep-kgateway-crds"},
	}
	if !slices.EqualFunc(rounds, want, slices.Equal[[]string]) {
		t.Fatalf("deletion rounds %v, want %v", rounds, want)
	}
}
