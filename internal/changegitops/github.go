package changegitops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type github struct {
	*httpAPI
	repo string
}

func (g *github) Name() string { return "github" }

func (g *github) path() string { return "/repos/" + g.repo }

type githubUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

func (u githubUser) user() User { return User{ID: strconv.FormatInt(u.ID, 10), Login: u.Login} }

type githubPR struct {
	Number         int64      `json:"number"`
	Title          string     `json:"title"`
	HTMLURL        string     `json:"html_url"`
	User           githubUser `json:"user"`
	MergedAt       *time.Time `json:"merged_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Head           struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"base"`
}

func (p githubPR) mr() MergeRequest {
	out := MergeRequest{
		ID: strconv.FormatInt(p.Number, 10), URL: p.HTMLURL, Title: p.Title, Author: p.User.user(),
		TargetBranch: p.Base.Ref, Merged: p.MergedAt != nil, BaseSHA: p.Base.SHA, HeadSHA: p.Head.SHA,
	}
	if p.MergedAt != nil {
		out.MergedAt = *p.MergedAt
		out.MergeSHA = p.MergeCommitSHA
	}
	return out
}

func (g *github) ListMerged(ctx context.Context, branch string, since time.Time) ([]MergeRequest, error) {
	var out []MergeRequest
	for page := 1; page <= maxPages; page++ {
		q := url.Values{"state": {"closed"}, "base": {branch}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		var items []githubPR
		if _, e := g.getJSON(ctx, g.path()+"/pulls?"+q.Encode(), &items); e != nil {
			return nil, e
		}
		for _, p := range items {
			if p.UpdatedAt.Before(since) {
				return out, nil
			}
			if p.MergedAt != nil {
				out = append(out, p.mr())
			}
		}
		if len(items) < 100 {
			return out, nil
		}
	}
	return out, nil
}

func (g *github) Get(ctx context.Context, id string) (MergeRequest, error) {
	if _, e := strconv.ParseUint(id, 10, 63); e != nil {
		return MergeRequest{}, fmt.Errorf("invalid pull request number")
	}
	var p githubPR
	if _, e := g.getJSON(ctx, g.path()+"/pulls/"+id, &p); e != nil {
		return MergeRequest{}, e
	}
	return p.mr(), nil
}

func (g *github) ChangedFiles(ctx context.Context, mr MergeRequest) ([]FileChange, error) {
	var out []FileChange
	for page := 1; page <= maxPages; page++ {
		var files []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
			Status           string `json:"status"`
		}
		if _, e := g.getJSON(ctx, fmt.Sprintf("%s/pulls/%s/files?per_page=100&page=%d", g.path(), mr.ID, page), &files); e != nil {
			return nil, e
		}
		for _, f := range files {
			c := FileChange{OldPath: f.Filename, NewPath: f.Filename}
			switch f.Status {
			case "added":
				c.OldPath = ""
			case "removed":
				c.NewPath = ""
			case "renamed":
				c.OldPath = f.PreviousFilename
			}
			out = append(out, c)
		}
		if len(files) < 100 {
			return out, nil
		}
	}
	return nil, fmt.Errorf("pull request changes more files than the GitOps source reads")
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func (g *github) File(ctx context.Context, path, ref string) ([]byte, error) {
	data, _, e := g.do(ctx, http.MethodGet, g.path()+"/contents/"+escapePath(path)+"?ref="+url.QueryEscape(ref), "application/vnd.github.raw+json", nil, maxFileSize)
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

// Approvers follows GitHub's own rule: the latest APPROVED, CHANGES_REQUESTED
// or DISMISSED review of each user decides, and it counts only when it was
// submitted on the merged head commit.
func (g *github) Approvers(ctx context.Context, mr MergeRequest) ([]Approver, error) {
	type review struct {
		User        githubUser `json:"user"`
		State       string     `json:"state"`
		CommitID    string     `json:"commit_id"`
		SubmittedAt time.Time  `json:"submitted_at"`
	}
	latest := map[int64]review{}
	var order []int64
	for page := 1; page <= maxPages; page++ {
		var reviews []review
		if _, e := g.getJSON(ctx, fmt.Sprintf("%s/pulls/%s/reviews?per_page=100&page=%d", g.path(), mr.ID, page), &reviews); e != nil {
			return nil, e
		}
		for _, r := range reviews {
			switch r.State {
			case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			default:
				continue
			}
			prev, seen := latest[r.User.ID]
			if !seen {
				order = append(order, r.User.ID)
			}
			if !seen || !r.SubmittedAt.Before(prev.SubmittedAt) {
				latest[r.User.ID] = r
			}
		}
		if len(reviews) < 100 {
			break
		}
	}
	var out []Approver
	for _, id := range order {
		r := latest[id]
		if r.State == "APPROVED" && r.CommitID == mr.HeadSHA {
			out = append(out, Approver{User: r.User.user(), At: r.SubmittedAt})
		}
	}
	return out, nil
}

func (g *github) Email(ctx context.Context, u User) (string, error) {
	if u.Login == "" || strings.ContainsAny(u.Login, "/?#%") {
		return "", fmt.Errorf("invalid GitHub login")
	}
	var user struct {
		Email string `json:"email"`
	}
	if _, e := g.getJSON(ctx, "/users/"+url.PathEscape(u.Login), &user); e != nil {
		return "", e
	}
	return user.Email, nil
}

func (g *github) Status(ctx context.Context, sha, name, state, description, targetURL string) error {
	body := map[string]string{"state": state, "context": name, "description": truncate(description, 140)}
	if targetURL != "" {
		body["target_url"] = targetURL
	}
	_, _, e := g.do(ctx, http.MethodPost, g.path()+"/statuses/"+url.PathEscape(sha), "", body, 1<<20)
	return e
}
