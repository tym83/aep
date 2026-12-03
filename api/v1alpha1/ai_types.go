package v1alpha1

import "maps"

// AISpec declares organization AI policy. All derived configuration is GitOps managed.
type AISpec struct {
	Tiers             map[string]AITierSpec `json:"tiers"`
	ExternalProviders []string              `json:"externalProviders,omitempty"`
	Guardrails        AIGuardrails          `json:"guardrails,omitempty"`
	ContentLogging    string                `json:"contentLogging,omitempty"`
	DedicatedGateway  bool                  `json:"dedicatedGateway,omitempty"`
}

type AITierSpec struct {
	GPU           map[string]int64 `json:"gpu,omitempty"`
	TokensMonthly string           `json:"tokensMonthly"`
	Models        AIModels         `json:"models,omitempty"`
}

type AIModels struct {
	Allowed         []string `json:"allowed,omitempty"`
	RequireApproved bool     `json:"requireApproved,omitempty"`
	RequireSigned   bool     `json:"requireSigned,omitempty"`
	MaxRiskClass    string   `json:"maxRiskClass,omitempty"`
}

type AIGuardrails struct {
	Policy   string `json:"policy,omitempty"`
	FailMode string `json:"failMode,omitempty"`
}

func (in *AISpec) DeepCopy() *AISpec {
	if in == nil {
		return nil
	}
	out := *in
	out.ExternalProviders = append([]string(nil), in.ExternalProviders...)
	out.Tiers = make(map[string]AITierSpec, len(in.Tiers))
	for name, tier := range in.Tiers {
		tier.GPU = maps.Clone(tier.GPU)
		tier.Models.Allowed = append([]string(nil), tier.Models.Allowed...)
		out.Tiers[name] = tier
	}
	return &out
}
