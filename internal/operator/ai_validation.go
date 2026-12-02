package operator

import (
	"fmt"
	"maps"
	"regexp"
	"slices"

	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

var aiAmount = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,9})?$`)

// ValidateAI shares the tenant quota allocation, including the nonprod remainder.
func ValidateAI(o *api.Organization) error {
	a := o.Spec.AI
	if a == nil {
		return nil
	}
	tiers := Tiers(o)
	quotas, _, err := QuotaAllocation(o.Spec.Quotas, len(tiers))
	if err != nil {
		return err
	}
	if !slices.Contains([]string{"", "off", "hashed", "encrypted-full"}, a.ContentLogging) {
		return fmt.Errorf("ai.contentLogging must be off, hashed or encrypted-full")
	}
	if !slices.Contains([]string{"", "closed", "open"}, a.Guardrails.FailMode) {
		return fmt.Errorf("ai.guardrails.failMode must be closed or open")
	}
	for _, tier := range slices.Sorted(maps.Keys(a.Tiers)) {
		t := a.Tiers[tier]
		i := slices.Index(tiers, tier)
		if i < 0 {
			return fmt.Errorf("ai tier %s is not provisioned by profile %s", tier, o.Spec.Profile)
		}
		if !aiAmount.MatchString(t.TokensMonthly) {
			return fmt.Errorf("ai tier %s tokensMonthly must be a nonnegative decimal amount", tier)
		}
		if !slices.Contains([]string{"", "minimal", "limited", "high", "unacceptable"}, t.Models.MaxRiskClass) {
			return fmt.Errorf("ai tier %s has invalid maxRiskClass", tier)
		}
		available := int64(0)
		if v := quotas[i]["gpu"]; v != "" {
			q := resource.MustParse(v)
			available = q.Value()
		}
		remaining := available
		for _, class := range slices.Sorted(maps.Keys(t.GPU)) {
			requested := t.GPU[class]
			if len(validation.IsDNS1123Label(class)) != 0 || requested < 0 {
				return fmt.Errorf("ai tier %s class %s: requested %d, available %d; invalid GPU budget", tier, class, requested, remaining)
			}
			if requested > remaining {
				return fmt.Errorf("ai tier %s class %s: requested %d, available %d (tier quota %d)", tier, class, requested, remaining, available)
			}
			remaining -= requested
		}
	}
	return nil
}
