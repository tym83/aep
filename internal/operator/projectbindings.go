package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// ProjectBindingsCondition reports the ProjectReleaseBindings the operator
// keeps for the first environment of every Project's pipeline.
const ProjectBindingsCondition = "ProjectBindingsReady"

// ProjectBindingLabel marks a ProjectReleaseBinding the operator created for
// the first pipeline environment; together with the organization owner label
// it is the only way a binding becomes operator-managed. Nothing is adopted.
const ProjectBindingLabel = "aep.aenix.io/project-binding"

const projectBindingFirstEnvironment = "first-environment"

// operatorFieldManager is the field manager of every operator write.
const operatorFieldManager = "aep-operator"

// fluxOwnerLabel is set by kustomize-controller on every object it applies.
const fluxOwnerLabel = "kustomize.toolkit.fluxcd.io/name"

// ProjectBindingName names the operator's binding of a project to an environment.
func ProjectBindingName(project, environment string) string {
	return project + "-" + environment
}

// projectBindings makes every Project usable in the first environment of its
// pipeline. OpenChoreo creates the project's data plane namespace only for a
// ProjectReleaseBinding, so without one every component ReleaseBinding in that
// environment fails. The release bound is Project.status.latestRelease, the
// release OpenChoreo's Project controller cuts and maintains; the operator
// waits until that ProjectRelease exists. Production first environments are
// never bound: production changes go through change requests.
func (s *session) projectBindings(ctx context.Context) error {
	ns := s.o.Name
	projects, err := s.cp.list(ctx, ocAPI, "projects", ns)
	if err != nil {
		return err
	}
	if len(projects) == 0 {
		s.projectBindingsMessage = "No projects"
		return nil
	}
	bindings, err := s.cp.list(ctx, ocAPI, "projectreleasebindings", ns)
	if err != nil {
		return err
	}
	byTarget := map[[2]string][]*unstructured.Unstructured{}
	for i := range bindings {
		b := &bindings[i]
		project, _, _ := unstructured.NestedString(b.Object, "spec", "owner", "projectName")
		env, _, _ := unstructured.NestedString(b.Object, "spec", "environment")
		byTarget[[2]string{project, env}] = append(byTarget[[2]string{project, env}], b)
	}
	tiers := map[string]string{}
	for _, e := range s.o.Spec.Environments {
		tiers[e.Name] = e.Tier
	}
	roots := map[string]string{}
	var counts projectBindingCounts
	var errs []error
	slices.SortFunc(projects, func(a, b unstructured.Unstructured) int { return strings.Compare(a.GetName(), b.GetName()) })
	for i := range projects {
		p := &projects[i]
		// OpenChoreo cascades the bindings of a deleted Project.
		if p.GetDeletionTimestamp() != nil {
			continue
		}
		pipeline, _, _ := unstructured.NestedString(p.Object, "spec", "deploymentPipelineRef", "name")
		env, ok := roots[pipeline]
		if !ok {
			env, err = s.pipelineRoot(ctx, pipeline)
			if err != nil {
				errs = append(errs, fmt.Errorf("project %s: %w", p.GetName(), err))
				continue
			}
			roots[pipeline] = env
		}
		if env == "" {
			counts.waiting++
			continue
		}
		if tiers[env] != "nonprod" {
			counts.production++
			continue
		}
		release, _, _ := unstructured.NestedString(p.Object, "status", "latestRelease", "name")
		if release == "" {
			counts.waiting++
			continue
		}
		result, err := s.bindProject(ctx, p.GetName(), env, release, byTarget[[2]string{p.GetName(), env}])
		if err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", p.GetName(), err))
			continue
		}
		counts.add(result)
	}
	s.projectBindingsMessage = counts.String()
	return errors.Join(errs...)
}

type projectBindingResult int

const (
	projectBound projectBindingResult = iota
	projectWaiting
	projectUserManaged
)

type projectBindingCounts struct{ bound, user, waiting, production int }

func (c *projectBindingCounts) add(r projectBindingResult) {
	switch r {
	case projectBound:
		c.bound++
	case projectWaiting:
		c.waiting++
	case projectUserManaged:
		c.user++
	}
}

func (c projectBindingCounts) String() string {
	parts := []string{}
	for _, part := range []struct {
		n    int
		text string
	}{
		{c.bound, "bound to the first environment by the operator"},
		{c.user, "bound by their own ProjectReleaseBinding"},
		{c.waiting, "waiting for a project release"},
		{c.production, "left unbound because the first environment is production"},
	} {
		if part.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", part.n, part.text))
		}
	}
	if len(parts) == 0 {
		return "No projects"
	}
	return "Projects: " + strings.Join(parts, "; ")
}

// pipelineRoot returns the first environment of a DeploymentPipeline: the
// source of a promotion path that no path targets. An empty result means the
// pipeline does not exist yet.
func (s *session) pipelineRoot(ctx context.Context, name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("no deploymentPipelineRef")
	}
	u, err := s.cp.get(ctx, ocAPI, "deploymentpipelines", s.o.Name, name)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	paths, _, _ := unstructured.NestedSlice(u.Object, "spec", "promotionPaths")
	targets := map[string]bool{}
	sources := []string{}
	for _, path := range paths {
		m, _ := path.(map[string]any)
		source, _, _ := unstructured.NestedString(m, "sourceEnvironmentRef", "name")
		sources = append(sources, source)
		list, _, _ := unstructured.NestedSlice(m, "targetEnvironmentRefs")
		for _, t := range list {
			if tm, ok := t.(map[string]any); ok {
				if name, _, _ := unstructured.NestedString(tm, "name"); name != "" {
					targets[name] = true
				}
			}
		}
	}
	roots := []string{}
	for _, source := range sources {
		if source != "" && !targets[source] && !slices.Contains(roots, source) {
			roots = append(roots, source)
		}
	}
	if len(roots) != 1 {
		return "", fmt.Errorf("deployment pipeline %s has %d first environments, want one", name, len(roots))
	}
	return roots[0], nil
}

// bindProject creates the operator's binding of project to env, or moves an
// operator-managed one to release. Any other binding of the pair belongs to
// someone else (a developer, the organization repository, occ) and wins.
func (s *session) bindProject(ctx context.Context, project, env, release string, existing []*unstructured.Unstructured) (projectBindingResult, error) {
	name := ProjectBindingName(project, env)
	ri := s.cp.resource(ocAPI, "projectreleasebindings", s.o.Name)
	if len(existing) > 1 || (len(existing) == 1 && (existing[0].GetName() != name || !s.ownsProjectBinding(existing[0]))) {
		return projectUserManaged, nil
	}
	if len(existing) == 1 {
		b := existing[0]
		if b.GetDeletionTimestamp() != nil {
			return projectWaiting, nil
		}
		if pinned, _, _ := unstructured.NestedString(b.Object, "spec", "projectRelease"); pinned == release {
			return projectBound, nil
		}
		if ok, err := s.projectReleaseExists(ctx, release); !ok || err != nil {
			return projectWaiting, err
		}
		// The resourceVersion precondition loses to a concurrent writer,
		// whose pin is then seen on the next reconcile.
		patch, err := json.Marshal(M{"metadata": M{"resourceVersion": b.GetResourceVersion()}, "spec": M{"projectRelease": release}})
		if err != nil {
			return projectWaiting, err
		}
		if _, err = ri.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: operatorFieldManager}); err != nil {
			return projectWaiting, err
		}
		return projectBound, nil
	}
	if ok, err := s.projectReleaseExists(ctx, release); !ok || err != nil {
		return projectWaiting, err
	}
	u := obj(ocAPI, "ProjectReleaseBinding", s.o.Name, name, M{
		"owner":          M{"projectName": project},
		"environment":    env,
		"mode":           "Manage",
		"projectRelease": release,
	})
	u.SetLabels(map[string]string{OwnerLabel: string(s.o.UID), ProjectBindingLabel: projectBindingFirstEnvironment})
	// Create, never apply: a binding created meanwhile by someone else stays theirs.
	_, err := ri.Create(ctx, u, metav1.CreateOptions{FieldManager: operatorFieldManager})
	if apierrors.IsAlreadyExists(err) {
		return projectUserManaged, nil
	}
	if err != nil {
		return projectWaiting, err
	}
	return projectBound, nil
}

func (s *session) projectReleaseExists(ctx context.Context, name string) (bool, error) {
	_, err := s.cp.get(ctx, ocAPI, "projectreleases", s.o.Name, name)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// ownsProjectBinding reports a binding the operator created and nobody else
// has taken over: it carries the organization and binding labels, Flux does
// not apply it, and no other field manager has written its release pin.
func (s *session) ownsProjectBinding(b *unstructured.Unstructured) bool {
	labels := b.GetLabels()
	if labels[OwnerLabel] != string(s.o.UID) || labels[ProjectBindingLabel] != projectBindingFirstEnvironment || labels[fluxOwnerLabel] != "" {
		return false
	}
	for _, mf := range b.GetManagedFields() {
		if mf.Manager == operatorFieldManager || mf.Subresource != "" || mf.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(mf.FieldsV1.Raw, &fields) != nil {
			return false
		}
		if spec, ok := fields["f:spec"].(map[string]any); ok {
			if _, ok := spec["f:projectRelease"]; ok {
				return false
			}
		}
	}
	return true
}
