package change

import (
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

func vcsSource() *api.ChangeSource {
	return &api.ChangeSource{Kind: SourceVCS, Provider: "gitlab", URL: "https://git.example.org/acme/openchoreo/-/merge_requests/7", Commit: testCommit}
}

func TestValidateSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*api.ChangeSource)
		want   string
	}{
		{"valid", func(*api.ChangeSource) {}, ""},
		{"unknown kind", func(s *api.ChangeSource) { s.Kind = "Portal" }, "source.kind"},
		{"unknown provider", func(s *api.ChangeSource) { s.Provider = "gitea" }, "source.provider"},
		{"plain http", func(s *api.ChangeSource) { s.URL = "http://git.example.org/mr/7" }, "source.url"},
		{"credentials in URL", func(s *api.ChangeSource) { s.URL = "https://user:pw@git.example.org/mr/7" }, "source.url"},
		{"short commit", func(s *api.ChangeSource) { s.Commit = "0123456" }, "source.commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := promoteSpec(api.ModelNormal, "api-1.0.0")
			s.Source = vcsSource()
			tc.mutate(s.Source)
			e := ValidateSpec(s, testNow)
			if (tc.want == "") != (e == nil) || (e != nil && !strings.Contains(e.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", e, tc.want)
			}
		})
	}
}

func TestVCSApprovalCountsOnlyForVCSChanges(t *testing.T) {
	vcs := approval("bob", []string{"aep-acme-approver"}, DecisionApprove, testNow)
	vcs.Source = ApprovalSourceVCS
	portal := promoteSpec(api.ModelNormal, "api-1.0.0")
	if phase, _, _ := EvaluateApprovals(portal, []api.ChangeApproval{vcs}); phase != api.PhasePending {
		t.Fatalf("a VCS approval approved a portal change: %s", phase)
	}
	fromGit := portal
	fromGit.Source = vcsSource()
	if phase, _, _ := EvaluateApprovals(fromGit, []api.ChangeApproval{vcs}); phase != api.PhaseApproved {
		t.Fatalf("a VCS approval did not approve its own change: %s", phase)
	}
	self := vcs
	self.User = fromGit.Requester
	if phase, _, _ := EvaluateApprovals(fromGit, []api.ChangeApproval{self}); phase != api.PhasePending {
		t.Fatalf("the merge request author approved their own change: %s", phase)
	}
}
