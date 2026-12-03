package policy

import (
	"fmt"
	"math"
)

// AIPromotionPolicy is a per-organization policy-config entry. Defaults allow
// no safety failures and no regression. The quality metric is higher-is-better.
type AIPromotionPolicy struct {
	MaxFailureRate       float64 `json:"maxFailureRate"`
	MaxRegressionPercent float64 `json:"maxRegressionPercent"`
	Metric               string  `json:"metric,omitempty"`
}

func (p AIPromotionPolicy) Validate() error {
	if math.IsNaN(p.MaxFailureRate) || math.IsInf(p.MaxFailureRate, 0) || p.MaxFailureRate < 0 || p.MaxFailureRate > 1 || math.IsNaN(p.MaxRegressionPercent) || math.IsInf(p.MaxRegressionPercent, 0) || p.MaxRegressionPercent < 0 || p.MaxRegressionPercent > 100 {
		return fmt.Errorf("AI promotion thresholds must be finite: failure rate 0..1, regression 0..100")
	}
	return nil
}
