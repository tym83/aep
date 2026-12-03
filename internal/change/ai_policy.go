package change

import (
	"fmt"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
)

// Policy changes and temporary content access share a normal, human approval
// envelope. Each handler validates its resource or authorization contract.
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

// NormalizeContentApprovals records the effective pair consumed by cozyai's
// ChangeRequests authorizer. Keep group membership evidence while assigning
// distinct roles even when either human belongs to both eligible groups.
func NormalizeContentApprovals(cr *api.ChangeRequest) {
	if cr.Spec.Operation != api.OperationContentLogAccess {
		return
	}
	for i := range cr.Status.Approvals {
		a := &cr.Status.Approvals[i]
		groups := make([]string, 0, len(a.Groups))
		for _, group := range a.Groups {
			groups = append(groups, NormalizeGroup(group))
		}
		a.Groups = groups
	}
	eligible := func(a api.ChangeApproval, group string) bool {
		return a.Decision == DecisionApprove && a.User != cr.Spec.Requester && !IsServiceAccount(a.User) && a.Source != "system" && (a.Source != ApprovalSourceVCS || IsVCSSourced(cr.Spec)) && HasGroup(a.Groups, group)
	}
	for i, auditor := range cr.Status.Approvals {
		if !eligible(auditor, "aep-"+cr.Spec.Organization+"-auditor") {
			continue
		}
		for j, security := range cr.Status.Approvals {
			if auditor.User == security.User || !eligible(security, GroupSecurity) {
				continue
			}
			// Only the selected pair carries an effective role. Additional approvals
			// retain their identity, groups, decision, time and evidence unchanged.
			for k := range cr.Status.Approvals {
				if cr.Status.Approvals[k].Decision == DecisionApprove {
					cr.Status.Approvals[k].Role = ""
				}
			}
			cr.Status.Approvals[i].Role = RoleAuditor
			cr.Status.Approvals[j].Role = RoleSecurity
			return
		}
	}
}
