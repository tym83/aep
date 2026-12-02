package changegitops

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

const (
	baseSHA   = "1111111111111111111111111111111111111111"
	oldSHA    = "2222222222222222222222222222222222222222"
	headSHA   = "3333333333333333333333333333333333333333"
	mergeSHA  = "4444444444444444444444444444444444444444"
	readToken = "read-token-value"
	hookKey   = "webhook-secret-value"
)

// fakeDirectory maps VCS logins to identities.
type fakeDirectory map[string]Identity

func (d fakeDirectory) ByUsername(_ context.Context, name string) (Identity, error) {
	if name == "erin" {
		return Identity{}, ErrAmbiguous
	}
	id, ok := d[name]
	if !ok {
		return Identity{}, ErrUnmapped
	}
	return id, nil
}

func (d fakeDirectory) ByEmail(_ context.Context, email string) (Identity, error) {
	return d.ByUsername(context.Background(), strings.TrimSuffix(email, "@example.org"))
}

var directory = fakeDirectory{
	"alice": {Username: "alice", Groups: []string{"/aep-acme-developer"}},
	"bob":   {Username: "bob", Groups: []string{"/aep-acme-approver"}},
	"carol": {Username: "carol", Groups: []string{"/aep-acme-approver"}},
	"frank": {Username: "frank", Groups: []string{"/aep-acme-developer"}},
	"paul":  {Username: "paul", Groups: []string{"/aep-platform-team"}},
}

// fakeVCS serves the parts of the GitLab and GitHub APIs the source reads.
type fakeVCS struct {
	t        *testing.T
	provider string
	mu       sync.Mutex
	files    map[string]map[string]string // ref -> path -> content
	// GitLab: approvals with times; versions with the head push time.
	// versions, when set, replaces the default history: oldSHA an hour
	// before pushedAt, then headSHA at pushedAt.
	approvals []map[string]any
	pushedAt  time.Time
	versions  []map[string]any
	// GitHub: reviews.
	reviews  []map[string]any
	statuses []map[string]string
	requests int
}

func (f *fakeVCS) user(login string) map[string]any {
	ids := map[string]int{"alice": 1, "bob": 2, "carol": 3, "dave": 4, "erin": 5, "frank": 6, "paul": 7}
	if f.provider == "github" {
		return map[string]any{"id": ids[login], "login": login}
	}
	return map[string]any{"id": ids[login], "username": login}
}

func (f *fakeVCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.Header.Get("Authorization") != "Bearer "+readToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path := r.URL.EscapedPath()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	file := func(p, ref string) {
		content, ok := f.files[ref][p]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(content))
	}
	if f.provider == "gitlab" {
		const project = "/api/v4/projects/engineering%2Facme%2Fopenchoreo"
		mr := map[string]any{
			"iid": 7, "title": "Ship api 2", "web_url": "https://git.example.org/engineering/acme/openchoreo/-/merge_requests/7",
			"state": "merged", "target_branch": "main", "author": f.user("alice"), "sha": headSHA,
			"merge_commit_sha": mergeSHA, "merged_at": testNow.Add(-time.Minute), "diff_refs": map[string]any{"base_sha": baseSHA, "head_sha": headSHA},
		}
		switch {
		case path == project+"/merge_requests" && r.Method == http.MethodGet:
			reply([]any{mr})
		case path == project+"/merge_requests/7":
			reply(mr)
		case path == project+"/merge_requests/7/diffs":
			reply([]any{map[string]any{"old_path": "production/shop.yaml", "new_path": "production/shop.yaml"}, map[string]any{"old_path": "README.md", "new_path": "README.md"}})
		case path == project+"/merge_requests/7/versions":
			versions := f.versions
			if versions == nil {
				versions = []map[string]any{
					{"id": 2, "head_commit_sha": headSHA, "created_at": f.pushedAt},
					{"id": 1, "head_commit_sha": oldSHA, "created_at": f.pushedAt.Add(-time.Hour)},
				}
			}
			reply(versions)
		case path == project+"/merge_requests/7/approvals":
			reply(map[string]any{"approved_by": f.approvals})
		case strings.HasPrefix(path, project+"/repository/files/"):
			p, _ := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(path, project+"/repository/files/"), "/raw"))
			file(p, r.URL.Query().Get("ref"))
		case strings.HasPrefix(path, project+"/statuses/") && r.Method == http.MethodPost:
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.statuses = append(f.statuses, body)
			w.WriteHeader(http.StatusCreated)
		default:
			f.t.Errorf("unexpected GitLab request %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	const repo = "/api/v3/repos/acme/openchoreo"
	pr := map[string]any{
		"number": 7, "title": "Ship api 2", "html_url": "https://github.example.org/acme/openchoreo/pull/7", "user": f.user("alice"),
		"merged_at": testNow.Add(-time.Minute), "updated_at": testNow.Add(-time.Minute), "merge_commit_sha": mergeSHA,
		"head": map[string]any{"sha": headSHA}, "base": map[string]any{"sha": baseSHA, "ref": "main"},
	}
	switch {
	case path == repo+"/pulls" && r.Method == http.MethodGet:
		reply([]any{pr})
	case path == repo+"/pulls/7":
		reply(pr)
	case path == repo+"/pulls/7/files":
		reply([]any{map[string]any{"filename": "production/shop.yaml", "status": "modified"}})
	case path == repo+"/pulls/7/reviews":
		reply(f.reviews)
	case strings.HasPrefix(path, "/api/v3/users/"):
		login := strings.TrimPrefix(path, "/api/v3/users/")
		email := any(nil)
		if login == "alice" || login == "bob" {
			email = login + "@example.org"
		}
		reply(map[string]any{"login": login, "email": email})
	case strings.HasPrefix(path, repo+"/contents/"):
		p, _ := url.PathUnescape(strings.TrimPrefix(path, repo+"/contents/"))
		file(p, r.URL.Query().Get("ref"))
	case strings.HasPrefix(path, repo+"/statuses/") && r.Method == http.MethodPost:
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.statuses = append(f.statuses, body)
		w.WriteHeader(http.StatusCreated)
	default:
		f.t.Errorf("unexpected GitHub request %s %s", r.Method, path)
		w.WriteHeader(http.StatusNotFound)
	}
}

type harness struct {
	vcs    *fakeVCS
	client client.Client
	source *Source
	org    *api.Organization
}

func newHarness(t *testing.T, provider string) *harness {
	t.Helper()
	f := &fakeVCS{t: t, provider: provider, pushedAt: testNow.Add(-2 * time.Hour), files: map[string]map[string]string{
		baseSHA:  {"production/shop.yaml": string(release("api-1"))},
		headSHA:  {"production/shop.yaml": string(release("api-2"))},
		mergeSHA: {"production/shop.yaml": string(release("api-2"))},
	}}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	o := testOrg()
	o.Spec.VCS = &api.VCSSpec{Provider: provider, URL: srv.URL}
	if provider == "github" {
		o.Spec.VCS.Org = "acme"
	} else {
		o.Spec.VCS.GroupPath = "engineering/acme"
	}
	o.Spec.GitOps = &api.GitOpsSpec{Repository: "openchoreo"}
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	secret := func(name string, data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme", Name: name}, Data: data}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.ChangeRequest{}).WithObjects(o,
		secret(ReadSecretName, map[string][]byte{"token": []byte(readToken), "ca.crt": ca}),
		secret(FeedbackSecretName, map[string][]byte{"token": []byte(readToken)}),
		secret(WebhookSecretName, map[string][]byte{"secret": []byte(hookKey)}),
	).Build()
	s := &Source{Client: c, Directory: directory, Repositories: SecretRepositories(c, ""), Now: func() time.Time { return testNow }, Log: quiet}
	return &harness{vcs: f, client: c, source: s, org: o}
}

func (h *harness) approveGitLab(login string, at time.Time) {
	h.vcs.approvals = append(h.vcs.approvals, map[string]any{"user": h.vcs.user(login), "approved_at": at})
}

func (h *harness) review(login, state, sha string, at time.Time) {
	h.vcs.reviews = append(h.vcs.reviews, map[string]any{"user": h.vcs.user(login), "state": state, "commit_id": sha, "submitted_at": at})
}

func (h *harness) changes(t *testing.T) []api.ChangeRequest {
	t.Helper()
	var list api.ChangeRequestList
	if e := h.client.List(context.Background(), &list, client.InNamespace("tenant-acme")); e != nil {
		t.Fatal(e)
	}
	return list.Items
}

func approvers(cr api.ChangeRequest) []string {
	var out []string
	for _, a := range cr.Status.Approvals {
		out = append(out, a.User+"/"+a.Source+"/"+a.Role)
	}
	return out
}

func TestGitLabMergeRequestBecomesApprovedChange(t *testing.T) {
	h := newHarness(t, "gitlab")
	pushed := h.vcs.pushedAt
	h.approveGitLab("alice", pushed.Add(time.Minute)) // the author approving their own merge request
	h.approveGitLab("carol", pushed.Add(-time.Minute))
	h.approveGitLab("dave", pushed.Add(time.Minute))  // no identity provider user
	h.approveGitLab("erin", pushed.Add(time.Minute))  // ambiguous
	h.approveGitLab("frank", pushed.Add(time.Minute)) // not an approver
	h.approveGitLab("paul", pushed.Add(time.Minute))  // platform team does not approve application changes
	h.approveGitLab("bob", pushed.Add(2*time.Minute))
	h.vcs.approvals = append(h.vcs.approvals, map[string]any{"user": h.vcs.user("carol")}) // no approval time

	res, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7")
	if e != nil || len(res.Created) != 1 {
		t.Fatalf("result %+v: %v", res, e)
	}
	crs := h.changes(t)
	if len(crs) != 1 {
		t.Fatalf("%d changes", len(crs))
	}
	cr := crs[0]
	s := cr.Spec
	if s.Requester != "alice" || s.Operation != api.OperationPromote || string(s.Desired.Raw) != `{"releaseName":"api-2"}` ||
		s.Source == nil || s.Source.Kind != "VCS" || s.Source.Commit != mergeSHA || s.Source.Provider != "gitlab" ||
		!strings.Contains(s.Justification, "merge_requests/7") || cr.Name != ChangeName("acme", mergeSHA, "Component/shop/api/prod") {
		t.Fatalf("spec %+v source %+v name %s", s, s.Source, cr.Name)
	}
	if got := approvers(cr); len(got) != 1 || got[0] != "bob/vcs/approver" {
		t.Fatalf("approvals %v", got)
	}
	if phase, _, _ := change.EvaluateApprovals(cr.Spec, cr.Status.Approvals); phase != api.PhaseApproved {
		t.Fatalf("phase %s", phase)
	}
	if len(h.vcs.statuses) != 1 || h.vcs.statuses[0]["state"] != "pending" || !strings.Contains(h.vcs.statuses[0]["description"], cr.Name) {
		t.Fatalf("statuses %v", h.vcs.statuses)
	}
}

// TestGitLabApprovalCoversHead checks which approvals cover the merged head
// when GitLab writes a merge request version shortly after the push it
// records.
func TestGitLabApprovalCoversHead(t *testing.T) {
	at := testNow.Add(-2 * time.Hour)
	v := func(id int, sha string, created time.Time) map[string]any {
		return map[string]any{"id": id, "head_commit_sha": sha, "created_at": created}
	}
	for _, c := range []struct {
		name     string
		versions []map[string]any
		approved time.Time
		counts   bool
	}{
		{"single version, approved before GitLab wrote it", []map[string]any{v(1, headSHA, at)}, at.Add(-300 * time.Millisecond), true},
		{"single version, approved after it", []map[string]any{v(1, headSHA, at)}, at.Add(time.Second), true},
		{"old head approved before the new push", []map[string]any{v(2, headSHA, at), v(1, oldSHA, at.Add(-time.Hour))}, at.Add(-30 * time.Minute), false},
		{"approved while the new head's version was pending", []map[string]any{v(2, headSHA, at), v(1, oldSHA, at.Add(-time.Hour))}, at.Add(-300 * time.Millisecond), false},
		{"approved after the new head", []map[string]any{v(2, headSHA, at), v(1, oldSHA, at.Add(-time.Hour))}, at.Add(time.Second), true},
		{"head returned to after another head", []map[string]any{v(3, headSHA, at), v(1, headSHA, at.Add(-2*time.Hour)), v(2, oldSHA, at.Add(-time.Hour))}, at.Add(-90 * time.Minute), false},
		{"head returned to, approved after the return", []map[string]any{v(1, headSHA, at.Add(-2*time.Hour)), v(3, headSHA, at), v(2, oldSHA, at.Add(-time.Hour))}, at.Add(time.Second), true},
		{"head kept over two versions", []map[string]any{v(3, headSHA, at), v(2, headSHA, at.Add(-time.Hour)), v(1, oldSHA, at.Add(-2*time.Hour))}, at.Add(-30 * time.Minute), true},
		{"head kept, approved before it arrived", []map[string]any{v(3, headSHA, at), v(2, headSHA, at.Add(-time.Hour)), v(1, oldSHA, at.Add(-2*time.Hour))}, at.Add(-90 * time.Minute), false},
		{"latest version is another head", []map[string]any{v(1, headSHA, at.Add(-time.Hour)), v(2, oldSHA, at)}, at.Add(time.Second), false},
		{"tied creation times ordered by id", []map[string]any{v(2, headSHA, at), v(1, oldSHA, at)}, at.Add(-time.Second), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "gitlab")
			h.vcs.versions = c.versions
			h.approveGitLab("bob", c.approved)
			if _, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7"); e != nil {
				t.Fatal(e)
			}
			got := approvers(h.changes(t)[0])
			if c.counts != (len(got) == 1 && got[0] == "bob/vcs/approver") || len(got) > 1 {
				t.Fatalf("approvals %v, want counted %v", got, c.counts)
			}
		})
	}
}

func TestInsufficientApprovalsLeaveTheChangePending(t *testing.T) {
	h := newHarness(t, "gitlab")
	h.approveGitLab("carol", h.vcs.pushedAt.Add(-time.Minute)) // given before the last push
	if _, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7"); e != nil {
		t.Fatal(e)
	}
	crs := h.changes(t)
	if len(crs) != 1 || len(crs[0].Status.Approvals) != 0 {
		t.Fatalf("changes %+v", crs)
	}
	if phase, _, _ := change.EvaluateApprovals(crs[0].Spec, crs[0].Status.Approvals); phase != api.PhasePending {
		t.Fatalf("phase %s", phase)
	}
	if !strings.Contains(h.vcs.statuses[0]["description"], "portal or ITSM") {
		t.Fatalf("statuses %v", h.vcs.statuses)
	}
}

func TestWebhookReplayIsIdempotent(t *testing.T) {
	h := newHarness(t, "gitlab")
	h.approveGitLab("bob", h.vcs.pushedAt.Add(time.Minute))
	for i := 0; i < 3; i++ {
		// A new process has no memory of handled merges.
		s := &Source{Client: h.client, Directory: directory, Repositories: h.source.Repositories, Now: h.source.Now, Log: quiet}
		if _, e := s.ProcessMergeRequest(context.Background(), "acme", "7"); e != nil {
			t.Fatal(e)
		}
	}
	if err := h.source.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	crs := h.changes(t)
	if len(crs) != 1 || len(crs[0].Status.Approvals) != 1 {
		t.Fatalf("changes %d, approvals %v", len(crs), approvers(crs[0]))
	}
}

func TestLaterChangeWins(t *testing.T) {
	h := newHarness(t, "gitlab")
	later := &api.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme", Name: "chg-portal", CreationTimestamp: metav1.NewTime(testNow)},
		Spec:       api.ChangeRequestSpec{Organization: "acme", Operation: api.OperationRollback, Model: api.ModelNormal, Target: api.ChangeTarget{Kind: "Component", Project: "shop", Name: "api", Environment: "prod"}, Justification: "x", Requester: "frank"},
	}
	if e := h.client.Create(context.Background(), later); e != nil {
		t.Fatal(e)
	}
	// The fake client does not keep a creation time; set it like the API server.
	later.CreationTimestamp = metav1.NewTime(testNow)
	if e := h.client.Update(context.Background(), later); e != nil {
		t.Fatal(e)
	}
	res, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7")
	if e != nil || len(res.Created) != 0 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "later change") {
		t.Fatalf("result %+v: %v", res, e)
	}
}

func TestUnmappedAuthorCreatesNothing(t *testing.T) {
	h := newHarness(t, "gitlab")
	h.source.Directory = fakeDirectory{"bob": directory["bob"]}
	res, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7")
	if e != nil || res.Rejected == "" || len(h.changes(t)) != 0 {
		t.Fatalf("result %+v: %v", res, e)
	}
	if h.vcs.statuses[0]["state"] != "failed" {
		t.Fatalf("statuses %v", h.vcs.statuses)
	}
}

func TestEmailMapping(t *testing.T) {
	h := newHarness(t, "github")
	h.source.Mapping = MapEmail
	h.review("bob", "APPROVED", headSHA, testNow.Add(-time.Hour))
	h.review("carol", "APPROVED", headSHA, testNow.Add(-time.Hour)) // no public email
	res, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7")
	if e != nil || len(res.Created) != 1 {
		t.Fatalf("result %+v: %v", res, e)
	}
	if got := approvers(h.changes(t)[0]); len(got) != 1 || got[0] != "bob/vcs/approver" {
		t.Fatalf("approvals %v", got)
	}
}

func TestGitHubReviews(t *testing.T) {
	h := newHarness(t, "github")
	at := testNow.Add(-time.Hour)
	h.review("alice", "APPROVED", headSHA, at)          // the author
	h.review("carol", "APPROVED", oldSHA, at)           // a stale commit
	h.review("frank", "APPROVED", headSHA, at)          // not an approver
	h.review("paul", "COMMENTED", headSHA, at)          // not a decision
	h.review("bob", "APPROVED", headSHA, at)            // counts
	h.review("dave", "APPROVED", headSHA, at)           // no identity provider user
	h.review("carol", "CHANGES_REQUESTED", headSHA, at) // carol's latest decision
	res, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7")
	if e != nil || len(res.Created) != 1 {
		t.Fatalf("result %+v: %v", res, e)
	}
	cr := h.changes(t)[0]
	if got := approvers(cr); len(got) != 1 || got[0] != "bob/vcs/approver" || cr.Spec.Source.Provider != "github" {
		t.Fatalf("approvals %v", got)
	}
}

func TestGitHubReviewOnStaleHeadDoesNotCount(t *testing.T) {
	h := newHarness(t, "github")
	h.review("bob", "APPROVED", oldSHA, testNow.Add(-time.Hour))
	if _, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7"); e != nil {
		t.Fatal(e)
	}
	if cr := h.changes(t)[0]; len(cr.Status.Approvals) != 0 {
		t.Fatalf("approvals %v", approvers(cr))
	}
}

func TestWebhookAuthentication(t *testing.T) {
	for _, provider := range []string{"gitlab", "github"} {
		t.Run(provider, func(t *testing.T) {
			h := newHarness(t, provider)
			var got []string
			hook := &Webhook{Source: h.source, Process: func(org, id string) { got = append(got, org+"/"+id) }}
			body := []byte(`{"object_kind":"merge_request","object_attributes":{"iid":7,"action":"merge"}}`)
			if provider == "github" {
				body = []byte(`{"action":"closed","number":7,"pull_request":{"merged":true}}`)
			}
			send := func(org string, sign func(*http.Request)) int {
				r := httptest.NewRequest(http.MethodPost, WebhookPath+org, bytes.NewReader(body))
				r.Header.Set("X-GitHub-Event", "pull_request")
				sign(r)
				w := httptest.NewRecorder()
				hook.ServeHTTP(w, r)
				return w.Code
			}
			valid := func(r *http.Request) {
				r.Header.Set("X-Gitlab-Token", hookKey)
				mac := hmac.New(sha256.New, []byte(hookKey))
				mac.Write(body)
				r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			}
			forged := func(r *http.Request) {
				r.Header.Set("X-Gitlab-Token", "guess")
				mac := hmac.New(sha256.New, []byte("guess"))
				mac.Write(body)
				r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			}
			if code := send("acme", forged); code != http.StatusUnauthorized {
				t.Fatalf("forged webhook: %d", code)
			}
			if code := send("acme", func(*http.Request) {}); code != http.StatusUnauthorized {
				t.Fatalf("unsigned webhook: %d", code)
			}
			if code := send("other", valid); code != http.StatusNotFound {
				t.Fatalf("unknown organization: %d", code)
			}
			if len(got) != 0 {
				t.Fatalf("processed %v", got)
			}
			if code := send("acme", valid); code != http.StatusAccepted || len(got) != 1 || got[0] != "acme/7" {
				t.Fatalf("valid webhook: %d %v", code, got)
			}
		})
	}
}

func TestFinalPhaseIsReported(t *testing.T) {
	h := newHarness(t, "github")
	h.review("bob", "APPROVED", headSHA, testNow.Add(-time.Hour))
	if _, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7"); e != nil {
		t.Fatal(e)
	}
	cr := h.changes(t)[0]
	cr.Status.Phase = api.PhaseApplied
	if e := h.client.Status().Update(context.Background(), &cr); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 2; i++ {
		if e := h.source.ScanAll(context.Background()); e != nil {
			t.Fatal(e)
		}
	}
	var final []map[string]string
	for _, s := range h.vcs.statuses {
		if s["state"] == "success" {
			final = append(final, s)
		}
	}
	if len(final) != 1 || final[0]["context"] != "aep/production/Component/shop/api/prod" || !strings.Contains(final[0]["description"], "Applied") {
		t.Fatalf("statuses %v", h.vcs.statuses)
	}
}

func TestModelOnlyChangeIsLoggedWithoutFeedback(t *testing.T) {
	h := newHarness(t, "gitlab")
	if e := h.client.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme", Name: FeedbackSecretName}}); e != nil {
		t.Fatal(e)
	}
	standard := []byte(strings.Replace(string(release("api-1")), "releaseName: api-1", "releaseName: api-1\n  model: standard", 1))
	h.vcs.files[headSHA]["production/shop.yaml"] = string(standard)
	h.vcs.files[mergeSHA]["production/shop.yaml"] = string(standard)
	var buf bytes.Buffer
	h.source.Log = slog.New(slog.NewTextHandler(&buf, nil))
	res, e := h.source.ProcessMergeRequest(context.Background(), "acme", "7")
	if e != nil || len(res.Created) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("result %+v: %v", res, e)
	}
	out := buf.String()
	for _, want := range []string{"level=INFO", "production entry skipped", "organization=acme", "merge_requests/7", "entry=Component/shop/api/prod", "only the model or window changed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, readToken) || len(h.vcs.statuses) != 0 {
		t.Fatalf("log %s statuses %v", out, h.vcs.statuses)
	}
}
