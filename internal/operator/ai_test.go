package operator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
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
		cm, err := s.r.Management.get(context.Background(), "v1", "configmaps", ns, "aep-ai-desired")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(hrField(t, cm, "data", "policy.json").(string), `"version":"aep.ai/v1"`) {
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
