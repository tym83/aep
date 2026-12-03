package policy

import (
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const LLMKind = "LLM"

// AIConfig is derived from the organization's tier policy, never from a claim.
type AIConfig struct {
	GatewayURL    string   `json:"gatewayURL"`
	AllowedModels []string `json:"allowedModels,omitempty"`
	TokensMonthly string   `json:"tokensMonthly"`
}

var amountPattern = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,9})?$`)
var LLMParameters = []string{"model", "budgetMonthly", "aisystem"}

func (a *AIConfig) Validate() error {
	if a == nil {
		return fmt.Errorf("AI is not configured for this tier")
	}
	u, err := url.Parse(a.GatewayURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("AI gatewayURL must be an HTTPS URL without credentials, query or fragment")
	}
	if !amountPattern.MatchString(a.TokensMonthly) {
		return fmt.Errorf("AI tokensMonthly must be a nonnegative decimal")
	}
	return nil
}

func validateLLM(out map[string]any, a *AIConfig) (map[string]any, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	model, ok := out["model"].(string)
	if !ok || model == "" || len(model) > 253 || strings.TrimSpace(model) != model {
		return nil, fmt.Errorf("model must be a nonempty gateway model name")
	}
	if len(a.AllowedModels) > 0 && !slices.Contains(a.AllowedModels, model) {
		return nil, fmt.Errorf("model %q is not allowed by the tier policy", model)
	}
	budget, ok := out["budgetMonthly"].(string)
	if !ok || !amountPattern.MatchString(budget) {
		return nil, fmt.Errorf("budgetMonthly must be a nonnegative decimal")
	}
	requested, _ := new(big.Rat).SetString(budget)
	available, _ := new(big.Rat).SetString(a.TokensMonthly)
	if requested.Cmp(available) > 0 {
		return nil, fmt.Errorf("key budget requested %s exceeds tier budget available %s", budget, a.TokensMonthly)
	}
	if v, exists := out["aisystem"]; exists {
		s, ok := v.(string)
		if !ok || len(s) > 253 || (s != "" && !regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`).MatchString(s)) {
			return nil, fmt.Errorf("invalid aisystem name")
		}
	}
	return out, nil
}

// AIBudgetCeiling limits pre-approved budget changes for one organization tier.
type AIBudgetCeiling struct {
	GPU           map[string]int64 `json:"gpu,omitempty"`
	TokensMonthly string           `json:"tokensMonthly,omitempty"`
}

func ValidAIAmount(s string) bool { return amountPattern.MatchString(s) }
