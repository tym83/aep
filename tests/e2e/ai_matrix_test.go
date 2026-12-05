//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

type aiConfig struct {
	// Specs must create lightweight fixtures with no model download or GPU use.
	Specs map[string]map[string]any
	// Existing production keys and model aliases, keyed by organization name.
	Keys, Models map[string]string
}

func validateAIConfig(c config) error {
	if c.AI == nil {
		return nil
	}
	u, err := url.Parse(c.Endpoints["ai"])
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("AI acceptance requires a public HTTPS adapter endpoint")
	}
	kube, err := url.Parse(c.Endpoints["aiKubernetes"])
	if err != nil || kube.Scheme != "https" || kube.Host == "" || kube.User != nil || kube.RawQuery != "" || kube.Fragment != "" {
		return fmt.Errorf("AI creation probes require a public HTTPS Kubernetes API endpoint")
	}
	if c.ManagementKubeconfig == "" {
		return fmt.Errorf("AI acceptance requires management kubeconfig for exact run-owned cleanup")
	}
	for _, kind := range []string{"models", "endpoints", "keys"} {
		if len(c.AI.Specs[kind]) == 0 {
			return fmt.Errorf("AI acceptance requires %s fixture spec", kind)
		}
	}
	for _, org := range c.Organizations {
		if c.AI.Keys[org.Name] == "" || c.AI.Models[org.Name] == "" {
			return fmt.Errorf("AI acceptance requires existing key and model fixtures for %s", org.Name)
		}
	}
	return nil
}

func (s *suite) aiMatrixFixture(a action, org int, name, path string, body any) (string, any) {
	foreign := 1 - org
	path = strings.ReplaceAll(path, "{aiKey}", url.PathEscape(s.c.AI.Keys[s.c.Organizations[org].Name]))
	if a.Fixture == "" {
		if input, ok := body.(map[string]any); ok && input["model"] == "{foreignAIModel}" {
			input["model"] = s.c.AI.Models[s.c.Organizations[foreign].Name]
		}
		return path, body
	}
	resource := strings.TrimPrefix(a.Fixture, "ai-")
	kind := map[string]string{"models": "Model", "endpoints": "InferenceEndpoint", "keys": "APIKey"}[resource]
	if kind == "" {
		s.t.Fatal("unknown AI fixture kind")
	}
	spec := s.expand(s.c.AI.Specs[resource], org, name).(map[string]any)
	tier := "nonprod"
	if strings.Contains(path, "tier=prod") || strings.Contains(path, "-prod/") {
		tier = "prod"
	}
	namespace := "tenant-" + s.c.Organizations[org].Name + "-" + tier
	fixture := object(name, spec, s.run)
	fixture["apiVersion"] = "ai.aenix.io/v1alpha1"
	fixture["kind"] = kind
	fixture["metadata"].(map[string]any)["namespace"] = namespace
	// Register cleanup before the denied call too, so an authorization regression
	// cannot leave a newly created production fixture behind.
	s.cleanupAIObject(namespace, map[string]string{"models": "models", "endpoints": "inferenceendpoints", "keys": "apikeys"}[resource], name)
	return path, fixture
}

func (s *suite) cleanupAIObject(namespace, resource, name string) {
	cfg, err := clientcmd.BuildConfigFromFlags("", s.c.ManagementKubeconfig)
	if err != nil {
		s.t.Fatal("AI cleanup credential unavailable (details redacted)")
	}
	cfg.Timeout = 15 * time.Second
	c, err := dynamic.NewForConfig(cfg)
	if err != nil {
		s.t.Fatal("AI cleanup client unavailable (details redacted)")
	}
	s.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := deleteAIFixture(ctx, c, namespace, resource, name, s.run); err != nil {
			s.t.Error("AI fixture cleanup failed (details redacted)")
		}
	})
}

func deleteAIFixture(ctx context.Context, c dynamic.Interface, namespace, resource, name, run string) error {
	if !contains([]string{"models", "inferenceendpoints", "apikeys"}, resource) || run == "" || !strings.Contains(name, "-"+run+"-") || !strings.HasPrefix(namespace, "tenant-") {
		return fmt.Errorf("refusing unscoped AI cleanup")
	}
	objects := c.Resource(schema.GroupVersionResource{Group: "ai.aenix.io", Version: "v1alpha1", Resource: resource}).Namespace(namespace)
	obj, err := objects.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if obj.GetLabels()["aep.aenix.io/e2e-run"] != run {
		return fmt.Errorf("refusing foreign AI object cleanup")
	}
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	if err := objects.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}}); err != nil {
		return err
	}
	return wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		current, err := objects.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if current.GetUID() != uid {
			return false, fmt.Errorf("AI fixture identity changed during cleanup")
		}
		return false, nil
	})
}
