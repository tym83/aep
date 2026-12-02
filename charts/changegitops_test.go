package charts

import (
	"strings"
	"testing"
)

const (
	changeGitOps = "system:serviceaccount:default:test-gitops"
	changeAPI    = "system:serviceaccount:default:test-api"
	changeCtrl   = "system:serviceaccount:default:test-controller"
)

var changeValues = []string{"oidc.issuer=https://id.invalid", "oidc.audience=aep", "openchoreo.apiUrl=https://oc.invalid", "openchoreo.tokenUrl=https://id.invalid/token"}

func changeRequest(vcs bool, phase string, approvals ...map[string]any) map[string]any {
	spec := map[string]any{"organization": "acme", "operation": "promote", "requester": "alice"}
	if vcs {
		spec["source"] = map[string]any{"kind": "VCS", "provider": "gitlab", "url": "https://git.example.org/mr/7", "commit": strings.Repeat("a", 40)}
	}
	list := []any{}
	for _, a := range approvals {
		list = append(list, a)
	}
	status := map[string]any{"approvals": list}
	if phase != "" {
		status["phase"] = phase
	}
	return map[string]any{"metadata": map[string]any{"name": "chg"}, "spec": spec, "status": status}
}

func decision(user, source string) map[string]any {
	return map[string]any{"user": user, "role": "approver", "decision": "approve", "source": source}
}

func TestChangeRequestVCSSourceAdmission(t *testing.T) {
	out, err := render(t, "aep-change", append(changeValues, "gitops.enabled=true", "gitops.keycloak.url=https://id.invalid", "gitops.keycloak.realm=aep", "gitops.keycloak.clientSecret=kc")...)
	if err != nil {
		t.Fatal(out, err)
	}
	objs := renderedObjects(t, out)
	policy := find(objs, "ValidatingAdmissionPolicy", "default-test-vcs-source")
	if policy == nil || find(objs, "ValidatingAdmissionPolicyBinding", "default-test-vcs-source") == nil {
		t.Fatal("VCS source admission not rendered")
	}
	if find(objs, "ClusterRole", "default-test-org-gitops") == nil || find(objs, "Deployment", "test-gitops") == nil {
		t.Fatal("GitOps source not rendered")
	}
	bob, bobPortal := decision("bob", "vcs"), decision("bob", "portal")
	carol := decision("carol", "portal")
	for _, tc := range []struct {
		name, user, op string
		obj, old       map[string]any
		allowed        bool
	}{
		{"GitOps source creates a VCS change", changeGitOps, "CREATE", changeRequest(true, ""), nil, true},
		{"change API cannot create a VCS change", changeAPI, "CREATE", changeRequest(true, ""), nil, false},
		{"administrator cannot forge a VCS change", "kubernetes-admin", "CREATE", changeRequest(true, ""), nil, false},
		{"GitOps source cannot create a portal change", changeGitOps, "CREATE", changeRequest(false, ""), nil, false},
		{"change API creates a portal change", changeAPI, "CREATE", changeRequest(false, ""), nil, true},
		{"GitOps source records a merge request approval", changeGitOps, "UPDATE", changeRequest(true, "Pending", bob), changeRequest(true, "Pending"), true},
		{"change API cannot record a merge request approval", changeAPI, "UPDATE", changeRequest(true, "Pending", bob), changeRequest(true, "Pending"), false},
		{"controller cannot record a merge request approval", changeCtrl, "UPDATE", changeRequest(true, "Pending", bob), changeRequest(true, "Pending"), false},
		{"controller cannot drop a merge request approval", changeCtrl, "UPDATE", changeRequest(true, "Approved"), changeRequest(true, "Pending", bob), false},
		{"controller advances a VCS change", changeCtrl, "UPDATE", changeRequest(true, "Approved", bob), changeRequest(true, "Pending", bob), true},
		{"portal decision on a VCS change", changeAPI, "UPDATE", changeRequest(true, "Pending", bob, carol), changeRequest(true, "Pending", bob), true},
		{"GitOps source cannot record a portal decision", changeGitOps, "UPDATE", changeRequest(true, "Pending", bobPortal), changeRequest(true, "Pending"), false},
		{"GitOps source cannot change the phase", changeGitOps, "UPDATE", changeRequest(true, "Approved", bob), changeRequest(true, "Pending"), false},
		{"GitOps source cannot touch a portal change", changeGitOps, "UPDATE", changeRequest(false, "Pending"), changeRequest(false, "Pending"), false},
		{"nobody adds a vcs approval to a portal change", changeAPI, "UPDATE", changeRequest(false, "Pending", bob), changeRequest(false, "Pending"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, allowed := policyDecision(t, policy, tc.user, tc.op, tc.obj, tc.old); allowed != tc.allowed {
				t.Fatalf("allowed = %v, want %v", allowed, tc.allowed)
			}
		})
	}

	// Without the GitOps source the policy still keeps everyone from
	// writing VCS changes, and nothing of the source is rendered.
	out, err = render(t, "aep-change", changeValues...)
	if err != nil {
		t.Fatal(out, err)
	}
	objs = renderedObjects(t, out)
	if find(objs, "ValidatingAdmissionPolicy", "default-test-vcs-source") == nil || find(objs, "Deployment", "test-gitops") != nil || find(objs, "ClusterRole", "default-test-org-gitops") != nil {
		t.Fatal("policy missing or GitOps source rendered while disabled")
	}
}
