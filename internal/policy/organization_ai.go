package policy

import (
	"errors"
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
func ValidateOrganizationAI(o *api.Organization) error {
	a := o.Spec.AI
	if a == nil {
		return nil
	}
	tiers := []string{"nonprod", "prod"}
	if o.Spec.Profile == "small" {
		tiers = tiers[:1]
	}
	quotas, _, err := OrganizationQuotaAllocation(o.Spec.Quotas, len(tiers))
	if err != nil {
		return err
	}
	if !slices.Contains([]string{"", "off", "hashed", "encrypted-full"}, a.ContentLogging) {
		return fmt.Errorf("ai.contentLogging must be off, hashed or encrypted-full")
	}
	if !slices.Contains([]string{"", "closed", "open"}, a.Guardrails.FailMode) {
		return fmt.Errorf("ai.guardrails.failMode must be closed or open")
	}
	if a.ContentLogging != "" && a.ContentLogging != "off" && a.Guardrails.Policy == "" {
		return errors.New("ai.contentLogging requires a named guardrails policy")
	}
	if a.Guardrails.Policy != "" && len(validation.IsDNS1123Subdomain(a.Guardrails.Policy)) != 0 {
		return errors.New("ai.guardrails.policy must be a Kubernetes name")
	}
	if len(a.ExternalProviders) > 32 {
		return errors.New("ai.externalProviders supports at most 32 names")
	}
	seen := map[string]bool{}
	for _, name := range a.ExternalProviders {
		if name == "" || len(name) > 253 || seen[name] {
			return errors.New("ai.externalProviders requires unique nonempty names of at most 253 characters")
		}
		seen[name] = true
	}
	for _, tier := range slices.Sorted(maps.Keys(a.Tiers)) {
		t := a.Tiers[tier]
		if len(t.Models.Allowed) > 256 {
			return fmt.Errorf("AI tier %s supports at most 256 model names", tier)
		}
		seenModels := map[string]bool{}
		for _, name := range t.Models.Allowed {
			if len(validation.IsDNS1123Subdomain(name)) != 0 || seenModels[name] {
				return fmt.Errorf("AI tier %s requires unique Kubernetes model names", tier)
			}
			seenModels[name] = true
		}
		if len(t.GPU) > 16 {
			return fmt.Errorf("AI tier %s has %d GPU classes; bootstrap supports at most 16", tier, len(t.GPU))
		}
		i := slices.Index(tiers, tier)
		if i < 0 {
			return fmt.Errorf("ai tier %s is not provisioned by profile %s", tier, o.Spec.Profile)
		}
		if !aiAmount.MatchString(t.TokensMonthly) {
			return fmt.Errorf("ai tier %s tokensMonthly must be a nonnegative decimal amount", tier)
		}
		if !slices.Contains([]string{"", "minimal", "limited", "high"}, t.Models.MaxRiskClass) {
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

func OrganizationQuotaAllocation(q api.Quotas, count int) ([]api.Quotas, api.Quotas, error) {
	if count < 1 {
		return nil, nil, fmt.Errorf("positive tier count required")
	}
	out := make([]api.Quotas, count)
	for i := range out {
		out[i] = api.Quotas{}
	}
	parent := api.Quotas{}
	for _, key := range []string{"cpu", "memory"} {
		if q[key] == "" {
			return nil, nil, fmt.Errorf("quota %s required", key)
		}
	}
	for k, v := range q {
		if !slices.Contains([]string{"cpu", "memory", "storage", "gpu"}, k) {
			return nil, nil, fmt.Errorf("unknown quota %s", k)
		}
		n, err := resource.ParseQuantity(v)
		if err != nil || n.Sign() < 0 {
			return nil, nil, fmt.Errorf("invalid quota %s", k)
		}
		scale := int64(1)
		if k == "cpu" {
			scale = 1000
		}
		total := n.Value()
		if scale == 1000 {
			total = n.MilliValue()
		}
		sum := resource.NewQuantity(0, resource.DecimalSI)
		for i := range out {
			value := total / int64(count)
			if i == 0 {
				value += total % int64(count)
			}
			part := resource.NewQuantity(value, n.Format)
			if scale == 1000 {
				part = resource.NewMilliQuantity(value, n.Format)
			}
			if k == "cpu" {
				part.Add(resource.MustParse("20"))
			}
			if k == "memory" {
				part.Add(resource.MustParse("8Gi"))
			}
			out[i][k] = part.String()
			sum.Add(*part)
		}
		parent[k] = sum.String()
	}
	return out, parent, nil
}
