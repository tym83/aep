package operator

import (
	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
)

// ValidateAI uses the same quota allocation as approved budget changes.
func ValidateAI(o *api.Organization) error { return policy.ValidateOrganizationAI(o) }
