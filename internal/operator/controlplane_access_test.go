package operator

import (
	"slices"
	"testing"
)

func grants(rules []any, resource, verb string) bool {
	for _, r := range rules {
		m := r.(M)
		if slices.Contains(m["resources"].([]any), any(resource)) && slices.Contains(m["verbs"].([]any), any(verb)) {
			return true
		}
	}
	return false
}

// The shared cluster wait lists nodes and kube-system Secrets through the
// control plane identity, before any other step runs.
func TestControlPlaneContractCoversClusterWait(t *testing.T) {
	if !grants(controlPlaneOperatorRules(), "nodes", "list") {
		t.Fatal("control plane identity cannot list nodes")
	}
	if !grants(controlPlaneTokenRules(), "secrets", "list") {
		t.Fatal("control plane identity cannot list kube-system Secrets")
	}
}

// The identity renews its own token before expiry; without this right the
// renewal is refused and the control plane stops after one day.
func TestControlPlaneContractCoversTokenRenewal(t *testing.T) {
	for _, r := range controlPlaneTokenRules() {
		m := r.(M)
		if slices.Contains(m["resources"].([]any), any("serviceaccounts/token")) && slices.Contains(m["verbs"].([]any), any("create")) {
			if names, _ := m["resourceNames"].([]any); len(names) != 1 || names[0] != controlPlaneOperatorAccount {
				t.Fatalf("token renewal must be limited to %s: %v", controlPlaneOperatorAccount, names)
			}
			return
		}
	}
	t.Fatal("control plane identity cannot renew its token")
}
