package operator

import (
	"context"
	"encoding/json"
	"fmt"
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
	for _, tier := range Tiers(s.o) {
		policy, enabled := s.o.Spec.AI.Tiers[tier]
		if !enabled {
			continue
		}
		ns := TenantNamespace(s.o.Name, tier)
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
	return pending("Token budgets delivered; cozyai GPU budget and gateway organization-policy integration is not available")
}

func (s *session) aiMessage() string {
	if s.o.Spec.AI == nil {
		return "AI is not configured"
	}
	return "AI policy reconciled"
}
