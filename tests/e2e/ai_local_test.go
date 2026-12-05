//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestAIMatrixContract(t *testing.T) {
	m, err := readMatrix()
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"models", "endpoints", "keys"} {
		for _, tier := range []string{"nonprod", "prod"} {
			read, ok := m.Actions["ai-read-"+resource+"-"+tier]
			if !ok || read.Endpoint != "ai" || contains(read.Allow, "auditor") || !contains(read.Allow, "developer") {
				t.Fatal("missing AI read coverage")
			}
			create, ok := m.Actions["ai-create-"+resource+"-"+tier]
			if !ok || create.Fixture != "ai-"+resource || create.Endpoint != "aiKubernetes" {
				t.Fatal("missing executable creation fixture")
			}
			if tier == "prod" && len(create.Allow) != 0 {
				t.Fatal("direct production mutation permitted")
			}
			if tier == "nonprod" && (!contains(create.Allow, "developer") || contains(create.Allow, "finance")) {
				t.Fatal("nonprod role regression")
			}
		}
	}
	for _, name := range []string{"ai-read-key-material", "ai-read-content-without-grant", "ai-invoke-foreign-model"} {
		a, ok := m.Actions[name]
		if !ok || len(a.Allow) != 0 {
			t.Fatal("missing mandatory denial", name)
		}
	}
	if !contains(m.Actions["ai-read-costs"].Allow, "finance") {
		t.Fatal("finance cannot read AI costs")
	}
}

func TestAICleanupConfinement(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		name := "cell-run1-random"
		obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "APIKey"}}
		obj.SetNamespace("tenant-acme-prod")
		obj.SetName(name)
		obj.SetUID("fixture-uid")
		obj.SetResourceVersion("7")
		run := "run1"
		if foreign {
			run = "other"
		}
		obj.SetLabels(map[string]string{"aep.aenix.io/e2e-run": run})
		c := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		if err := c.Tracker().Create(schema.GroupVersionResource{Group: "ai.aenix.io", Version: "v1alpha1", Resource: "apikeys"}, obj, obj.GetNamespace()); err != nil {
			t.Fatal(err)
		}
		deleted := false
		c.PrependReactor("delete", "apikeys", func(a ktesting.Action) (bool, runtime.Object, error) {
			opts := a.(ktesting.DeleteAction).GetDeleteOptions()
			if opts.Preconditions == nil || *opts.Preconditions.UID != "fixture-uid" || *opts.Preconditions.ResourceVersion != "7" {
				t.Fatal("unbounded delete")
			}
			deleted = true
			return false, nil, nil
		})
		err := deleteAIFixture(context.Background(), c, obj.GetNamespace(), "apikeys", name, "run1")
		if foreign {
			if err == nil || deleted {
				t.Fatal("foreign object deleted")
			}
		} else if err != nil || !deleted {
			t.Fatal(err)
		}
		if err := deleteAIFixture(context.Background(), c, obj.GetNamespace(), "secrets", name, "run1"); err == nil {
			t.Fatal("secret cleanup allowed")
		}
		if err := deleteAIFixture(context.Background(), c, obj.GetNamespace(), "apikeys", "existing", "run1"); err == nil {
			t.Fatal("non-run name accepted")
		}
	}
}

func TestAIConfigRequiresFixturesAndHTTPS(t *testing.T) {
	c := config{Endpoints: map[string]string{"ai": "http://ai.example"}, AI: &aiConfig{}}
	if err := validateAIConfig(c); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatal(err)
	}
	c.Endpoints["ai"] = "https://ai.example"
	if err := validateAIConfig(c); err == nil {
		t.Fatal("Kubernetes endpoint optional")
	}
	c.Endpoints["aiKubernetes"] = "https://management.example"
	if err := validateAIConfig(c); err == nil {
		t.Fatal("cleanup credential optional")
	}
	c.ManagementKubeconfig = "management.yaml"
	if err := validateAIConfig(c); err == nil {
		t.Fatal("fixtures optional")
	}
}
