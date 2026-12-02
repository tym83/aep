package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// GitOpsCondition reports the organization repository: the Flux
// Kustomization that applies it to the organization namespace on the
// OpenChoreo control plane.
const GitOpsCondition = "GitOpsReady"

const (
	kustomizeAPI = "kustomize.toolkit.fluxcd.io/v1"
	sourceAPI    = "source.toolkit.fluxcd.io/v1"
	admissionAPI = "admissionregistration.k8s.io/v1"
	// gitOpsRole names the Role and RoleBinding of the GitOps identity in
	// the organization namespace on the control plane.
	gitOpsRole = "aep-gitops"
	// Defaults of spec.gitops.
	gitOpsDefaultBranch   = "main"
	gitOpsDefaultPath     = "./"
	gitOpsDefaultInterval = "5m"
)

// GitOpsIgnore excludes production/ from the Flux artifact: production
// state goes through change requests (see internal/changegitops), so Flux
// must never apply it, even when the repository has no kustomization.yaml
// and Flux generates one from every manifest. spec.ignore replaces Flux's
// default exclusions, so they are restated.
const GitOpsIgnore = `# Flux defaults
/**/.git/
/**/.gitignore
/**/.gitmodules
/**/.gitattributes
/**/*.jpg
/**/*.jpeg
/**/*.gif
/**/*.png
/**/*.wmv
/**/*.flv
/**/*.tar.gz
/**/*.zip
/**/.github/
/**/.circleci/
/**/.travis.yml
/**/.gitlab-ci.yml
/**/appveyor.yml
/**/.drone.yml
/**/cloudbuild.yaml
/**/codeship-services.yml
/**/codeship-steps.yml
/**/.goreleaser.yml
/**/.sops.yaml
/**/.flux.yaml
# Production goes through change requests
/production/
`

// GitOpsResources are the OpenChoreo resources the organization repository
// may manage: what a developer creates through the OpenChoreo API, the
// release bindings, which admission limits to non-production environments,
// and SecretReferences, which name keys of the tier's OpenBao mount and never
// carry a value. A component that consumes a reference reaches production
// only through an approved change request, and the organization policies
// keep the operator's references and the VCS keys out of reach.
var GitOpsResources = []string{"projects", "components", "workloads", "resources", "releasebindings", "resourcereleasebindings", "projectreleasebindings", "endpointreleasebindings", "secretreferences"}

// gitOpsBindingResources select an environment in spec.environment.
var gitOpsBindingResources = []string{"releasebindings", "resourcereleasebindings", "projectreleasebindings", "endpointreleasebindings"}

// GitOpsName names the management objects of the organization repository:
// GitRepository, Kustomization, credential Secret and ServiceAccount.
func GitOpsName(org string) string { return "aep-gitops-" + org }

// GitOpsIdentity is the user Flux impersonates on the control plane:
// kustomize-controller impersonates spec.serviceAccountName from the
// Kustomization's own namespace, which is the management namespace holding
// the control plane cluster.
func GitOpsIdentity(namespace, org string) string {
	return "system:serviceaccount:" + namespace + ":" + GitOpsName(org)
}

// validateGitOps checks what the CRD schema cannot: the interval range and
// the provider, which the operator also needs for the repository URL.
func validateGitOps(o *api.Organization) error {
	g := o.Spec.GitOps
	if g == nil {
		return nil
	}
	v := o.Spec.VCS
	if v == nil {
		return fmt.Errorf("gitops requires spec.vcs")
	}
	if v.Provider != "gitlab" && v.Provider != "github" {
		return fmt.Errorf("gitops supports GitLab and GitHub repositories")
	}
	segment := `[A-Za-z0-9_][A-Za-z0-9_.-]*`
	if !matches(`^`+segment+`(/`+segment+`)*$`, g.Repository) || len(g.Repository) > 255 {
		return fmt.Errorf("gitops.repository must be a repository path inside the VCS group")
	}
	if v.Provider == "github" && strings.Contains(g.Repository, "/") {
		return fmt.Errorf("gitops.repository must be a single GitHub repository name")
	}
	if g.Branch != "" && (!matches(`^`+segment+`(/`+segment+`)*$`, g.Branch) || strings.Contains(g.Branch, "..") || strings.HasSuffix(g.Branch, ".lock")) {
		return fmt.Errorf("gitops.branch must be a valid Git branch name")
	}
	if g.Path != "" && (!matches(`^(\.?/?|(\./)?`+segment+`(/`+segment+`)*/?)$`, g.Path)) {
		return fmt.Errorf("gitops.path must be a relative directory without '..'")
	}
	if g.Interval != "" {
		d, err := time.ParseDuration(g.Interval)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			return fmt.Errorf("gitops.interval must be a duration between 1m and 24h")
		}
	}
	return nil
}

// gitOpsRepositoryURL is the clone URL of the organization repository; it
// always lies inside the VCS allow-list <origin>/<groupPath-or-org>/.
func gitOpsRepositoryURL(v *api.VCSSpec, g *api.GitOpsSpec) string {
	return repositoryPrefix(v) + strings.TrimSuffix(g.Repository, ".git") + ".git"
}

// gitOpsPath is spec.gitops.path in the form Flux expects.
func gitOpsPath(g *api.GitOpsSpec) string {
	p := strings.TrimSuffix(strings.TrimPrefix(g.Path, "./"), "/")
	if p == "" || p == "." {
		return gitOpsDefaultPath
	}
	return "./" + path.Clean(p)
}

// GitOpsRules are the only Kubernetes rights of the GitOps identity on the
// control plane, granted in the organization namespace.
func GitOpsRules() []any {
	return []any{rule("openchoreo.dev", GitOpsResources, []string{"get", "list", "create", "update", "patch", "delete"})}
}

// nonprodEnvironments are the environment names developers may bind.
func nonprodEnvironments(o *api.Organization) []string {
	out := []string{}
	for _, e := range o.Spec.Environments {
		if e.Tier == "nonprod" {
			out = append(out, e.Name)
		}
	}
	return out
}

// GitOpsAdmission renders the control plane admission policies and bindings
// that confine the GitOps identity of o to developer objects in the
// organization namespace and to non-production environments. The identity
// is also subject to every organization policy rendered by admission, which
// matches all identities except the operator.
func GitOpsAdmission(o *api.Organization, identity string) []*unstructured.Unstructured {
	who, _ := json.Marshal(identity)
	ns, _ := json.Marshal(o.Name)
	kinds, _ := json.Marshal(GitOpsResources)
	envs := nonprodEnvironments(o)
	envJSON, _ := json.Marshal(envs)
	autoDeployAllowed := len(o.Spec.Environments) > 0 && o.Spec.Environments[0].Tier == "nonprod"
	first := ""
	if len(o.Spec.Environments) > 0 {
		first = o.Spec.Environments[0].Name
	}
	policies := []struct {
		suffix    string
		groups    []string
		versions  []string
		resources []string
		check     M
	}{
		{"gitops-kinds", []string{"*"}, []string{"*"}, []string{"*"}, M{
			"expression": "request.resource.group == 'openchoreo.dev' && request.resource.resource in " + string(kinds) + " && request.namespace == " + string(ns),
			"message":    "The organization repository may manage only projects, components, workloads, resources, their release bindings and secret references in namespace " + o.Name + ".",
			"reason":     "Forbidden",
		}},
		{"gitops-bindings", []string{"openchoreo.dev"}, []string{"v1alpha1"}, gitOpsBindingResources, M{
			"expression": "(object == null || object.spec.environment in " + string(envJSON) + ") && (oldObject == null || oldObject.spec.environment in " + string(envJSON) + ")",
			"message":    "Production goes through change requests: the organization repository may bind only the non-production environments " + strings.Join(envs, ", ") + ".",
			"reason":     "Forbidden",
		}},
		// Data planes resolve references through ClusterSecretStore default,
		// the tier's OpenBao mount. Other planes have other stores, such as
		// the workflow plane's store of operator credentials.
		{"gitops-secretreferences", []string{"openchoreo.dev"}, []string{"v1alpha1"}, []string{"secretreferences"}, M{
			"expression": "object == null || !has(object.spec.targetPlane) || object.spec.targetPlane.kind in ['DataPlane', 'ClusterDataPlane']",
			"message":    "Secret references from the organization repository resolve in data planes only: spec.targetPlane may name a DataPlane or ClusterDataPlane.",
			"reason":     "Forbidden",
		}},
		{"gitops-autodeploy", []string{"openchoreo.dev"}, []string{"v1alpha1"}, []string{"components"}, M{
			"expression": fmt.Sprintf("object == null || !has(object.spec.autoDeploy) || !object.spec.autoDeploy || %t", autoDeployAllowed),
			"message":    "autoDeploy deploys to the first environment " + first + ", which is not non-production; production goes through change requests.",
			"reason":     "Forbidden",
		}},
	}
	var out []*unstructured.Unstructured
	for _, p := range policies {
		name := "aep-" + o.Name + "-" + p.suffix
		out = append(out, obj(admissionAPI, "ValidatingAdmissionPolicy", "", name, M{
			"failurePolicy": "Fail",
			"matchConstraints": M{"resourceRules": []any{M{
				"apiGroups": stringsAny(p.groups), "apiVersions": stringsAny(p.versions),
				"operations": []any{"CREATE", "UPDATE", "DELETE"}, "resources": stringsAny(p.resources),
			}}},
			"matchConditions": []any{M{"name": "gitops-identity", "expression": "request.userInfo.username == " + string(who)}},
			"validations":     []any{p.check},
		}),
			// Unrestricted matchResources: the identity is confined everywhere,
			// not only in the organization namespace.
			obj(admissionAPI, "ValidatingAdmissionPolicyBinding", "", name, M{"policyName": name, "validationActions": []any{"Deny"}}))
	}
	return out
}

// gitOpsError is a failure reported by Flux for the organization repository.
type gitOpsError struct{ reason, message string }

func (e *gitOpsError) Error() string { return e.message }

func gitOpsReason(err error) string {
	var failure *gitOpsError
	if errors.As(err, &failure) {
		return failure.reason
	}
	return ""
}

// gitops delivers the organization repository: it confines the GitOps
// identity on the control plane first, then creates the Flux source and
// Kustomization on the management cluster, and reports the applied revision.
func (s *session) gitops(ctx context.Context) error {
	t, err := s.target(ctx)
	if err != nil {
		return err
	}
	g := s.o.Spec.GitOps
	if g == nil {
		s.gitopsMessage = "Organization repository not configured"
		if err = s.changeGitOps(ctx); err != nil {
			return err
		}
		return s.cleanupGitOps(ctx, t)
	}
	if err = s.controlPlane(ctx); err != nil {
		return err
	}
	v := s.o.Spec.VCS
	read, err := s.vcsReadCredentials(ctx)
	if err != nil {
		return err
	}
	ca, err := s.vcsCA(ctx)
	if err != nil {
		return err
	}
	name := GitOpsName(s.o.Name)
	data := map[string][]byte{"username": []byte(vcsUsername(v.Provider, read)), "password": read["token"]}
	if len(ca) > 0 {
		data["ca.crt"] = ca
	}
	if err = s.r.Management.apply(ctx, s.o, "secrets", secretObject(t.namespace, name, data)); err != nil {
		return err
	}
	// Flux impersonates this account on the control plane. It exists on the
	// management cluster only, without a token, so no credential for the
	// identity can be minted on the control plane.
	sa := obj("v1", "ServiceAccount", t.namespace, name, nil)
	sa.Object["automountServiceAccountToken"] = false
	if err = s.r.Management.apply(ctx, s.o, "serviceaccounts", sa); err != nil {
		return err
	}
	identity := GitOpsIdentity(t.namespace, s.o.Name)
	// Admission before rights, and both before Flux applies anything.
	objects := GitOpsAdmission(s.o, identity)
	for i := 0; i < len(objects); i += 2 {
		if err = s.applyAdmissionPolicy(ctx, objects[i], objects[i+1]); err != nil {
			return err
		}
	}
	role := obj("rbac.authorization.k8s.io/v1", "Role", s.o.Name, gitOpsRole, nil)
	role.Object["rules"] = GitOpsRules()
	if err = s.cp.apply(ctx, s.o, "roles", role); err != nil {
		return err
	}
	binding := obj("rbac.authorization.k8s.io/v1", "RoleBinding", s.o.Name, gitOpsRole, nil)
	binding.Object["roleRef"] = M{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": gitOpsRole}
	binding.Object["subjects"] = []any{M{"kind": "ServiceAccount", "namespace": t.namespace, "name": name}}
	if err = s.cp.apply(ctx, s.o, "rolebindings", binding); err != nil {
		return err
	}
	interval := orDefault(g.Interval, gitOpsDefaultInterval)
	source := obj(sourceAPI, "GitRepository", t.namespace, name, M{
		"interval": interval, "timeout": "60s",
		"url":       gitOpsRepositoryURL(v, g),
		"ref":       M{"branch": orDefault(g.Branch, gitOpsDefaultBranch)},
		"secretRef": M{"name": name},
		"ignore":    GitOpsIgnore,
	})
	if err = s.r.Management.apply(ctx, s.o, "gitrepositories", source); err != nil {
		return err
	}
	if err = s.gitOpsKubeconfig(ctx, t); err != nil {
		return err
	}
	if err = s.r.Management.apply(ctx, s.o, "kustomizations", gitOpsKustomization(t, s.o)); err != nil {
		return err
	}
	// Production entries reach the change service through merge requests.
	if err = s.changeGitOps(ctx); err != nil {
		return err
	}
	return s.gitopsStatus(ctx, t)
}

// gitOpsKustomization applies the repository to the organization namespace
// of the control plane as the GitOps identity. Removed files are pruned;
// deleting the Kustomization itself orphans what it applied.
func gitOpsKustomization(t controlPlaneTarget, o *api.Organization) *unstructured.Unstructured {
	g := o.Spec.GitOps
	name := GitOpsName(o.Name)
	return obj(kustomizeAPI, "Kustomization", t.namespace, name, M{
		"interval":           orDefault(g.Interval, gitOpsDefaultInterval),
		"retryInterval":      "1m",
		"timeout":            "5m",
		"path":               gitOpsPath(g),
		"prune":              true,
		"deletionPolicy":     "Orphan",
		"wait":               false,
		"force":              false,
		"suspend":            g.Suspend,
		"sourceRef":          M{"kind": "GitRepository", "name": name},
		"targetNamespace":    o.Name,
		"serviceAccountName": name,
		"kubeConfig":         M{"secretRef": M{"name": GitOpsKubeconfigName(o.Name), "key": gitOpsKubeconfigKey}},
	})
}

// gitopsStatus turns the Kustomization and its source into the condition.
func (s *session) gitopsStatus(ctx context.Context, t controlPlaneTarget) error {
	name := GitOpsName(s.o.Name)
	k, err := s.r.Management.get(ctx, kustomizeAPI, "kustomizations", t.namespace, name)
	if err != nil {
		return err
	}
	applied, _, _ := unstructured.NestedString(k.Object, "status", "lastAppliedRevision")
	if s.o.Spec.GitOps.Suspend {
		s.gitopsMessage = "Suspended by spec.gitops.suspend; last applied revision " + orDefault(applied, "none")
		return nil
	}
	if src, e := s.r.Management.get(ctx, sourceAPI, "gitrepositories", t.namespace, name); e == nil {
		if status, reason, message := fluxReady(src); status == "False" {
			return &gitOpsError{reason: "SourceFailed", message: "GitRepository " + name + ": " + reason + ": " + message}
		}
	} else if !apierrors.IsNotFound(e) {
		return e
	}
	status, reason, message := fluxReady(k)
	switch {
	case status == "True" && ready(k):
		s.gitopsMessage = "Applied revision " + applied
		return nil
	case status == "False":
		return &gitOpsError{reason: "ReconciliationFailed", message: "Kustomization " + name + ": " + reason + ": " + message}
	}
	return pending("waiting for Kustomization %s/%s to apply the organization repository", t.namespace, name)
}

// fluxReady returns the Ready condition of a Flux object, with the message
// bounded so a long apply error cannot exceed the condition size.
func fluxReady(u *unstructured.Unstructured) (status, reason, message string) {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != "Ready" {
			continue
		}
		status, _ = m["status"].(string)
		reason, _ = m["reason"].(string)
		message, _ = m["message"].(string)
	}
	if len(message) > 1024 {
		message = message[:1024] + "..."
	}
	return status, reason, message
}

// cleanupGitOps removes the organization repository without deleting what
// it applied: the Kustomization is switched to orphan its objects before it
// is deleted, and only then are its source, credential and the identity's
// rights and admission removed. The OpenChoreo objects stay in the
// organization namespace and are managed through the API from then on.
func (s *session) cleanupGitOps(ctx context.Context, t controlPlaneTarget) error {
	name := GitOpsName(s.o.Name)
	owner := string(s.o.UID)
	k, err := s.r.Management.get(ctx, kustomizeAPI, "kustomizations", t.namespace, name)
	switch {
	case err == nil && k.GetLabels()[OwnerLabel] == owner:
		prune, _, _ := unstructured.NestedBool(k.Object, "spec", "prune")
		suspended, _, _ := unstructured.NestedBool(k.Object, "spec", "suspend")
		if prune || !suspended {
			// Flux reads the spec at deletion; an older Flux without
			// deletionPolicy then skips garbage collection as well.
			patch := []byte(`{"spec":{"prune":false,"suspend":true}}`)
			if _, err = s.r.Management.resource(kustomizeAPI, "kustomizations", t.namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "aep-operator"}); err != nil {
				return client404(err)
			}
		}
		if k.GetDeletionTimestamp() == nil {
			if err = s.deleteObject(ctx, s.r.Management, "kustomizations", k); err != nil {
				return err
			}
		}
		return pending("waiting for Kustomization %s/%s to be removed without pruning", t.namespace, name)
	case err != nil && !apierrors.IsNotFound(err):
		return err
	}
	for _, item := range []struct{ av, resource string }{{sourceAPI, "gitrepositories"}, {"v1", "secrets"}, {"v1", "serviceaccounts"}} {
		if err = s.deleteOwnedNamed(ctx, s.r.Management, item.av, item.resource, t.namespace, name); err != nil {
			return err
		}
	}
	if err = s.deleteOwnedNamed(ctx, s.r.Management, "v1", "secrets", t.namespace, GitOpsKubeconfigName(s.o.Name)); err != nil {
		return err
	}
	if s.cp == nil {
		if err = s.controlPlane(ctx); err != nil {
			return err
		}
	}
	// The Role goes last, so its absence means the control plane side is
	// clean and an Organization without a repository costs one request.
	role, err := s.cp.get(ctx, "rbac.authorization.k8s.io/v1", "roles", s.o.Name, gitOpsRole)
	if apierrors.IsNotFound(err) || (err == nil && role.GetLabels()[OwnerLabel] != owner) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, u := range GitOpsAdmission(s.o, "") {
		resource := "validatingadmissionpolicies"
		if u.GetKind() == "ValidatingAdmissionPolicyBinding" {
			resource = "validatingadmissionpolicybindings"
		}
		if err = s.deleteOwnedNamed(ctx, s.cp, admissionAPI, resource, "", u.GetName()); err != nil {
			return err
		}
	}
	if err = s.deleteOwnedNamed(ctx, s.cp, "rbac.authorization.k8s.io/v1", "rolebindings", s.o.Name, gitOpsRole); err != nil {
		return err
	}
	return s.deleteObject(ctx, s.cp, "roles", role)
}

// deleteOwnedNamed deletes one object when it exists and belongs to the
// Organization; it never waits, since none of these objects has finalizers
// that matter to the caller.
func (s *session) deleteOwnedNamed(ctx context.Context, c *Cluster, av, resource, ns, name string) error {
	u, err := c.get(ctx, av, resource, ns, name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if u.GetLabels()[OwnerLabel] != string(s.o.UID) {
		return nil
	}
	return s.deleteObject(ctx, c, resource, u)
}

// client404 ignores a Kustomization that disappeared between get and patch.
func client404(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func matches(pattern, value string) bool { return regexp.MustCompile(pattern).MatchString(value) }
