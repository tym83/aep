package operator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"maps"
	"slices"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/cost"
)

const AICondition = "AIReady"
const aiAPI = "ai.aenix.io/v1alpha1"

// ai delivers the supported cozyai budget contract. GPUClass is a shared
// hardware catalog, not a per-tenant budget. Until cozyai exposes a consumer
// for the remaining organization policy, keep readiness pending rather than
// claim that storing the desired settings enforces them.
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
	var bootstrapPending []string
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
		// Store a versioned desired-state snapshot, without presenting this as a
		// gateway resource. No credentials or runtime state belong in this object.
		desired := struct {
			Version      string      `json:"version"`
			Organization string      `json:"organization"`
			Tier         string      `json:"tier"`
			Policy       *api.AISpec `json:"policy"`
		}{"aep.ai/v1", s.o.Name, tier, s.o.Spec.AI.DeepCopy()}
		desired.Policy.Tiers = map[string]api.AITierSpec{tier: policy}
		data, err := json.Marshal(desired)
		if err != nil {
			return err
		}
		settings := obj("v1", "ConfigMap", ns, "aep-ai-desired", nil)
		settings.Object["data"] = M{"policy.json": string(data)}
		settings.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops"})
		if err := s.r.Management.apply(ctx, s.o, "configmaps", settings); err != nil {
			return fmt.Errorf("AI tier %s desired settings: %w", tier, err)
		}
	}
	if len(bootstrapPending) > 0 {
		return pending("Waiting for cozyai GPU bootstrap in tiers %v; gateway organization-policy integration is not available", bootstrapPending)
	}
	return pending("GPU bootstrap and token budgets delivered; gateway organization-policy integration is not available")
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
