package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func aiSession(t *testing.T) *session {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	o := organization()
	o.Spec.AI = &api.AISpec{Tiers: map[string]api.AITierSpec{
		"nonprod": {TokensMonthly: "500.00"}, "prod": {TokensMonthly: "2000.00"},
	}}
	card := &api.RateCard{ObjectMeta: metav1.ObjectMeta{Name: "current"}, Spec: api.RateCardSpec{Currency: "USD", EffectiveFrom: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(o).WithObjects(o, card).Build()
	return &session{o: o, r: &Reconciler{Client: c, Management: &Cluster{Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}}}
}

func TestAIProvisioning(t *testing.T) {
	s := aiSession(t)
	err := s.ai(context.Background())
	var waiting *pendingError
	if !errors.As(err, &waiting) {
		t.Fatalf("must not claim unimplemented GPU/gateway integration ready: %v", err)
	}
	for tier, amount := range map[string]string{"nonprod": "500.00", "prod": "2000.00"} {
		ns := TenantNamespace(s.o.Name, tier)
		u, err := s.r.Management.get(context.Background(), aiAPI, "usagepolicies", ns, "default")
		if err != nil {
			t.Fatal(err)
		}
		if hrField(t, u, "spec", "budget", "amount") != amount || hrField(t, u, "spec", "currency") != "USD" || hrField(t, u, "spec", "prepaid") != false {
			t.Fatal(u)
		}
		if u.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || u.GetLabels()[OwnerLabel] != string(s.o.UID) {
			t.Fatal(u)
		}
		cm, err := s.r.Management.get(context.Background(), aiAPI, "aiorganizationpolicies", ns, "default")
		if err != nil {
			t.Fatal(err)
		}
		if hrField(t, cm, "spec", "contentLogging") != "off" || cm.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" {
			t.Fatal(cm)
		}
	}
}

func TestAINoConfigurationDoesNotContactCozyAI(t *testing.T) {
	s := &session{o: organization()}
	if err := s.ai(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAIForeignPolicyIsNotAdopted(t *testing.T) {
	s := aiSession(t)
	u := obj(aiAPI, "UsagePolicy", TenantNamespace(s.o.Name, "nonprod"), "default", M{"currency": "EUR"})
	_, err := s.r.Management.resource(aiAPI, "usagepolicies", u.GetNamespace()).Create(context.Background(), u, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ai(context.Background()); err == nil || !strings.Contains(err.Error(), "refusing to adopt") {
		t.Fatalf("got %v", err)
	}
}

func TestAIReadinessDoesNotBlockOtherSteps(t *testing.T) {
	s := aiSession(t)
	ran := false
	_, err := s.r.runSteps(context.Background(), s.o, []reconcileStep{{name: AICondition, run: s.ai}, {name: "VCSReady", run: func(context.Context) error { ran = true; return nil }}})
	if err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(s.o.Status.Conditions, AICondition)
	if !ran || s.o.Status.Phase != "Pending" || c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Pending" {
		t.Fatalf("ran=%v status=%+v", ran, s.o.Status)
	}
}

func TestAIMissingRateCardDoesNotInventCurrency(t *testing.T) {
	s := aiSession(t)
	cards := &api.RateCardList{}
	if err := s.r.List(context.Background(), cards); err != nil {
		t.Fatal(err)
	}
	for i := range cards.Items {
		if err := s.r.Delete(context.Background(), &cards.Items[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ai(context.Background()); err == nil || !strings.Contains(err.Error(), "no rate card") {
		t.Fatalf("got %v", err)
	}
}

func TestAIBootstrapEnrollmentAndCleanup(t *testing.T) {
	ctx := context.Background()
	s := aiSession(t)
	s.o.Spec.Quotas["gpu"] = "3"
	nonprod := s.o.Spec.AI.Tiers["nonprod"]
	nonprod.GPU = map[string]int64{"h100": 1, "a100": 1}
	s.o.Spec.AI.Tiers["nonprod"] = nonprod
	prod := s.o.Spec.AI.Tiers["prod"]
	prod.GPU = map[string]int64{"h100": 1}
	s.o.Spec.AI.Tiers["prod"] = prod
	if err := s.ai(ctx); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Fatalf("got %v", err)
	}
	for _, tier := range []string{"nonprod", "prod"} {
		tenant := TenantNamespace(s.o.Name, tier)
		cm, err := s.r.Management.get(ctx, "v1", "configmaps", "cozy-ai", tenant)
		if err != nil {
			t.Fatal(err)
		}
		if cm.GetLabels()["ai.aenix.io/bootstrap"] != "true" || cm.GetLabels()[OwnerLabel] != string(s.o.UID) || cm.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" {
			t.Fatal(cm)
		}
		var enrollment struct {
			APIVersion string `json:"apiVersion"`
			Tenant     string `json:"tenant"`
			Budgets    []struct {
				Class         string `json:"class"`
				Nominal, Hard int64
			} `json:"budgets"`
		}
		if err := json.Unmarshal([]byte(hrField(t, cm, "data", "config.json").(string)), &enrollment); err != nil {
			t.Fatal(err)
		}
		if enrollment.APIVersion != "bootstrap.ai.aenix.io/v1alpha1" || enrollment.Tenant != tenant || len(enrollment.Budgets) != len(s.o.Spec.AI.Tiers[tier].GPU) {
			t.Fatal(enrollment)
		}
		for _, b := range enrollment.Budgets {
			if b.Nominal != b.Hard || b.Hard != s.o.Spec.AI.Tiers[tier].GPU[b.Class] {
				t.Fatal(b)
			}
		}
	}
	// Ordered deletion waits between tiers; remote cleanup belongs to bootstrap.
	for i := 0; i < 2; i++ {
		if err := s.cleanupAI(ctx); err == nil {
			t.Fatal("deletion must wait")
		}
	}
	if err := s.cleanupAI(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRetainedAIKeyBlocksOrganizationDeletion(t *testing.T) {
	ctx := context.Background()
	s := aiSession(t)
	s.r.Management, _, _ = fakeCluster()
	key := obj(aiAPI, "APIKey", "tenant-acme-prod", "retained", M{})
	key.SetGeneration(2)
	key.Object["status"] = M{"phase": "Active", "observedGeneration": int64(2)}
	ri := s.r.Management.resource(aiAPI, "apikeys", key.GetNamespace())
	if _, err := ri.Create(ctx, key, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.retainedAIDataServices(ctx, "prod"); err == nil {
		t.Fatal("active key did not block deletion")
	}
	key.Object["status"] = M{"phase": "Expired", "observedGeneration": int64(1)}
	if _, err := ri.Update(ctx, key, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.retainedAIDataServices(ctx, "prod"); err == nil {
		t.Fatal("stale revocation allowed deletion")
	}
	key.Object["status"] = M{"phase": "Expired", "observedGeneration": int64(2)}
	if _, err := ri.Update(ctx, key, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.retainedAIDataServices(ctx, "prod"); err != nil {
		t.Fatal(err)
	}
	bucket := obj(appsAPI, "Bucket", "tenant-acme-prod", "retained", M{})
	if _, err := s.r.Management.resource(appsAPI, "buckets", bucket.GetNamespace()).Create(ctx, bucket, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.retainedAIDataServices(ctx, "prod"); err == nil {
		t.Fatal("retained bucket allowed deletion")
	}
}

func TestAIBootstrapReadinessBindsDefaultsAndEnrollment(t *testing.T) {
	ctx := context.Background()
	s := aiSession(t)
	defaults := obj("v1", "ConfigMap", s.aiBootstrapNamespace(), "cozyai-bootstrap-defaults", nil)
	defaults.Object["data"] = M{"defaults.json": "defaults-v1"}
	if _, err := s.r.Management.resource("v1", "configmaps", defaults.GetNamespace()).Create(ctx, defaults, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	enrollment := obj("v1", "ConfigMap", s.aiBootstrapNamespace(), "tenant-acme-prod", nil)
	hash := sha256.Sum256([]byte("enrollment-v1\x00defaults-v1"))
	enrollment.SetAnnotations(map[string]string{"ai.aenix.io/bootstrap-state": "Ready", "ai.aenix.io/bootstrap-observed-config": hex.EncodeToString(hash[:])})
	if ready, err := s.aiBootstrapReady(ctx, enrollment, "enrollment-v1"); err != nil || !ready {
		t.Fatalf("ready=%v %v", ready, err)
	}
	if ready, err := s.aiBootstrapReady(ctx, enrollment, "enrollment-v2"); err != nil || ready {
		t.Fatalf("stale enrollment ready=%v %v", ready, err)
	}
	defaults.Object["data"] = M{"defaults.json": "defaults-v2"}
	if _, err := s.r.Management.resource("v1", "configmaps", defaults.GetNamespace()).Update(ctx, defaults, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if ready, err := s.aiBootstrapReady(ctx, enrollment, "enrollment-v1"); err != nil || ready {
		t.Fatalf("stale defaults ready=%v %v", ready, err)
	}
}

func TestAIGatewayEnforcedGeneration(t *testing.T) {
	for _, tc := range []struct {
		name                string
		observed, condition int64
		status              string
		deleting, want      bool
	}{
		{"current", 2, 2, "True", false, true},
		{"stale status", 1, 2, "True", false, false},
		{"stale condition", 2, 1, "True", false, false},
		{"denied", 2, 2, "False", false, false},
		{"deleting", 2, 2, "True", true, false},
		{"unknown", 2, 2, "Unknown", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := obj(aiAPI, "AIOrganizationPolicy", "tenant-acme-prod", "default", nil)
			o.SetGeneration(2)
			if tc.deleting {
				now := metav1.Now()
				o.SetDeletionTimestamp(&now)
			}
			o.Object["status"] = M{"observedGeneration": tc.observed, "conditions": []any{M{"type": "Enforced", "status": tc.status, "observedGeneration": tc.condition}}}
			if got := aiGatewayEnforced(o); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestAIGatewaySpecMapping(t *testing.T) {
	a := &api.AISpec{ExternalProviders: []string{"approved-provider"}, Guardrails: api.AIGuardrails{Policy: "bank"}, ContentLogging: "hashed", DedicatedGateway: true}
	tier := api.AITierSpec{Models: api.AIModels{Allowed: []string{"model"}, RequireSigned: true, RequireApproved: true, MaxRiskClass: "high"}}
	spec := aiGatewaySpec(a, tier)
	raw, _ := json.Marshal(spec)
	for _, expected := range []string{`"maxDataClassification":"public"`, `"failMode":"closed"`, `"dedicatedGateway":true`, `"names":["model"]`, `"requireApproved":true`, `"requireSigned":true`} {
		if !strings.Contains(string(raw), expected) {
			t.Fatalf("missing %s: %s", expected, raw)
		}
	}
}

func TestAIReadyAfterBothTiersEnforce(t *testing.T) {
	ctx := context.Background()
	s := aiSession(t)
	if err := s.ai(ctx); err == nil {
		t.Fatal("missing acknowledgement accepted")
	}
	for _, tier := range Tiers(s.o) {
		ns := TenantNamespace(s.o.Name, tier)
		enrollment, _ := s.r.Management.get(ctx, "v1", "configmaps", s.aiBootstrapNamespace(), ns)
		config, _, _ := unstructured.NestedString(enrollment.Object, "data", "config.json")
		hash := sha256.Sum256([]byte(config + "\x00"))
		annotations := enrollment.GetAnnotations()
		annotations["ai.aenix.io/bootstrap-state"] = "Ready"
		annotations["ai.aenix.io/bootstrap-observed-config"] = hex.EncodeToString(hash[:])
		enrollment.SetAnnotations(annotations)
		if _, err := s.r.Management.resource("v1", "configmaps", enrollment.GetNamespace()).Update(ctx, enrollment, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		p, _ := s.r.Management.get(ctx, aiAPI, "aiorganizationpolicies", ns, "default")
		p.SetGeneration(1)
		p.Object["status"] = M{"observedGeneration": int64(1), "conditions": []any{M{"type": "Enforced", "status": "True", "observedGeneration": int64(1)}}}
		if _, err := s.r.Management.resource(aiAPI, "aiorganizationpolicies", ns).Update(ctx, p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// The dynamic fake does not implement SSA. Preserve the already-created spec/status.
	c := s.r.Management.Dynamic.(*dynamicfake.FakeDynamicClient)
	c.PrependReactor("patch", "*", func(a ktesting.Action) (bool, runtime.Object, error) {
		patch := a.(ktesting.PatchAction)
		o, err := c.Tracker().Get(a.GetResource(), a.GetNamespace(), patch.GetName())
		return true, o, err
	})
	_, err := s.r.runSteps(ctx, s.o, []reconcileStep{{name: AICondition, run: s.ai}})
	if err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(s.o.Status.Conditions, AICondition)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != s.o.Generation {
		t.Fatalf("%+v", condition)
	}
}

func TestAITierGatewayURL(t *testing.T) {
	if got := aiTierGatewayURL("https://ai.{org}-{tier}.example/v1", "acme", "prod"); got != "https://ai.acme-prod.example/v1" {
		t.Fatal(got)
	}
}

func TestAIOrganizationPolicyWireContract(t *testing.T) {
	s := aiSession(t)
	_ = s.ai(context.Background())
	p, err := s.r.Management.get(context.Background(), aiAPI, "aiorganizationpolicies", TenantNamespace(s.o.Name, "prod"), "default")
	if err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("AEP_ORGANIZATION_POLICY_FIXTURE"); path != "" {
		raw, err := json.Marshal(p.Object)
		if err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := root.WriteFile(filepath.Base(path), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
