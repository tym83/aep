package changegitops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Secrets the GitOps source reads in the organization namespace.
	// The operator writes ReadSecretName (read credential with merge request
	// access) and WebhookSecretName; FeedbackSecretName, a token that may
	// write commit statuses, is optional and provided by an administrator.
	ReadSecretName     = "aep-gitops-vcs"
	WebhookSecretName  = "aep-gitops-webhook"
	FeedbackSecretName = "aep-gitops-feedback"

	// Annotations on created ChangeRequests.
	AnnotationIdempotencyKey = "aep.aenix.io/idempotency-key"
	AnnotationMergeRequest   = "aep.aenix.io/merge-request"
	LabelSource              = "aep.aenix.io/change-source"

	// Identity mapping modes.
	MapUsername = "username"
	MapEmail    = "email"

	statusContext = "aep/production"
)

// Repository is the organization repository as the GitOps source sees it.
type Repository struct {
	Provider Provider
	// Feedback is nil without a feedback credential.
	Feedback Feedback
	Branch   string
}

// RepositoryFactory opens the organization repository.
type RepositoryFactory func(ctx context.Context, o *api.Organization) (*Repository, error)

// Source turns merged merge requests into ChangeRequests.
type Source struct {
	Client               client.Client
	Directory            Directory
	Repositories         RepositoryFactory
	OrgNamespaceTemplate string
	// Mapping selects how VCS users map to identity provider users:
	// MapUsername (default) or MapEmail.
	Mapping string
	// Lookback bounds which merges are processed; older merges are ignored
	// even when a webhook names them (default 72h, the approval TTL).
	Lookback time.Duration
	Now      func() time.Time
	Log      *slog.Logger

	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	done     map[string]bool
	reported map[string]api.ChangePhase
}

// Result summarizes one processed merge request.
type Result struct {
	Created, Existing []string
	Skipped           []Skipped
	// Rejected is why the whole merge request yields no change.
	Rejected string
}

func (s *Source) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Source) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Source) lookback() time.Duration {
	if s.Lookback > 0 {
		return s.Lookback
	}
	return change.DefaultApprovalTTL
}

func (s *Source) lock(org string) func() {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	l, ok := s.locks[org]
	if !ok {
		l = &sync.Mutex{}
		s.locks[org] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (s *Source) isDone(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done[key]
}

func (s *Source) markDone(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done == nil {
		s.done = map[string]bool{}
	}
	s.done[key] = true
}

// ChangeName is the deterministic name of the change a merge commit asks for
// on one binding: a webhook replay or the periodic scan maps to it again.
func ChangeName(org, commit, key string) string {
	sum := sha256.Sum256([]byte("vcs\x00" + org + "\x00" + commit + "\x00" + key))
	return "chg-vcs-" + hex.EncodeToString(sum[:])[:24]
}

// enabled reports whether the Organization has an organization repository.
func enabled(o *api.Organization) bool {
	return o.Spec.GitOps != nil && o.Spec.VCS != nil && o.DeletionTimestamp == nil
}

// ScanAll processes recent merges of every organization repository and
// reports finished changes. It is the fallback for missed webhooks.
func (s *Source) ScanAll(ctx context.Context) error {
	var orgs api.OrganizationList
	if e := s.Client.List(ctx, &orgs); e != nil {
		return e
	}
	var errs error
	for i := range orgs.Items {
		o := &orgs.Items[i]
		if !enabled(o) {
			continue
		}
		if e := s.Scan(ctx, o); e != nil {
			s.log().Error("organization repository scan failed", "organization", o.Name, "error", e)
			errs = errors.Join(errs, fmt.Errorf("%s: %w", o.Name, e))
		}
	}
	return errs
}

// Scan processes the merges of one organization within the lookback window.
func (s *Source) Scan(ctx context.Context, o *api.Organization) error {
	defer s.lock(o.Name)()
	repo, e := s.Repositories(ctx, o)
	if e != nil {
		return e
	}
	mrs, e := repo.Provider.ListMerged(ctx, repo.Branch, s.now().Add(-s.lookback()))
	if e != nil {
		return e
	}
	var errs error
	for _, mr := range mrs {
		if _, e := s.process(ctx, o, repo, mr); e != nil {
			errs = errors.Join(errs, e)
		}
	}
	return errors.Join(errs, s.report(ctx, o, repo))
}

// ProcessMergeRequest processes one merge request named by a webhook. The
// payload is never trusted: the merge request is read from the VCS API.
func (s *Source) ProcessMergeRequest(ctx context.Context, org, id string) (Result, error) {
	defer s.lock(org)()
	o := &api.Organization{}
	if e := s.Client.Get(ctx, client.ObjectKey{Name: org}, o); e != nil {
		return Result{}, e
	}
	if !enabled(o) {
		return Result{}, fmt.Errorf("organization %s has no organization repository", org)
	}
	repo, e := s.Repositories(ctx, o)
	if e != nil {
		return Result{}, e
	}
	mr, e := repo.Provider.Get(ctx, id)
	if e != nil {
		return Result{}, e
	}
	return s.process(ctx, o, repo, mr)
}

// process plans and records the changes of one merge request. A returned
// error is transient and the merge request is retried by the next scan;
// problems of the content or the identities are final and reported on the
// merge commit.
func (s *Source) process(ctx context.Context, o *api.Organization, repo *Repository, mr MergeRequest) (Result, error) {
	var res Result
	if !mr.Merged || mr.MergeSHA == "" || mr.TargetBranch != repo.Branch {
		return res, nil
	}
	if s.now().Sub(mr.MergedAt) > s.lookback() {
		return res, nil
	}
	doneKey := o.Name + "|" + mr.MergeSHA
	if s.isDone(doneKey) {
		return res, nil
	}
	changes, e := repo.Provider.ChangedFiles(ctx, mr)
	if e != nil {
		return res, e
	}
	var files []FileVersions
	for _, c := range changes {
		if !IsProductionFile(c.OldPath) && !IsProductionFile(c.NewPath) {
			continue
		}
		f := FileVersions{Path: c.NewPath, BasePath: c.OldPath}
		if IsProductionFile(c.OldPath) {
			if f.Base, e = repo.Provider.File(ctx, c.OldPath, mr.BaseSHA); e != nil {
				return res, e
			}
		}
		if IsProductionFile(c.NewPath) {
			if f.Head, e = repo.Provider.File(ctx, c.NewPath, mr.HeadSHA); e != nil {
				return res, e
			}
			if f.Merged, e = repo.Provider.File(ctx, c.NewPath, mr.MergeSHA); e != nil {
				return res, e
			}
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		s.markDone(doneKey)
		return res, nil
	}
	planned, skipped, e := Plan(o, files)
	res.Skipped = skipped
	if e != nil {
		return s.reject(ctx, repo, mr, doneKey, res, "invalid production file: "+e.Error())
	}
	// Commit statuses are optional; the log is the record without them.
	for _, sk := range skipped {
		s.logSkipped(o.Name, mr, sk.Key, sk.File, sk.Reason)
	}
	if len(planned) == 0 {
		s.feedback(ctx, repo, mr.MergeSHA, statusContext, StatusSuccess, "no production change: "+skipSummary(skipped))
		s.markDone(doneKey)
		return res, nil
	}
	requester, e := s.mapUser(ctx, repo.Provider, mr.Author)
	if e != nil {
		if transient(e) {
			return res, e
		}
		return s.reject(ctx, repo, mr, doneKey, res, fmt.Sprintf("author %s: %v", mr.Author.Login, e))
	}
	if change.IsServiceAccount(requester.Username) || !change.CanCreate(o.Name, requester.Groups) {
		return s.reject(ctx, repo, mr, doneKey, res, fmt.Sprintf("author %s may not request changes of organization %s", requester.Username, o.Name))
	}
	approvers, e := s.approvers(ctx, repo.Provider, mr)
	if e != nil {
		return res, e
	}
	ns := change.OrgNamespace(s.OrgNamespaceTemplate, o.Name)
	var existing api.ChangeRequestList
	if e = s.Client.List(ctx, &existing, client.InNamespace(ns)); e != nil {
		return res, e
	}
	var errs error
	for _, p := range planned {
		name, reason, e := s.record(ctx, o, mr, repo, p, requester, approvers, existing.Items)
		switch {
		case e != nil:
			errs = errors.Join(errs, e)
		case reason != "":
			res.Skipped = append(res.Skipped, Skipped{Key: p.Key, File: p.File, Reason: reason})
			s.logSkipped(o.Name, mr, p.Key, p.File, reason)
			s.feedback(ctx, repo, mr.MergeSHA, statusContext+"/"+p.Key, StatusFailure, reason)
		case name != "":
			res.Created = append(res.Created, name)
		}
	}
	if errs == nil {
		s.markDone(doneKey)
	}
	return res, errs
}

func (s *Source) reject(ctx context.Context, repo *Repository, mr MergeRequest, doneKey string, res Result, reason string) (Result, error) {
	res.Rejected = reason
	s.log().Info("merge request yields no change", "mergeRequest", mr.URL, "reason", reason)
	s.feedback(ctx, repo, mr.MergeSHA, statusContext, StatusFailure, reason)
	s.markDone(doneKey)
	return res, nil
}

// logSkipped records why an entry of a merge request yields no change.
func (s *Source) logSkipped(org string, mr MergeRequest, entry, file, reason string) {
	s.log().Info("production entry skipped", "organization", org, "mergeRequest", mr.URL, "entry", entry, "file", file, "reason", reason)
}

func skipSummary(skipped []Skipped) string {
	if len(skipped) == 0 {
		return "no entry changed"
	}
	parts := make([]string, 0, len(skipped))
	for _, sk := range skipped {
		parts = append(parts, sk.Key+": "+sk.Reason)
	}
	return strings.Join(parts, "; ")
}

// transient reports errors worth retrying: everything except a definite
// mapping answer.
func transient(e error) bool {
	return !errors.Is(e, ErrUnmapped) && !errors.Is(e, ErrAmbiguous)
}

// mapUser maps a VCS account to exactly one identity provider user.
func (s *Source) mapUser(ctx context.Context, p Provider, u User) (Identity, error) {
	if s.Mapping == MapEmail {
		email, e := p.Email(ctx, u)
		if e != nil {
			return Identity{}, e
		}
		if email == "" {
			return Identity{}, fmt.Errorf("%w: the account has no public verified email", ErrUnmapped)
		}
		return s.Directory.ByEmail(ctx, email)
	}
	if u.Login == "" {
		return Identity{}, ErrUnmapped
	}
	return s.Directory.ByUsername(ctx, u.Login)
}

type mappedApprover struct {
	Identity
	At time.Time
}

// approvers maps the valid merge request approvals; unmapped and ambiguous
// accounts are left out, they never count.
func (s *Source) approvers(ctx context.Context, p Provider, mr MergeRequest) ([]mappedApprover, error) {
	raw, e := p.Approvers(ctx, mr)
	if e != nil {
		return nil, e
	}
	var out []mappedApprover
	for _, a := range raw {
		if a.User.ID == mr.Author.ID && a.User.ID != "" {
			continue
		}
		id, e := s.mapUser(ctx, p, a.User)
		if e != nil {
			if transient(e) {
				return nil, e
			}
			s.log().Info("merge request approval ignored", "mergeRequest", mr.URL, "approver", a.User.Login, "reason", e.Error())
			continue
		}
		out = append(out, mappedApprover{id, a.At})
	}
	return out, nil
}

// record creates the change of one planned entry, or finds it after a
// replay, and records the eligible approvals. It returns the change name, or
// a reason when the entry yields no change.
func (s *Source) record(ctx context.Context, o *api.Organization, mr MergeRequest, repo *Repository, p Planned, requester Identity, approvers []mappedApprover, existing []api.ChangeRequest) (string, string, error) {
	spec := p.Spec
	spec.Requester = requester.Username
	spec.RequesterGroups = requester.Groups
	spec.Justification = justification(mr)
	spec.Source = &api.ChangeSource{Kind: change.SourceVCS, Provider: repo.Provider.Name(), URL: mr.URL, Commit: mr.MergeSHA}
	now := s.now()
	if e := change.ValidateSpec(spec, now); e != nil {
		return "", e.Error(), nil
	}
	if e := change.ValidateRequester(spec); e != nil {
		return "", e.Error(), nil
	}
	ns := change.OrgNamespace(s.OrgNamespaceTemplate, o.Name)
	name := ChangeName(o.Name, mr.MergeSHA, p.Key)
	targetKey := change.TargetKey(spec)
	found := false
	for i := range existing {
		c := &existing[i]
		if c.Name == name {
			found = true
			continue
		}
		key := c.Status.TargetKey
		if key == "" {
			key = change.TargetKey(c.Spec)
		}
		// A change requested after this merge, through any path, is newer
		// intent; an old merge never supersedes it.
		if key == targetKey && c.CreationTimestamp.After(mr.MergedAt) {
			return "", "a later change " + c.Name + " exists for this binding; the merge is not applied", nil
		}
	}
	cr := &api.ChangeRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels: map[string]string{LabelSource: "vcs"},
			Annotations: map[string]string{
				AnnotationIdempotencyKey: "vcs:" + mr.MergeSHA + ":" + p.Key,
				AnnotationMergeRequest:   mr.URL,
			},
		},
		Spec: spec,
	}
	if !found {
		e := s.Client.Create(ctx, cr)
		if e != nil && !apierrors.IsAlreadyExists(e) {
			return "", "", e
		}
		if e == nil {
			s.log().Info("change requested by merge request", "change", ns+"/"+name, "mergeRequest", mr.URL, "requester", spec.Requester)
		}
	}
	recorded, e := s.recordApprovals(ctx, client.ObjectKey{Namespace: ns, Name: name}, approvers, mr.URL)
	if e != nil {
		return "", "", e
	}
	msg := name + ": waiting for an eligible approver in the portal or ITSM"
	if recorded > 0 {
		msg = name + ": approved by merge request review"
	}
	if p.Note != "" {
		msg += "; " + p.Note
	}
	s.feedback(ctx, repo, mr.MergeSHA, statusContext+"/"+p.Key, StatusPending, msg)
	return name, "", nil
}

func justification(mr MergeRequest) string {
	title := strings.TrimSpace(mr.Title)
	if title == "" {
		title = "merge request " + mr.ID
	}
	return truncate(title, 900) + " (" + mr.URL + ")"
}

// recordApprovals appends the eligible merge request approvals while the
// change is pending, with the rules of the decision API: never the
// requester, never a service account, only a role eligible for the change,
// one decision per user. It returns how many approvals the change holds
// from the merge request.
func (s *Source) recordApprovals(ctx context.Context, key client.ObjectKey, approvers []mappedApprover, evidence string) (int, error) {
	for attempt := 0; attempt < 5; attempt++ {
		cr := &api.ChangeRequest{}
		if e := s.Client.Get(ctx, key, cr); e != nil {
			return 0, e
		}
		if !change.IsVCSSourced(cr.Spec) {
			return 0, fmt.Errorf("change %s exists without a VCS source", key)
		}
		present := 0
		decided := map[string]bool{}
		for _, a := range cr.Status.Approvals {
			decided[a.User] = true
			if a.Source == change.ApprovalSourceVCS {
				present++
			}
		}
		switch cr.Status.Phase {
		case "", api.PhaseDraft, api.PhasePending:
		default:
			return present, nil
		}
		added := 0
		for _, a := range approvers {
			if decided[a.Username] || a.Username == cr.Spec.Requester || change.IsServiceAccount(a.Username) {
				continue
			}
			role, ok := change.EligibleRole(cr.Spec, a.Groups)
			if !ok {
				continue
			}
			at := a.At
			if at.IsZero() {
				at = s.now()
			}
			cr.Status.Approvals = append(cr.Status.Approvals, api.ChangeApproval{
				User: a.Username, Groups: a.Groups, Role: role, Decision: change.DecisionApprove,
				Time: metav1.NewTime(at), Source: change.ApprovalSourceVCS, Evidence: evidence,
			})
			decided[a.Username] = true
			added++
		}
		if added == 0 {
			return present, nil
		}
		change.NormalizeContentApprovals(cr)
		e := s.Client.Status().Update(ctx, cr)
		if apierrors.IsConflict(e) {
			continue
		}
		if e != nil {
			return 0, e
		}
		return present + added, nil
	}
	return 0, fmt.Errorf("change %s kept changing while approvals were recorded", key)
}

// report posts the final phase of finished VCS changes to their merge
// commit, once per phase and process.
func (s *Source) report(ctx context.Context, o *api.Organization, repo *Repository) error {
	if repo.Feedback == nil {
		return nil
	}
	var list api.ChangeRequestList
	if e := s.Client.List(ctx, &list, client.InNamespace(change.OrgNamespace(s.OrgNamespaceTemplate, o.Name)), client.MatchingLabels{LabelSource: "vcs"}); e != nil {
		return e
	}
	for i := range list.Items {
		c := &list.Items[i]
		if !change.IsVCSSourced(c.Spec) || !c.Status.Phase.Terminal() || (!c.CreationTimestamp.IsZero() && s.now().Sub(c.CreationTimestamp.Time) > 2*s.lookback()) {
			continue
		}
		id := o.Name + "/" + c.Name
		s.mu.Lock()
		seen := s.reported[id] == c.Status.Phase
		s.mu.Unlock()
		if seen {
			continue
		}
		state := StatusFailure
		if c.Status.Phase == api.PhaseApplied {
			state = StatusSuccess
		}
		key := Key(c.Spec.Target)
		if e := repo.Feedback.Status(ctx, c.Spec.Source.Commit, statusContext+"/"+key, state, c.Name+": "+string(c.Status.Phase), ""); e != nil {
			s.log().Info("commit status not posted", "change", id, "error", e.Error())
			continue
		}
		s.mu.Lock()
		if s.reported == nil {
			s.reported = map[string]api.ChangePhase{}
		}
		s.reported[id] = c.Status.Phase
		s.mu.Unlock()
	}
	return nil
}

func (s *Source) feedback(ctx context.Context, repo *Repository, sha, name, state, description string) {
	if repo.Feedback == nil {
		return
	}
	if e := repo.Feedback.Status(ctx, sha, name, state, description, ""); e != nil {
		s.log().Info("commit status not posted", "commit", sha, "context", name, "error", e.Error())
	}
}

// SecretRepositories opens organization repositories with the credentials
// the operator writes to the organization namespace.
func SecretRepositories(c client.Client, namespaceTemplate string) RepositoryFactory {
	return func(ctx context.Context, o *api.Organization) (*Repository, error) {
		v, g := o.Spec.VCS, o.Spec.GitOps
		ns := change.OrgNamespace(namespaceTemplate, o.Name)
		read := &corev1.Secret{}
		if e := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: ReadSecretName}, read); e != nil {
			return nil, fmt.Errorf("read credential %s/%s: %w", ns, ReadSecretName, e)
		}
		path := RepositoryPath(v, g)
		ca := read.Data["ca.crt"]
		p, e := NewProvider(v.Provider, v.URL, path, string(read.Data["token"]), ca)
		if e != nil {
			return nil, e
		}
		repo := &Repository{Provider: p, Branch: Branch(g)}
		fb := &corev1.Secret{}
		e = c.Get(ctx, client.ObjectKey{Namespace: ns, Name: FeedbackSecretName}, fb)
		switch {
		case e == nil && len(fb.Data["token"]) > 0:
			if repo.Feedback, e = NewFeedback(v.Provider, v.URL, path, string(fb.Data["token"]), ca); e != nil {
				return nil, e
			}
		case e != nil && !apierrors.IsNotFound(e):
			return nil, e
		}
		return repo, nil
	}
}

// RepositoryPath is the API path of the organization repository: the GitLab
// project path inside groupPath, or owner/name on GitHub.
func RepositoryPath(v *api.VCSSpec, g *api.GitOpsSpec) string {
	repo := strings.TrimSuffix(g.Repository, ".git")
	if v.Provider == "github" {
		return v.Org + "/" + repo
	}
	return strings.Trim(v.GroupPath, "/") + "/" + repo
}

// Branch is the protected branch of the organization repository.
func Branch(g *api.GitOpsSpec) string {
	if g.Branch == "" {
		return "main"
	}
	return g.Branch
}
