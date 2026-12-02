//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/changegitops"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"
)

// gitopsConfig enables the organization repository journeys. The token files
// hold GitLab personal or impersonation tokens of the organization's
// configured developer and approver; the approver must be allowed to push to
// and merge into the branch. Token values are never logged.
type gitopsConfig struct {
	Organization, GitlabURL, Repository, Branch, Path string
	DeveloperTokenFile, ApproverTokenFile, WebhookURL string
	// The component whose production release the merge request journeys
	// toggle between its two most recent releases.
	Project, Component string
	// The environment before production in the pipeline and the repository
	// file that binds the component there. Promotion requires the release to
	// be bound in that environment first; without both, a release that is not
	// bound there skips the approved journey.
	StageEnvironment, StageBindingFile string
	// Production file of the component; default production/<component>.yaml.
	ProductionFile string
}

var dnsName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil
}

func validateGitOps(c config) error {
	g := c.GitOps
	if g == nil {
		return nil
	}
	if c.orgIndex(g.Organization) < 0 {
		return fmt.Errorf("gitops.organization must be one of the configured organizations")
	}
	if !validURL(g.GitlabURL) || !validURL(g.WebhookURL) {
		return fmt.Errorf("gitops.gitlabURL and gitops.webhookURL must be http(s) URLs without credentials")
	}
	if g.Repository == "" || strings.Contains(g.Repository, "..") || strings.Trim(g.Repository, "/") != g.Repository {
		return fmt.Errorf("gitops.repository must be the repository path, for example group/org/repo")
	}
	if g.DeveloperTokenFile == "" || g.ApproverTokenFile == "" {
		return fmt.Errorf("gitops.developerTokenFile and gitops.approverTokenFile required")
	}
	if !dnsName.MatchString(g.Project) || !dnsName.MatchString(g.Component) {
		return fmt.Errorf("gitops.project and gitops.component required")
	}
	if (g.StageEnvironment == "") != (g.StageBindingFile == "") {
		return fmt.Errorf("gitops.stageEnvironment and gitops.stageBindingFile go together")
	}
	if c.ManagementKubeconfig == "" {
		return fmt.Errorf("gitops journeys need managementKubeconfig to read GitOpsReady")
	}
	if g.Branch == "" {
		g.Branch = "main"
	}
	if g.ProductionFile == "" {
		g.ProductionFile = changegitops.Dir + g.Component + ".yaml"
	}
	if !changegitops.IsProductionFile(g.ProductionFile) {
		return fmt.Errorf("gitops.productionFile must lie in %s", changegitops.Dir)
	}
	g.Path = strings.Trim(strings.TrimPrefix(g.Path, "./"), "/")
	return nil
}

func (c config) orgIndex(name string) int {
	for i, o := range c.Organizations {
		if o.Name == name {
			return i
		}
	}
	return -1
}

func TestGitOps(t *testing.T) {
	if *configPath == "" {
		t.Skip("no config supplied; local tests make no stand requests")
	}
	c, err := loadConfig(*configPath)
	if err != nil {
		t.Fatal(err)
	}
	if c.GitOps == nil {
		t.Skip("gitops section not configured")
	}
	s := newSuite(t, c)
	s.prepareCleanup()
	t.Cleanup(s.sweep)
	r := &repoJourneys{s: s, org: c.orgIndex(c.GitOps.Organization)}
	r.checkIdentities()
	for _, j := range []struct {
		name string
		run  func(*suite)
	}{
		{"organization-repository-applies-nonprod", r.nonprodObject},
		{"organization-repository-denies-production", r.productionDenied},
		{"merge-request-approved-and-applied", r.approvedMerge},
		{"webhook-redelivery-and-wrong-token", r.redelivery},
		{"merge-request-author-only-stays-pending", r.authorOnly},
		{"vcs-source-admission", r.forgedSource},
	} {
		t.Run(j.name, func(t *testing.T) { x := *s; x.t = t; j.run(&x) })
	}
}

type repoJourneys struct {
	s   *suite
	org int
	// The approved merge request, for the redelivery journey.
	approved *mergeRequest
}

type mergeRequest struct {
	IID      int
	URL      string
	MergeSHA string
}

// GitLab API. Tokens are read on each call and sent as a bearer token; error
// reports carry the method, path and status only.
func gitlabToken(file string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("token file cannot be read (path redacted)")
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" || strings.ContainsAny(tok, "\r\n ") {
		return "", fmt.Errorf("invalid token file content")
	}
	return tok, nil
}

func (r *repoJourneys) gl(x *suite, role, method, route string, body any, codes ...int) any {
	x.t.Helper()
	g := x.c.GitOps
	file := g.DeveloperTokenFile
	if role == "approver" {
		file = g.ApproverTokenFile
	}
	var code int
	var raw string
	// The stand's network drops connections now and then; a write that
	// failed in transport is retried too, and GitLab rejects a duplicate
	// commit or branch with a status the caller sees.
	for attempt := 0; ; attempt++ {
		tok, err := gitlabToken(file)
		if err != nil {
			x.t.Fatal(err)
		}
		code, raw, err = exchange(context.Background(), g.GitlabURL, "/api/v4"+route, method, tok, body, nil)
		if err == nil && code < 500 {
			break
		}
		if attempt == 5 {
			if err != nil {
				x.t.Fatal(err)
			}
			break
		}
		time.Sleep(time.Duration(attempt+1) * 3 * time.Second)
	}
	for _, want := range codes {
		if code == want {
			var out any
			if raw != "" {
				_ = json.Unmarshal([]byte(raw), &out)
			}
			return out
		}
	}
	if os.Getenv("AEP_E2E_SHOW_ERRORS") == "1" && code >= 400 {
		x.t.Fatalf("gitlab %s %s as %s: HTTP %d, want %v: %.300s", method, route, role, code, codes, raw)
	}
	x.t.Fatalf("gitlab %s %s as %s: HTTP %d, want %v (body redacted)", method, route, role, code, codes)
	return nil
}

func (r *repoJourneys) project() string {
	return "/projects/" + url.PathEscape(r.s.c.GitOps.Repository)
}

// repoPath places a file of the Flux-applied part of the repository.
func (r *repoJourneys) repoPath(name string) string {
	if r.s.c.GitOps.Path == "" {
		return name
	}
	return path.Join(r.s.c.GitOps.Path, name)
}

// file reads a file at a ref; ok is false when it does not exist.
func (r *repoJourneys) file(x *suite, name, ref string) (content, lastCommit string, ok bool) {
	v, _ := r.gl(x, "approver", "GET", r.project()+"/repository/files/"+url.PathEscape(name)+"?ref="+url.QueryEscape(ref), nil, 200, 404).(map[string]any)
	if v == nil || str(v, "content") == "" && str(v, "file_path") == "" {
		return "", "", false
	}
	b, err := base64.StdEncoding.DecodeString(str(v, "content"))
	if err != nil {
		x.t.Fatal("invalid repository file encoding")
	}
	return string(b), str(v, "last_commit_id"), true
}

func (r *repoJourneys) commit(x *suite, role, branch, start, message string, actions []map[string]any) string {
	body := map[string]any{"branch": branch, "commit_message": message + "\n\nAcceptance run " + x.run, "actions": actions}
	if start != "" {
		body["start_branch"] = start
	}
	v, _ := r.gl(x, role, "POST", r.project()+"/repository/commits", body, 201).(map[string]any)
	sha := str(v, "id")
	if sha == "" {
		x.t.Fatal("commit response has no id")
	}
	return sha
}

// kustomization returns the commit action that adds or removes a file from
// the resources of kustomization.yaml, or nil when the repository has none
// (Flux then generates it) or nothing changes.
func (r *repoJourneys) kustomization(x *suite, add, remove string) map[string]any {
	name := r.repoPath("kustomization.yaml")
	content, last, ok := r.file(x, name, x.c.GitOps.Branch)
	if !ok {
		return nil
	}
	var k map[string]any
	if err := yaml.Unmarshal([]byte(content), &k); err != nil {
		x.t.Fatal("kustomization.yaml of the organization repository is invalid")
	}
	resources, _ := k["resources"].([]any)
	var out []any
	changed := false
	for _, item := range resources {
		if item == remove {
			changed = true
			continue
		}
		out = append(out, item)
	}
	if add != "" && !contains(stringsOf(out), add) {
		out = append(out, add)
		changed = true
	}
	if !changed {
		return nil
	}
	k["resources"] = out
	b, err := yaml.Marshal(k)
	if err != nil {
		x.t.Fatal(err)
	}
	return map[string]any{"action": "update", "file_path": name, "content": string(b), "last_commit_id": last}
}

func stringsOf(values []any) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

// addFile commits a new Flux-applied file to the branch and registers its
// removal, which runs before the object cleanup registered earlier.
func (r *repoJourneys) addFile(x *suite, name, content string) string {
	x.t.Cleanup(func() { r.removeFile(x, name) })
	actions := []map[string]any{{"action": "create", "file_path": r.repoPath(name), "content": content}}
	if k := r.kustomization(x, name, ""); k != nil {
		actions = append(actions, k)
	}
	return r.commit(x, "approver", x.c.GitOps.Branch, "", "test(e2e): add "+name, actions)
}

// removeFile deletes a file the run added and waits until Flux applied the
// revision without it. It does nothing when the file is already gone.
func (r *repoJourneys) removeFile(x *suite, name string) {
	if _, _, ok := r.file(x, r.repoPath(name), x.c.GitOps.Branch); !ok {
		return
	}
	actions := []map[string]any{{"action": "delete", "file_path": r.repoPath(name)}}
	if k := r.kustomization(x, "", name); k != nil {
		actions = append(actions, k)
	}
	sha := r.commit(x, "approver", x.c.GitOps.Branch, "", "test(e2e): remove "+name, actions)
	r.waitApplied(x, sha)
}

var organizationGVR = schema.GroupVersionResource{Group: "aep.aenix.io", Version: "v1alpha1", Resource: "organizations"}
var changeRequestGVR = schema.GroupVersionResource{Group: "aep.aenix.io", Version: "v1alpha1", Resource: "changerequests"}

func (r *repoJourneys) management(x *suite) dynamic.Interface {
	cfg, err := clientcmd.BuildConfigFromFlags("", x.c.ManagementKubeconfig)
	if err != nil {
		x.t.Fatal("management kubeconfig cannot be loaded (details redacted)")
	}
	cfg.Timeout = 30 * time.Second
	d, err := dynamic.NewForConfig(cfg)
	if err != nil {
		x.t.Fatal("management API client cannot be configured")
	}
	return d
}

// gitopsReady reads the Organization's GitOpsReady condition. The message
// carries the Kustomization's revision or error, never repository content.
func (r *repoJourneys) gitopsReady(x *suite) (status, message string) {
	o, err := r.management(x).Resource(organizationGVR).Get(context.Background(), x.c.GitOps.Organization, metav1.GetOptions{})
	if err != nil {
		// Waits poll again; a transient failure is not an answer.
		x.t.Logf("read organization: %s", cleanupErrorClass(err))
		return "", ""
	}
	rows, _ := field(o.Object, "status.conditions").([]any)
	for _, row := range rows {
		m, _ := row.(map[string]any)
		if m["type"] == "GitOpsReady" {
			status, _ = m["status"].(string)
			message, _ = m["message"].(string)
		}
	}
	return status, message
}

func (r *repoJourneys) waitApplied(x *suite, sha string) {
	x.t.Helper()
	x.wait("GitOpsReady reports revision "+sha, func() bool {
		status, message := r.gitopsReady(x)
		return status == "True" && strings.Contains(message, sha)
	})
}

// checkIdentities makes sure the token files belong to the configured
// developer and approver: the change records the author by that name.
func (r *repoJourneys) checkIdentities() {
	x := r.s
	users := x.c.Organizations[r.org].Users
	for _, role := range []string{"developer", "approver"} {
		v, _ := r.gl(x, role, "GET", "/user", nil, 200).(map[string]any)
		if str(v, "username") != users[role] {
			x.t.Fatalf("gitops %s token does not belong to %s", role, users[role])
		}
	}
}

func (r *repoJourneys) nonprodObject(x *suite) {
	name := x.name("gitops")
	// SecretReferences are pruned by Flux, unlike Projects and Components.
	x.cleanupObject(r.org, "secretreferences", name)
	sha := r.addFile(x, name+".yaml", fmt.Sprintf(`apiVersion: openchoreo.dev/v1alpha1
kind: SecretReference
metadata:
  name: %s
  labels: {aep.aenix.io/e2e-run: %q}
spec:
  template: {type: Opaque}
  data:
    - secretKey: value
      remoteRef: {key: e2e/%s, property: value}
`, name, x.run, name))
	r.waitApplied(x, sha)
	deadline := time.Now().Add(x.cleanupTimeout())
	_, gone, err := x.cleanupGet(r.org, "secretreferences", name, deadline)
	if err != nil || gone {
		x.t.Fatalf("object from the applied revision is missing (gone=%t, err=%v)", gone, err)
	}
	r.removeFile(x, name+".yaml")
	x.wait("object pruned after its file was removed", func() bool {
		_, gone, err := x.cleanupGet(r.org, "secretreferences", name, time.Now().Add(30*time.Second))
		return err == nil && gone
	})
}

func (r *repoJourneys) productionDenied(x *suite) {
	g := x.c.GitOps
	name := x.name("prodguard") + "-" + x.c.Resources.ProdEnvironment
	release := r.latestRelease(x)
	x.cleanupObject(r.org, "releasebindings", name)
	file := name + ".yaml"
	sha := r.addFile(x, file, fmt.Sprintf(`apiVersion: openchoreo.dev/v1alpha1
kind: ReleaseBinding
metadata:
  name: %s
  labels: {aep.aenix.io/e2e-run: %q}
spec:
  environment: %s
  mode: Manage
  owner: {projectName: %s, componentName: %s}
  releaseName: %s
  state: Active
`, name, x.run, x.c.Resources.ProdEnvironment, g.Project, g.Component, release))
	x.wait("Kustomization rejects the production binding", func() bool {
		status, message := r.gitopsReady(x)
		return status == "False" && strings.Contains(message, "Production goes through change requests")
	})
	r.absent(x, "releasebindings", name)
	r.removeFile(x, file)
	r.absent(x, "releasebindings", name)
	x.t.Logf("revision %s was rejected and reverted", sha)
}

func (r *repoJourneys) absent(x *suite, kind, name string) {
	x.t.Helper()
	_, gone, err := x.cleanupGet(r.org, kind, name, time.Now().Add(x.cleanupTimeout()))
	if err != nil || !gone {
		x.t.Fatalf("%s/%s must not exist (gone=%t, err=%v)", kind, name, gone, err)
	}
}

// releases lists the component's releases, newest first.
func (r *repoJourneys) releases(x *suite) []string {
	g := x.c.GitOps
	items, err := x.cleanupList(r.org, "componentreleases")
	if err != nil {
		x.t.Fatal(err)
	}
	sort.Slice(items, func(i, j int) bool {
		return str(items[i], "metadata.creationTimestamp") > str(items[j], "metadata.creationTimestamp")
	})
	var out []string
	for _, item := range items {
		if str(item, "spec.owner.projectName") == g.Project && str(item, "spec.owner.componentName") == g.Component {
			out = append(out, str(item, "metadata.name"))
		}
	}
	return out
}

func (r *repoJourneys) latestRelease(x *suite) string {
	rs := r.releases(x)
	if len(rs) == 0 {
		x.t.Skip("the configured component has no release")
	}
	return rs[0]
}

func (r *repoJourneys) boundRelease(x *suite, environment string) string {
	obj, gone, err := x.cleanupGet(r.org, "releasebindings", x.c.GitOps.Component+"-"+environment, time.Now().Add(x.cleanupTimeout()))
	if err != nil {
		x.t.Fatal(err)
	}
	if gone {
		return ""
	}
	return str(obj, "spec.releaseName")
}

func (r *repoJourneys) target() api.ChangeTarget {
	g := r.s.c.GitOps
	return api.ChangeTarget{Kind: "Component", Project: g.Project, Name: g.Component, Environment: r.s.c.Resources.ProdEnvironment}
}

// declared returns the production file and the release it declares for the
// component; both are empty when the file does not exist.
func (r *repoJourneys) declared(x *suite) (content, release string) {
	content, _, ok := r.file(x, x.c.GitOps.ProductionFile, x.c.GitOps.Branch)
	if !ok {
		return "", ""
	}
	entries, err := changegitops.Parse(x.c.GitOps.ProductionFile, []byte(content))
	if err != nil {
		x.t.Fatalf("production file is invalid: %v", err)
	}
	key := changegitops.Key(r.target())
	for _, e := range entries {
		if e.Key() == key {
			return content, e.Spec.ReleaseName
		}
	}
	return content, ""
}

// productionContent declares release for the component, keeping the rest of
// the file.
func (r *repoJourneys) productionContent(x *suite, content, current, release string) string {
	if current != "" {
		if strings.Count(content, "releaseName: "+current) != 1 {
			x.t.Fatal("production file must name the current release exactly once")
		}
		return strings.Replace(content, "releaseName: "+current, "releaseName: "+release, 1)
	}
	t := r.target()
	doc := fmt.Sprintf(`apiVersion: %s
kind: %s
metadata:
  name: %s
spec:
  target: {kind: %s, project: %s, name: %s, environment: %s}
  releaseName: %s
`, changegitops.APIVersion, changegitops.Kind, t.Name, t.Kind, t.Project, t.Name, t.Environment, release)
	if content == "" {
		return doc
	}
	return strings.TrimRight(content, "\n") + "\n---\n" + doc
}

// otherRelease is a release of the component other than the declared one,
// so the merge request always changes the entry.
func (r *repoJourneys) otherRelease(x *suite, declared string) string {
	for _, rel := range r.releases(x) {
		if rel != declared {
			return rel
		}
	}
	x.t.Skip("the configured component needs a release other than the declared one")
	return ""
}

// openMerge commits the production file on a new branch as the developer,
// opens a merge request, records the given approvals and merges it as the
// approver.
func (r *repoJourneys) openMerge(x *suite, release string, approvers ...string) mergeRequest {
	g := x.c.GitOps
	content, current := r.declared(x)
	action := "update"
	if content == "" {
		action = "create"
	}
	branch := x.name("e2e-prod")
	x.t.Cleanup(func() {
		_ = r.gl(x, "approver", "DELETE", r.project()+"/repository/branches/"+url.PathEscape(branch), nil, 204, 404)
	})
	r.commit(x, "developer", branch, g.Branch, "test(e2e): declare "+release+" in production",
		[]map[string]any{{"action": action, "file_path": g.ProductionFile, "content": r.productionContent(x, content, current, release)}})
	v, _ := r.gl(x, "developer", "POST", r.project()+"/merge_requests", map[string]any{
		"source_branch": branch, "target_branch": g.Branch, "remove_source_branch": true,
		"title": "Acceptance " + x.run + ": production " + g.Component + " " + release,
	}, 201).(map[string]any)
	iid, _ := field(v, "iid").(float64)
	mr := mergeRequest{IID: int(iid), URL: str(v, "web_url")}
	if mr.IID == 0 || mr.URL == "" {
		x.t.Fatal("merge request response has no iid")
	}
	mrPath := r.project() + "/merge_requests/" + strconv.Itoa(mr.IID)
	x.t.Cleanup(func() {
		v, _ := r.gl(x, "approver", "GET", mrPath, nil, 200).(map[string]any)
		if str(v, "state") == "opened" {
			r.gl(x, "approver", "PUT", mrPath, map[string]any{"state_event": "close"}, 200)
		}
	})
	// GitLab computes the merge request version shortly after opening; an
	// approval given before that version exists does not cover the head.
	x.wait("merge request version computed", func() bool {
		versions, _ := r.gl(x, "approver", "GET", mrPath+"/versions", nil, 200).([]any)
		return len(versions) > 0
	})
	time.Sleep(2 * time.Second)
	for _, role := range approvers {
		// GitLab may refuse an author's own approval; it never counts anyway.
		code := 201
		if role == "developer" {
			code = 401
		}
		r.gl(x, role, "POST", mrPath+"/approve", map[string]any{}, 201, code)
	}
	x.wait("merge request merged", func() bool {
		tok, err := gitlabToken(g.ApproverTokenFile)
		if err != nil {
			x.t.Fatal(err)
		}
		code, raw, err := exchange(context.Background(), g.GitlabURL, "/api/v4"+mrPath+"/merge", "PUT", tok, map[string]any{"should_remove_source_branch": true}, nil)
		if err != nil {
			return false
		}
		if code == 200 {
			var m map[string]any
			_ = json.Unmarshal([]byte(raw), &m)
			mr.MergeSHA = str(m, "merge_commit_sha")
			return true
		}
		// 405, 406, 409 and 422 while GitLab still checks mergeability.
		if code != 405 && code != 406 && code != 409 && code != 422 {
			x.t.Fatalf("merge returned HTTP %d", code)
		}
		return false
	})
	if mr.MergeSHA == "" {
		v, _ := r.gl(x, "approver", "GET", mrPath, nil, 200).(map[string]any)
		mr.MergeSHA = str(v, "merge_commit_sha")
	}
	if mr.MergeSHA == "" {
		x.t.Fatal("merged merge request has no merge commit")
	}
	return mr
}

// change waits for the ChangeRequest the source creates for a merge.
func (r *repoJourneys) change(x *suite, mr mergeRequest) (string, map[string]any) {
	id := changegitops.ChangeName(x.c.GitOps.Organization, mr.MergeSHA, changegitops.Key(r.target()))
	var v map[string]any
	x.wait("merge request becomes change "+id, func() bool {
		code, raw := x.call(r.org, "developer", "change", "GET", x.changePath(r.org, id), nil, nil)
		if code == 404 {
			return false
		}
		if code != 200 || json.Unmarshal([]byte(raw), &v) != nil {
			x.t.Fatalf("read change %s: HTTP %d", id, code)
		}
		return true
	})
	return id, v
}

func (r *repoJourneys) checkSource(x *suite, v map[string]any, mr mergeRequest) {
	x.t.Helper()
	developer := x.c.Organizations[r.org].Users["developer"]
	if str(v, "request.spec.source.kind") != "VCS" || str(v, "request.spec.source.url") != mr.URL || str(v, "request.spec.source.commit") != mr.MergeSHA {
		x.t.Fatal("change does not carry the merge request as its VCS source")
	}
	if str(v, "request.spec.requester") != developer {
		x.t.Fatalf("requester %q, want the merge request author %s", str(v, "request.spec.requester"), developer)
	}
}

func vcsApprovals(v map[string]any) []string {
	rows, _ := field(v, "request.status.approvals").([]any)
	var out []string
	for _, row := range rows {
		m, _ := row.(map[string]any)
		if m["source"] == "vcs" {
			out = append(out, str(m, "user"))
		}
	}
	return out
}

// ensureStage binds the release in the environment before production through
// the repository, as a developer would.
func (r *repoJourneys) ensureStage(x *suite, release string) {
	g := x.c.GitOps
	if g.StageEnvironment == "" {
		return
	}
	current := r.boundRelease(x, g.StageEnvironment)
	if current == release {
		return
	}
	name := r.repoPath(g.StageBindingFile)
	content, last, ok := r.file(x, name, g.Branch)
	if !ok || current == "" || strings.Count(content, "releaseName: "+current) != 1 {
		x.t.Skip("the stage binding file must name the bound release exactly once")
	}
	sha := r.commit(x, "approver", g.Branch, "", "test(e2e): bind "+release+" in "+g.StageEnvironment,
		[]map[string]any{{"action": "update", "file_path": name, "last_commit_id": last, "content": strings.Replace(content, "releaseName: "+current, "releaseName: "+release, 1)}})
	r.waitApplied(x, sha)
	x.wait(release+" bound in "+g.StageEnvironment, func() bool {
		obj, _, err := x.cleanupGet(r.org, "releasebindings", g.Component+"-"+g.StageEnvironment, time.Now().Add(30*time.Second))
		return err == nil && str(obj, "spec.releaseName") == release && ready(obj)
	})
}

func (r *repoJourneys) approvedMerge(x *suite) {
	_, declared := r.declared(x)
	release := r.otherRelease(x, declared)
	r.ensureStage(x, release)
	mr := r.openMerge(x, release, "approver")
	id, v := r.change(x, mr)
	r.checkSource(x, v, mr)
	v = x.phase(r.org, "developer", "change", id, "Applied")
	if got := vcsApprovals(v); len(got) != 1 || got[0] != x.c.Organizations[r.org].Users["approver"] {
		x.t.Fatalf("vcs approvals %v, want the approver only", got)
	}
	if got := r.boundRelease(x, x.c.Resources.ProdEnvironment); got != release {
		x.t.Fatalf("production binds %q, want %s", got, release)
	}
	r.approved = &mr
	x.t.Logf("merge request %s became %s and was applied", mr.URL, id)
}

func (r *repoJourneys) changeRequests(x *suite, mr mergeRequest) []string {
	var list *unstructured.UnstructuredList
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		list, err = r.management(x).Resource(changeRequestGVR).Namespace("tenant-"+x.c.GitOps.Organization).List(context.Background(), metav1.ListOptions{LabelSelector: changegitops.LabelSource + "=vcs"})
		if err == nil {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if err != nil {
		x.t.Fatalf("list changes: %s", cleanupErrorClass(err))
	}
	var out []string
	for _, item := range list.Items {
		if item.GetAnnotations()[changegitops.AnnotationMergeRequest] == mr.URL {
			out = append(out, item.GetName())
		}
	}
	return out
}

func (r *repoJourneys) redelivery(x *suite) {
	if r.approved == nil {
		x.t.Skip("needs the approved merge request journey")
	}
	mr := *r.approved
	before := r.changeRequests(x, mr)
	if len(before) != 1 {
		x.t.Fatalf("%d changes for the merge request before redelivery", len(before))
	}
	hooks, _ := r.gl(x, "approver", "GET", r.project()+"/hooks", nil, 200).([]any)
	hook := 0
	for _, h := range hooks {
		m, _ := h.(map[string]any)
		if m["url"] == x.c.GitOps.WebhookURL {
			id, _ := m["id"].(float64)
			hook = int(id)
		}
	}
	if hook == 0 {
		x.t.Fatal("no project hook calls the configured webhook URL")
	}
	// Hook events are listed newest first, at most 20 per page.
	var events []any
	for page := 1; page <= 5; page++ {
		batch, _ := r.gl(x, "approver", "GET", fmt.Sprintf("%s/hooks/%d/events?per_page=20&page=%d", r.project(), hook, page), nil, 200).([]any)
		events = append(events, batch...)
		if len(batch) < 20 {
			break
		}
	}
	event := 0
	for _, e := range events {
		m, _ := e.(map[string]any)
		iid, _ := field(m, "request_data.object_attributes.iid").(float64)
		if int(iid) == mr.IID && str(m, "request_data.object_attributes.action") == "merge" {
			id, _ := m["id"].(float64)
			event = int(id)
			break
		}
	}
	if event == 0 {
		x.t.Fatal("GitLab recorded no merge event for the merge request")
	}
	v, _ := r.gl(x, "approver", "POST", fmt.Sprintf("%s/hooks/%d/events/%d/resend", r.project(), hook, event), map[string]any{}, 200, 201).(map[string]any)
	if status, _ := field(v, "response_status").(float64); status != 0 && (status < 200 || status > 299) {
		x.t.Fatalf("redelivery answered HTTP %v", status)
	}
	// Give the source time to process the delivery.
	time.Sleep(20 * time.Second)
	after := r.changeRequests(x, mr)
	if len(after) != 1 || after[0] != before[0] {
		x.t.Fatalf("redelivery changed the merge request's changes: %d", len(after))
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		x.t.Fatal(err)
	}
	payload := map[string]any{"object_kind": "merge_request", "object_attributes": map[string]any{"iid": mr.IID, "action": "merge"}}
	code, _, err := exchange(context.Background(), x.c.GitOps.WebhookURL, "", "POST", "", payload, map[string]string{"X-Gitlab-Token": hex.EncodeToString(b), "X-Gitlab-Event": "Merge Request Hook"})
	if err != nil || code != 401 {
		x.t.Fatalf("webhook with a wrong token: HTTP %d, want 401 (%v)", code, err)
	}
}

func (r *repoJourneys) authorOnly(x *suite) {
	prod := r.boundRelease(x, x.c.Resources.ProdEnvironment)
	_, declared := r.declared(x)
	release := r.otherRelease(x, declared)
	mr := r.openMerge(x, release, "developer")
	id, v := r.change(x, mr)
	// Change requests are audit records: reject, never delete.
	x.t.Cleanup(func() {
		code, raw := x.call(r.org, "developer", "change", "GET", x.changePath(r.org, id), nil, nil)
		var cur map[string]any
		if code != 200 || json.Unmarshal([]byte(raw), &cur) != nil {
			x.t.Errorf("cannot verify change %s for cleanup", id)
			return
		}
		if str(cur, "request.status.phase") == "Pending" {
			x.decide(r.org, "approver", "change", id, "reject", 200)
			x.phase(r.org, "developer", "change", id, "Rejected")
		}
	})
	r.checkSource(x, v, mr)
	v = x.phase(r.org, "developer", "change", id, "Pending")
	if got := vcsApprovals(v); len(got) != 0 {
		x.t.Fatalf("author-only merge recorded vcs approvals %v", got)
	}
	// The source records approvals right after creating the change; give
	// the controller a moment to act on any it should not have recorded.
	time.Sleep(15 * time.Second)
	v = x.phase(r.org, "developer", "change", id, "Pending")
	if got := vcsApprovals(v); len(got) != 0 {
		x.t.Fatalf("author-only merge recorded vcs approvals %v", got)
	}
	if got := r.boundRelease(x, x.c.Resources.ProdEnvironment); got != prod {
		x.t.Fatalf("production changed from %q to %q without approval", prod, got)
	}
}

func (r *repoJourneys) forgedSource(x *suite) {
	g := x.c.GitOps
	name := x.name("forged")
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aep.aenix.io/v1alpha1", "kind": "ChangeRequest",
		"metadata": map[string]any{"name": name, "namespace": "tenant-" + g.Organization, "labels": map[string]any{"aep.aenix.io/e2e-run": x.run}},
		"spec": map[string]any{
			"organization": g.Organization, "operation": "promote", "model": "normal",
			"target":        map[string]any{"kind": "Component", "project": g.Project, "name": g.Component, "environment": x.c.Resources.ProdEnvironment},
			"desired":       map[string]any{"releaseName": "forged"},
			"requester":     x.c.Organizations[r.org].Users["developer"],
			"justification": "Acceptance " + x.run + " forged VCS source",
			"source":        map[string]any{"kind": "VCS", "provider": "gitlab", "url": strings.TrimRight(g.GitlabURL, "/") + "/" + g.Repository + "/-/merge_requests/999999", "commit": strings.Repeat("0", 40)},
		},
	}}
	// A dry run passes admission without persisting, so a regression that
	// admits the object leaves nothing behind.
	_, err := r.management(x).Resource(changeRequestGVR).Namespace("tenant-"+g.Organization).Create(context.Background(), cr, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err == nil {
		x.t.Fatal("a ChangeRequest with a VCS source was admitted for the management administrator")
	}
	if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "-vcs-source") {
		x.t.Fatalf("expected denial by the vcs-source policy, got %s", cleanupErrorClass(err))
	}
}
