package operator

import "testing"

func TestContractRevision(t *testing.T) {
	a, e := contractRevision("acme", false)
	if e != nil {
		t.Fatal(e)
	}
	again, _ := contractRevision("acme", false)
	other, _ := contractRevision("globex", false)
	if a == "" || a != again {
		t.Fatalf("revision must be stable, got %q and %q", a, again)
	}
	// The aep-system Role names the org's build Secret, so the contract differs per org.
	if a == other {
		t.Fatalf("revision must depend on the org-scoped rules")
	}
}

func TestRoleScopesGrantTierBuildSecret(t *testing.T) {
	var named bool
	for _, r := range roleScopes("acme")["aep-system"] {
		m := r.(M)
		names, _ := m["resourceNames"].([]any)
		for _, n := range names {
			if n == "vcs-acme-build" {
				named = true
			}
		}
	}
	if !named {
		t.Fatal("aep-system scope must grant access to vcs-acme-build")
	}
}
