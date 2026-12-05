package operator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"maps"
	"slices"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/cost"
)

const AICondition = "AIReady"
const aiGuardrailPolicyField = "policy"
const aiAPI = "ai.aenix.io/v1alpha1"

// ai publishes tier policy; only the gateway can acknowledge enforcement.
func (s *session) ai(ctx context.Context) error {
	if s.o.Spec.AI == nil {
		return nil
	}
	if err := ValidateAI(s.o); err != nil {
		return err
	}
	cards := &api.RateCardList{}
	if err := s.r.List(ctx, cards); err != nil {
		return fmt.Errorf("AI rate cards: %w", err)
	}
	card, err := cost.SelectRate(cards.Items, time.Now())
	if err != nil {
		return fmt.Errorf("AI currency: %w", err)
	}
	var bootstrapPending, gatewayPending []string
	for _, tier := range Tiers(s.o) {
		policy, enabled := s.o.Spec.AI.Tiers[tier]
		if !enabled {
			continue
		}
		ns := TenantNamespace(s.o.Name, tier)
		budgets := []any{}
		for _, class := range slices.Sorted(maps.Keys(policy.GPU)) {
			count := policy.GPU[class]
			budgets = append(budgets, M{"class": class, "nominal": count, "hard": count})
		}
		enrollment := obj("v1", "ConfigMap", s.aiBootstrapNamespace(), ns, nil)
		enrollment.SetLabels(map[string]string{"ai.aenix.io/bootstrap": "true"})
		enrollment.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops"})
		config, err := json.Marshal(M{"apiVersion": "bootstrap.ai.aenix.io/v1alpha1", "tenant": ns, "budgets": budgets})
		if err != nil {
			return err
		}
		enrollment.Object["data"] = M{"config.json": string(config)}
		if err := s.r.Management.apply(ctx, s.o, "configmaps", enrollment); err != nil {
			return fmt.Errorf("AI tier %s bootstrap enrollment: %w", tier, err)
		}
		observed, err := s.r.Management.get(ctx, "v1", "configmaps", enrollment.GetNamespace(), enrollment.GetName())
		if err != nil {
			return err
		}
		ready, err := s.aiBootstrapReady(ctx, observed, string(config))
		if err != nil {
			return err
		}
		if !ready {
			bootstrapPending = append(bootstrapPending, tier)
		}

		usage := obj(aiAPI, "UsagePolicy", ns, "default", M{
			"currency": card.Spec.Currency, "prepaid": false,
			"budget":     M{"amount": policy.TokensMonthly, "period": "month"},
			"thresholds": []any{M{"name": "monthly-budget", "budgetPercent": int64(100), "action": "block-new"}},
		})
		usage.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops"})
		if err := s.r.Management.apply(ctx, s.o, "usagepolicies", usage); err != nil {
			return fmt.Errorf("AI tier %s usage policy: %w", tier, err)
		}
		settings := obj(aiAPI, "AIOrganizationPolicy", ns, "default", aiGatewaySpec(s.o.Spec.AI, policy))
		settings.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops"})
		if err := s.r.Management.apply(ctx, s.o, "aiorganizationpolicies", settings); err != nil {
			return fmt.Errorf("AI tier %s gateway policy: %w", tier, err)
		}
		observedPolicy, err := s.r.Management.get(ctx, aiAPI, "aiorganizationpolicies", ns, "default")
		if err != nil {
			return err
		}
		if !aiGatewayEnforced(observedPolicy) {
			gatewayPending = append(gatewayPending, tier)
		}

	}
	if len(bootstrapPending) > 0 {
		return pending("Waiting for cozyai GPU bootstrap in tiers %v", bootstrapPending)
	}
	if len(gatewayPending) > 0 {
		return pending("Waiting for cozyai gateway enforcement in tiers %v", gatewayPending)
	}
	return nil
}

func (s *session) aiMessage() string {
	if s.o.Spec.AI == nil {
		return "AI is not configured"
	}
	return "AI policy reconciled"
}

func (s *session) aiBootstrapNamespace() string {
	if s.r.Options.AIBootstrapNamespace != "" {
		return s.r.Options.AIBootstrapNamespace
	}
	return "cozy-ai"
}

// Bootstrap's finalizer removes workload infrastructure before AEP deletes
// the tier credentials and clusters needed to perform that cleanup.
func (s *session) cleanupAI(ctx context.Context) error {
	for _, tier := range []string{"nonprod", "prod"} {
		if err := s.deleteNamed(ctx, s.r.Management, "v1", "configmaps", s.aiBootstrapNamespace(), TenantNamespace(s.o.Name, tier)); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) aiBootstrapReady(ctx context.Context, enrollment *unstructured.Unstructured, config string) (bool, error) {
	defaults, err := s.r.Management.get(ctx, "v1", "configmaps", s.aiBootstrapNamespace(), "cozyai-bootstrap-defaults")
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	raw := ""
	if err == nil {
		raw, _, _ = unstructured.NestedString(defaults.Object, "data", "defaults.json")
	}
	digest := sha256.Sum256([]byte(config + "\x00" + raw))
	return enrollment.GetAnnotations()["ai.aenix.io/bootstrap-state"] == "Ready" && enrollment.GetAnnotations()["ai.aenix.io/bootstrap-observed-config"] == fmt.Sprintf("%x", digest), nil
}

func aiGatewaySpec(a *api.AISpec, tier api.AITierSpec) M {
	risk := tier.Models.MaxRiskClass
	if risk == "" {
		risk = "minimal"
	}
	logging := a.ContentLogging
	if logging == "" {
		logging = "off"
	}
	names := []any{}
	for _, name := range tier.Models.Allowed {
		names = append(names, name)
	}
	providers := []any{}
	// Legacy provider names grant only public-data routing, never a wider classification.
	for _, name := range a.ExternalProviders {
		providers = append(providers, M{"name": name, "maxDataClassification": "public"})
	}
	spec := M{"allowedModels": M{"names": names}, "modelRequirements": M{"requireApproved": tier.Models.RequireApproved, "requireSigned": tier.Models.RequireSigned, "maxRiskClass": risk}, "contentLogging": logging, "dedicatedGateway": a.DedicatedGateway, "externalProviders": providers}
	if a.Guardrails.Policy != "" {
		mode := a.Guardrails.FailMode
		if mode == "" {
			mode = "closed"
		}
		spec["guardrails"] = M{aiGuardrailPolicyField: a.Guardrails.Policy, "failMode": mode}
	}
	return spec
}

func aiGatewayEnforced(o *unstructured.Unstructured) bool {
	if o.GetDeletionTimestamp() != nil || o.GetGeneration() < 1 {
		return false
	}
	observed, _, _ := unstructured.NestedInt64(o.Object, "status", "observedGeneration")
	if observed != o.GetGeneration() {
		return false
	}
	conditions, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range conditions {
		c, ok := raw.(map[string]any)
		if ok && c["type"] == "Enforced" {
			return c["status"] == string(metav1.ConditionTrue) && c["observedGeneration"] == o.GetGeneration()
		}
	}
	return false
}
