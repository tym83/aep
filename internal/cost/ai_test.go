package cost

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fake "k8s.io/client-go/dynamic/fake"
)

func TestAITokenFeed(t *testing.T) {
	for _, tc := range []struct {
		name, currency, org string
		cost                float64
		bad                 bool
	}{
		{"valid", "USD", "acme", 3, false}, {"currency", "EUR", "acme", 3, false}, {"foreign", "USD", "other", 3, true}, {"negative", "USD", "acme", -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer billing" || r.URL.Path != "/v1/usage/report" || r.URL.Query().Get("format") != "aep" || r.URL.Query().Get("tenant") != "tenant-acme-prod" {
					t.Error("invalid request")
				}
				_ = json.NewEncoder(w).Encode([]Row{{Organization: tc.org, Tier: "prod", ResourceID: "req-1", Category: "AI", Currency: tc.currency, Cost: tc.cost, Tags: map[string]string{"ai.aenix.io/product": "tokens"}}, {Cost: 100, Tags: map[string]string{"ai.aenix.io/product": "gpu-pod"}}})
			}))
			defer server.Close()
			warnings := []string{}
			a := AI{URL: server.URL, Token: "billing", Warn: func(s string) { warnings = append(warnings, s) }}
			rows, err := a.Tokens(context.Background(), "acme", "prod", "USD", hour)
			if (err != nil) != tc.bad {
				t.Fatalf("%v", err)
			}
			if tc.bad {
				return
			}
			if tc.currency == "USD" && (len(rows) != 1 || sum(rows) != 3) {
				t.Fatal(rows)
			}
			if tc.currency != "USD" && (len(rows) != 0 || len(warnings) != 1) {
				t.Fatal(rows, warnings)
			}
		})
	}
}

func TestAICollectorConservesVMCharges(t *testing.T) {
	c := fixture(t)
	baseline, err := c.Collect(context.Background(), hour)
	if err != nil {
		t.Fatal(err)
	}
	// Add a GPUClass list to the existing dynamic fake and mark the fixture VM
	// with the app-cluster identity rendered by Cozystack's node template.
	old := c.Client.(*fake.FakeDynamicClient)
	objects := []runtime.Object{}
	resources := map[schema.GroupVersionResource]string{}
	for _, g := range []schema.GroupVersionResource{GVR("aep.aenix.io", "v1alpha1", "ratecards"), GVR("aep.aenix.io", "v1alpha1", "organizations"), GVR("apps.cozystack.io", "v1alpha1", "postgreses"), GVR("apps.cozystack.io", "v1alpha1", "redises"), GVR("apps.cozystack.io", "v1alpha1", "kuberneteses"), GVR("apps.cozystack.io", "v1alpha1", "buckets"), GVR("kubevirt.io", "v1", "virtualmachines"), GVR("", "v1", "pods"), GVR("", "v1", "persistentvolumeclaims"), GVR("", "v1", "services")} {
		list, e := old.Resource(g).List(context.Background(), metav1.ListOptions{})
		if e != nil {
			t.Fatal(e)
		}
		resources[g] = list.GetKind()
		for i := range list.Items {
			u := list.Items[i].DeepCopy()
			if u.GetKind() == "Organization" && u.GetName() == "acme" {
				_ = unstructured.SetNestedMap(u.Object, map[string]any{"prod": map[string]any{}}, "spec", "ai", "tiers")
			}
			if u.GetKind() == "VirtualMachine" {
				u.SetLabels(map[string]string{"cluster.x-k8s.io/cluster-name": "kubernetes-apps"})
			}
			objects = append(objects, u)
		}
	}
	it, e := old.Resource(GVR("instancetype.kubevirt.io", "v1beta1", "virtualmachineclusterinstancetypes")).Get(context.Background(), "u1.large", metav1.GetOptions{})
	if e != nil {
		t.Fatal(e)
	}
	objects = append(objects, it)
	resources[GVR("ai.aenix.io", "v1alpha1", "gpuclasses")] = "GPUClassList"
	objects = append(objects, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ai.aenix.io/v1alpha1", "kind": "GPUClass", "metadata": map[string]any{"name": "a100"}, "spec": map[string]any{"source": map[string]any{"devicePlugin": map[string]any{"resourceName": "nvidia.com/A100"}}}}})
	c.Client = fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), resources, objects...)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path == "/v1/usage/report" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		calls++
		if q.Get("capacityGPUSeconds") != "3600" || q.Get("cluster") != "tenant-acme-prod/kubernetes-apps-admin-kubeconfig" || q.Get("amount") != "2.000000000" {
			t.Error(q)
		}
		amount, _ := strconv.ParseFloat(q.Get("amount"), 64)
		base := Row{Organization: q.Get("organization"), Tier: q.Get("tier"), ResourceID: q.Get("resourceId"), Currency: q.Get("currency"), RateCard: q.Get("rateCard"), Category: "GPU", Tags: map[string]string{"ai.aenix.io/allocation": "true"}}
		used, idle := base, base
		used.Project = "ai-project"
		used.Service = "endpoint"
		used.Cost = amount * .25
		idle.Cost = amount * .75
		idle.Unallocated = true
		_ = json.NewEncoder(w).Encode([]Row{used, idle})
	}))
	defer server.Close()
	c.AI = &AI{URL: server.URL, Token: "billing"}
	rows, err := c.Collect(context.Background(), hour)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || math.Abs(sum(rows)-sum(baseline)) > 1e-9 {
		t.Fatalf("double counted: before=%g after=%g calls=%d", sum(baseline), sum(rows), calls)
	}
	allocated, idle := 0.0, 0.0
	for _, r := range rows {
		if strings.Contains(r.ResourceID, "/gpu/") {
			if r.Unallocated {
				idle += r.Cost
			} else {
				allocated += r.Cost
			}
		}
	}
	if allocated != .5 || idle != 1.5 {
		t.Fatal(allocated, idle)
	}
}

func TestAIGPURejectsOverchargeAndCurrencyMismatch(t *testing.T) {
	for _, currency := range []string{"USD", "EUR"} {
		t.Run(currency, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode([]Row{{Organization: "acme", Tier: "prod", ResourceID: "vm-gpu", RateCard: "aep", Category: "GPU", Currency: currency, Cost: 5, Tags: map[string]string{"ai.aenix.io/allocation": "true"}}})
			}))
			defer server.Close()
			warnings := 0
			a := AI{URL: server.URL, Token: "billing", Warn: func(string) { warnings++ }}
			source := GPUAllocation{Row: Row{Organization: "acme", Tier: "prod", ResourceID: "vm-gpu", RateCard: "aep", Category: "Compute", Currency: "USD", Cost: 2}, Class: "a100", Cluster: "apps", Count: 1}
			rows, err := a.Allocate(context.Background(), source, hour)
			if currency == "USD" && err == nil {
				t.Fatal("accepted overcharge")
			}
			if currency == "EUR" && (err != nil || sum(rows) != 2 || warnings != 1 || !rows[0].Unallocated) {
				t.Fatalf("currency fallback: %v %v", rows, err)
			}
		})
	}
}

func TestAIMeterDoesNotForwardTokenOnRedirect(t *testing.T) {
	leaked := false
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer sink.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, sink.URL, 302) }))
	defer source.Close()
	a := AI{URL: source.URL, Token: "billing"}
	if _, err := a.Tokens(context.Background(), "acme", "prod", "USD", hour); err == nil || leaked {
		t.Fatal("redirect accepted")
	}
}
