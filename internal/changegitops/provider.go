package changegitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/tym83/aep/internal/vcs"
)

// User is a VCS account: a stable numeric ID and the login name.
type User struct {
	ID    string
	Login string
}

// MergeRequest is a merge request (GitLab) or pull request (GitHub) as the
// VCS API reports it, never as a webhook payload claims it.
type MergeRequest struct {
	ID           string
	URL          string
	Title        string
	Author       User
	TargetBranch string
	Merged       bool
	MergedAt     time.Time
	// BaseSHA is the merge base the reviewers' diff starts at, HeadSHA the
	// reviewed head, MergeSHA the commit the merge produced on the target
	// branch (merge, squash or fast-forward commit).
	BaseSHA, HeadSHA, MergeSHA string
}

// FileChange is one file a merge request touched.
type FileChange struct {
	OldPath, NewPath string
}

// Approver is an approval that is valid for the merged head.
type Approver struct {
	User User
	At   time.Time
}

// Provider reads what the GitOps source needs from one repository with a
// read-only credential.
type Provider interface {
	Name() string
	// ListMerged returns merge requests into branch merged or updated since.
	ListMerged(ctx context.Context, branch string, since time.Time) ([]MergeRequest, error)
	Get(ctx context.Context, id string) (MergeRequest, error)
	ChangedFiles(ctx context.Context, mr MergeRequest) ([]FileChange, error)
	// File returns the content at ref, or nil when the file does not exist.
	File(ctx context.Context, path, ref string) ([]byte, error)
	// Approvers returns approvals that cover the merged head: GitHub reviews
	// whose latest decisive state is APPROVED on the head commit, GitLab
	// approvals given after the head version was pushed.
	Approvers(ctx context.Context, mr MergeRequest) ([]Approver, error)
	// Email returns the public email of the account, which both providers
	// accept only from the account's verified addresses; empty when unset.
	Email(ctx context.Context, u User) (string, error)
}

// Feedback reports the outcome on the merge commit. It needs a credential
// with commit status write access and is optional.
type Feedback interface {
	Status(ctx context.Context, sha, context, state, description, targetURL string) error
}

// Commit status states, mapped per provider.
const (
	StatusPending = "pending"
	StatusSuccess = "success"
	StatusFailure = "failure"
)

// NewProvider returns the provider for a repository path inside the
// organization's VCS group (GitLab project path or GitHub owner/name).
func NewProvider(provider, origin, repo, token string, ca []byte) (Provider, error) {
	h, e := newHTTPAPI(provider, origin, token, ca)
	if e != nil {
		return nil, e
	}
	if provider == "github" {
		return &github{h, repo}, nil
	}
	return &gitlab{h, repo}, nil
}

// NewFeedback returns a commit status writer for the same repository.
func NewFeedback(provider, origin, repo, token string, ca []byte) (Feedback, error) {
	p, e := NewProvider(provider, origin, repo, token, ca)
	if e != nil {
		return nil, e
	}
	return p.(Feedback), nil
}

// httpAPI is a VCS REST client. Errors carry the method and status only:
// response bodies, URLs and transport errors can contain credentials.
type httpAPI struct {
	base, token string
	client      *http.Client
}

var errNotFound = errors.New("not found")

func newHTTPAPI(provider, origin, token string, ca []byte) (*httpAPI, error) {
	if token == "" {
		return nil, fmt.Errorf("VCS token is empty")
	}
	base, e := vcs.APIBase(provider, origin)
	if e != nil {
		return nil, e
	}
	c, e := vcs.NewHTTPClient(ca)
	if e != nil {
		return nil, e
	}
	return &httpAPI{base: base, token: token, client: c}, nil
}

func (h *httpAPI) do(ctx context.Context, method, path, accept string, body any, limit int64) ([]byte, http.Header, error) {
	var reader io.Reader
	if body != nil {
		raw, e := json.Marshal(body)
		if e != nil {
			return nil, nil, e
		}
		reader = bytes.NewReader(raw)
	}
	req, e := http.NewRequestWithContext(ctx, method, h.base+path, reader)
	if e != nil {
		return nil, nil, fmt.Errorf("invalid VCS request")
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, e := h.client.Do(req)
	if e != nil {
		return nil, nil, fmt.Errorf("VCS connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, errNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("VCS %s: HTTP %d", method, resp.StatusCode)
	}
	data, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if e != nil {
		return nil, nil, fmt.Errorf("VCS response could not be read")
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("VCS response exceeds %d bytes", limit)
	}
	return data, resp.Header, nil
}

func (h *httpAPI) getJSON(ctx context.Context, path string, out any) (http.Header, error) {
	data, header, e := h.do(ctx, http.MethodGet, path, "", nil, 4<<20)
	if e != nil {
		return nil, e
	}
	if e = json.Unmarshal(data, out); e != nil {
		return nil, fmt.Errorf("invalid VCS response")
	}
	return header, nil
}

// maxPages bounds pagination of every list call.
const maxPages = 20
