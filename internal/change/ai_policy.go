package change

import (
	"fmt"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
)

// The approval envelope is defined independently of the upstream resource
// contract. These operations remain NotImplemented until a runtime consumer
// can enforce the reviewed policy or temporary content access grant.
func requireAIPolicyApproval(s api.ChangeRequestSpec, _ map[string]any, _ time.Time) error {
	if s.Model != api.ModelNormal {
		return fmt.Errorf("%s requires normal human approval", s.Operation)
	}
	if s.Target.Environment != "prod" && s.Target.Environment != "nonprod" {
		return fmt.Errorf("%s requires prod or nonprod environment", s.Operation)
	}
	return nil
}

func evaluateAIPolicyApprovals(s api.ChangeRequestSpec, approvals []api.ChangeApproval) (api.ChangePhase, string, string) {
	security, auditors := map[string]bool{}, map[string]bool{}
	for _, a := range approvals {
		if a.User == s.Requester || IsServiceAccount(a.User) || a.Source == "system" || (a.Source == ApprovalSourceVCS && !IsVCSSourced(s)) {
			continue
		}
		if _, ok := EligibleRole(s, a.Groups); !ok {
			continue
		}
		if a.Decision == DecisionReject {
			return api.PhaseRejected, "Rejected", "AI policy change rejected"
		}
		if a.Decision != DecisionApprove {
			continue
		}
		if HasGroup(a.Groups, GroupSecurity) {
			security[a.User] = true
		}
		if HasGroup(a.Groups, "aep-"+s.Organization+"-auditor") {
			auditors[a.User] = true
		}
	}
	for person := range security {
		if s.Operation == api.OperationGuardrailChange {
			return api.PhaseApproved, "Approved", "security approved guardrail change"
		}
		for auditor := range auditors {
			if person != auditor {
				return api.PhaseApproved, "Approved", "distinct organization auditor and security approved"
			}
		}
	}
	return api.PhasePending, "PendingApproval", "waiting for required human AI policy approvals"
}
