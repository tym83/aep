package change

import (
	"encoding/json"
	"fmt"
	api "github.com/tym83/aep/api/v1alpha1"
	"strings"
	"testing"
)

func TestAIPolicyApprovalEnvelope(t *testing.T) {
	for _, op := range []api.ChangeOperation{api.OperationGuardrailChange, api.OperationContentLogAccess} {
		t.Run(string(op), func(t *testing.T) {
			s := modelApprovalRequest().Spec
			s.Operation = op
			s.Desired = contentAccessRequest(testNow).Spec.Desired
			s.Window = contentAccessRequest(testNow).Spec.Window
			if op == api.OperationGuardrailChange {
				s.Desired = guardrailRequest().Spec.Desired
			}
			for _, tier := range []string{"prod", "nonprod"} {
				s.Target.Environment = tier
				if op == api.OperationContentLogAccess {
					d, _ := DesiredMap(s)
					d["namespace"] = "tenant-acme-" + tier
					s.Desired.Raw, _ = json.Marshal(d)
				}
				if op == api.OperationGuardrailChange {
					d, _ := DesiredMap(s)
					d["policy"].(map[string]any)["tier"] = tier
					s.Desired.Raw, _ = json.Marshal(d)
				}
				if err := ValidateSpec(s, testNow); err != nil {
					t.Fatal(err)
				}
			}
			for _, model := range []api.ChangeModel{api.ModelStandard, api.ModelEmergency} {
				s.Model = model
				if ValidateSpec(s, testNow) == nil {
					t.Fatal("accepted non-normal model")
				}
			}
			s.Model = api.ModelNormal
			s.Target.Environment = "other"
			if ValidateSpec(s, testNow) == nil {
				t.Fatal("accepted unknown tier")
			}
			s.Target.Environment = "prod"
			if !Implemented(op) {
				t.Fatal("policy operation not implemented")
			}
			security := approval("security", []string{GroupSecurity}, DecisionApprove, testNow)
			auditor := approval("auditor", []string{"aep-acme-auditor"}, DecisionApprove, testNow)
			valid := []api.ChangeApproval{security}
			if op == api.OperationContentLogAccess {
				valid = append(valid, auditor)
			}
			if phase, _, _ := EvaluateApprovals(s, valid); phase != api.PhaseApproved {
				t.Fatal(phase)
			}
			for _, user := range []string{s.Requester, "service-account-reviewer", "system:serviceaccount:ns:reviewer", ""} {
				bad := security
				bad.User = user
				if phase, _, _ := EvaluateApprovals(s, []api.ChangeApproval{bad, auditor}); phase != api.PhasePending {
					t.Fatalf("accepted %q", user)
				}
			}
			for _, source := range []string{"system", ApprovalSourceVCS} {
				bad := security
				bad.Source = source
				bad.Role = RoleStandard
				if phase, _, _ := EvaluateApprovals(s, []api.ChangeApproval{bad, auditor}); phase != api.PhasePending {
					t.Fatalf("accepted %s", source)
				}
			}
			rejected := security
			rejected.Decision = DecisionReject
			if phase, _, _ := EvaluateApprovals(s, []api.ChangeApproval{rejected, auditor}); phase != api.PhaseRejected {
				t.Fatal(phase)
			}
			if op == api.OperationContentLogAccess {
				both := security
				both.Groups = append(both.Groups, "aep-acme-auditor")
				if phase, _, _ := EvaluateApprovals(s, []api.ChangeApproval{both, both}); phase != api.PhasePending {
					t.Fatal("one human satisfied four eyes")
				}
				foreign := auditor
				foreign.Groups = []string{"aep-other-auditor"}
				if phase, _, _ := EvaluateApprovals(s, []api.ChangeApproval{security, foreign}); phase != api.PhasePending {
					t.Fatal("accepted foreign auditor")
				}
				if role, ok := EligibleRole(s, auditor.Groups); !ok || role != RoleAuditor {
					t.Fatal(role, ok)
				}
			}
		})
	}
}

func TestNormalizeContentApprovals(t *testing.T) {
	both := []string{"/aep-acme-auditor", "/teams/aep-security"}
	for _, groups := range [][][]string{
		{both, both}, {both, {"/aep-acme-auditor"}}, {{"/aep-security"}, both},
		{{"/aep-acme-auditor"}, {"/aep-security"}, both},
	} {
		cr := contentAccessRequest(testNow)
		cr.Status.Approvals = nil
		for i, g := range groups {
			cr.Status.Approvals = append(cr.Status.Approvals, approval(fmt.Sprint("human-", i), g, DecisionApprove, testNow))
		}
		NormalizeContentApprovals(cr)
		roles := map[string]string{}
		for _, a := range cr.Status.Approvals {
			if a.Role != "" {
				roles[a.Role] = a.User
			}
			for _, g := range a.Groups {
				if strings.Contains(g, "/") {
					t.Fatal("noncanonical group", g)
				}
			}
		}
		if roles[RoleAuditor] == "" || roles[RoleSecurity] == "" || roles[RoleAuditor] == roles[RoleSecurity] {
			t.Fatal(roles)
		}
		first, _ := json.Marshal(cr.Status.Approvals)
		NormalizeContentApprovals(cr)
		second, _ := json.Marshal(cr.Status.Approvals)
		if string(first) != string(second) {
			t.Fatal("normalization is not stable")
		}
	}
	cr := contentAccessRequest(testNow)
	cr.Status.Approvals = []api.ChangeApproval{approval("same", both, DecisionApprove, testNow), approval("same", both, DecisionApprove, testNow)}
	NormalizeContentApprovals(cr)
	if phase, _, _ := EvaluateApprovals(cr.Spec, cr.Status.Approvals); phase != api.PhasePending {
		t.Fatal("one human granted access")
	}
}
