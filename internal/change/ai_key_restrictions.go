package change

import (
	"encoding/json"
	"fmt"
	"math"
	"net/netip"

	api "github.com/tym83/aep/api/v1alpha1"
)

// Decode integers from the original JSON: DesiredMap uses float64, which
// cannot preserve the full int64 tokensPerMinute range of the cozyai API.
func aiKeyRestrictions(s api.ChangeRequestSpec) (map[string]any, error) {
	out := map[string]any{}
	var desired map[string]json.RawMessage
	if s.Desired == nil {
		return out, nil
	}
	if err := json.Unmarshal(s.Desired.Raw, &desired); err != nil {
		return nil, err
	}
	if raw, exists := desired["limits"]; exists {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("limits must be an object")
		}
		limits := map[string]any{}
		for name, raw := range fields {
			max := int64(math.MaxInt32)
			switch name {
			case "tokensPerMinute":
				max = math.MaxInt64
			case "requestsPerMinute", "maxConcurrency":
			default:
				return nil, fmt.Errorf("unknown APIKey limit %s", name)
			}
			var value int64
			if err := json.Unmarshal(raw, &value); err != nil || value < 1 || value > max {
				return nil, fmt.Errorf("limits.%s must be an integer between 1 and %d", name, max)
			}
			limits[name] = value
		}
		out["limits"] = limits
	}
	if raw, exists := desired["allowedCIDRs"]; exists {
		var cidrs []string
		if err := json.Unmarshal(raw, &cidrs); err != nil || cidrs == nil || len(cidrs) > 64 {
			return nil, fmt.Errorf("allowedCIDRs must be an array of at most 64 CIDR strings")
		}
		seen := map[netip.Prefix]bool{}
		values := make([]any, 0, len(cidrs))
		for _, cidr := range cidrs {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil {
				return nil, fmt.Errorf("invalid allowedCIDRs entry %q", cidr)
			}
			prefix = prefix.Masked()
			if seen[prefix] {
				return nil, fmt.Errorf("duplicate allowedCIDRs network %q", cidr)
			}
			seen[prefix] = true
			values = append(values, cidr)
		}
		out["allowedCIDRs"] = values
	}
	return out, nil
}
