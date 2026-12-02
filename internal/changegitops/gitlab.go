package changegitops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type gitlab struct {
	*httpAPI
	repo string
}

func (g *gitlab) Name() string { return "gitlab" }

func (g *gitlab) project() string { return "/projects/" + url.PathEscape(g.repo) }

type gitlabUser struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

func (u gitlabUser) user() User { return User{ID: strconv.FormatInt(u.ID, 10), Login: u.Username} }

type gitlabMR struct {
	IID             int64      `json:"iid"`
	Title           string     `json:"title"`
	WebURL          string     `json:"web_url"`
	State           string     `json:"state"`
	TargetBranch    string     `json:"target_branch"`
	Author          gitlabUser `json:"author"`
	SHA             string     `json:"sha"`
	MergeCommitSHA  string     `json:"merge_commit_sha"`
	SquashCommitSHA string     `json:"squash_commit_sha"`
	MergedAt        *time.Time `json:"merged_at"`
	DiffRefs        struct {
		BaseSHA string `json:"base_sha"`
		HeadSHA string `json:"head_sha"`
	} `json:"diff_refs"`
}

func (m gitlabMR) mr() MergeRequest {
	out := MergeRequest{
		ID: strconv.FormatInt(m.IID, 10), URL: m.WebURL, Title: m.Title, Author: m.Author.user(),
		TargetBranch: m.TargetBranch, Merged: m.State == "merged", BaseSHA: m.DiffRefs.BaseSHA, HeadSHA: m.SHA,
	}
	if m.MergedAt != nil {
		out.MergedAt = *m.MergedAt
	}
	// A merge commit, a squash commit on a fast-forward merge, or the head
	// itself on a plain fast-forward merge.
	for _, sha := range []string{m.MergeCommitSHA, m.SquashCommitSHA, m.SHA} {
		if sha != "" {
			out.MergeSHA = sha
			break
		}
	}
	return out
}

func (g *gitlab) ListMerged(ctx context.Context, branch string, since time.Time) ([]MergeRequest, error) {
	var out []MergeRequest
	for page := 1; page <= maxPages; page++ {
		q := url.Values{"state": {"merged"}, "target_branch": {branch}, "updated_after": {since.UTC().Format(time.RFC3339)}, "order_by": {"updated_at"}, "sort": {"desc"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		var items []gitlabMR
		if _, e := g.getJSON(ctx, g.project()+"/merge_requests?"+q.Encode(), &items); e != nil {
			return nil, e
		}
		for _, m := range items {
			out = append(out, m.mr())
		}
		if len(items) < 100 {
			return out, nil
		}
	}
	return out, nil
}

func (g *gitlab) Get(ctx context.Context, id string) (MergeRequest, error) {
	if _, e := strconv.ParseUint(id, 10, 63); e != nil {
		return MergeRequest{}, fmt.Errorf("invalid merge request id")
	}
	var m gitlabMR
	if _, e := g.getJSON(ctx, g.project()+"/merge_requests/"+id, &m); e != nil {
		return MergeRequest{}, e
	}
	return m.mr(), nil
}

func (g *gitlab) ChangedFiles(ctx context.Context, mr MergeRequest) ([]FileChange, error) {
	var out []FileChange
	for page := 1; page <= maxPages; page++ {
		var diffs []struct {
			OldPath     string `json:"old_path"`
			NewPath     string `json:"new_path"`
			NewFile     bool   `json:"new_file"`
			DeletedFile bool   `json:"deleted_file"`
		}
		if _, e := g.getJSON(ctx, fmt.Sprintf("%s/merge_requests/%s/diffs?per_page=100&page=%d", g.project(), mr.ID, page), &diffs); e != nil {
			return nil, e
		}
		for _, d := range diffs {
			c := FileChange{OldPath: d.OldPath, NewPath: d.NewPath}
			if d.NewFile {
				c.OldPath = ""
			}
			if d.DeletedFile {
				c.NewPath = ""
			}
			out = append(out, c)
		}
		if len(diffs) < 100 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("merge request changes more files than the GitOps source reads")
}

func (g *gitlab) File(ctx context.Context, path, ref string) ([]byte, error) {
	data, _, e := g.do(ctx, http.MethodGet, g.project()+"/repository/files/"+url.PathEscape(path)+"/raw?ref="+url.QueryEscape(ref), "*/*", nil, maxFileSize)
	if errors.Is(e, errNotFound) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

// Approvers counts approvals given after the merged head was pushed. GitLab
// reports no commit per approval, so the time of the merge request version
// whose head is the merged head is the bound; an approval without a time
// (GitLab before approved_at was reported) does not count.
func (g *gitlab) Approvers(ctx context.Context, mr MergeRequest) ([]Approver, error) {
	var versions []struct {
		HeadCommitSHA string    `json:"head_commit_sha"`
		CreatedAt     time.Time `json:"created_at"`
	}
	if _, e := g.getJSON(ctx, g.project()+"/merge_requests/"+mr.ID+"/versions", &versions); e != nil {
		return nil, e
	}
	var pushed time.Time
	for _, v := range versions {
		if v.HeadCommitSHA == mr.HeadSHA && v.CreatedAt.After(pushed) {
			pushed = v.CreatedAt
		}
	}
	if pushed.IsZero() {
		return nil, nil
	}
	var approvals struct {
		ApprovedBy []struct {
			User       gitlabUser `json:"user"`
			ApprovedAt *time.Time `json:"approved_at"`
		} `json:"approved_by"`
	}
	if _, e := g.getJSON(ctx, g.project()+"/merge_requests/"+mr.ID+"/approvals", &approvals); e != nil {
		return nil, e
	}
	var out []Approver
	for _, a := range approvals.ApprovedBy {
		if a.ApprovedAt == nil || a.ApprovedAt.Before(pushed) {
			continue
		}
		out = append(out, Approver{User: a.User.user(), At: *a.ApprovedAt})
	}
	return out, nil
}

func (g *gitlab) Email(ctx context.Context, u User) (string, error) {
	if _, e := strconv.ParseUint(u.ID, 10, 63); e != nil {
		return "", fmt.Errorf("invalid GitLab user id")
	}
	var user struct {
		PublicEmail string `json:"public_email"`
	}
	if _, e := g.getJSON(ctx, "/users/"+u.ID, &user); e != nil {
		return "", e
	}
	return user.PublicEmail, nil
}

func (g *gitlab) Status(ctx context.Context, sha, name, state, description, targetURL string) error {
	if state == StatusFailure {
		state = "failed"
	}
	body := map[string]string{"state": state, "name": name, "description": truncate(description, 255)}
	if targetURL != "" {
		body["target_url"] = targetURL
	}
	_, _, e := g.do(ctx, http.MethodPost, g.project()+"/statuses/"+url.PathEscape(sha), "", body, 1<<20)
	return e
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
