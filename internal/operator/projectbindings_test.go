package operator

import (
	"context"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func projectBindingSession(o *api.Organization, objects ...runtime.Object) *session {
	listKinds := map[schema.GroupVersionResource]string{
		gvr(ocAPI, "projects"):               "ProjectList",
		gvr(ocAPI, "projectreleasebindings"): "ProjectReleaseBindingList",
		gvr(ocAPI, "projectreleases"):        "ProjectReleaseList",
		gvr(ocAPI, "deploymentpipelines"):    "DeploymentPipelineList",
	}
	objects = append(objects, obj(ocAPI, "DeploymentPipeline", o.Name, "default", Pipeline(o)))
	cp := &Cluster{Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)}
	return &session{o: o, cp: cp, r: &Reconciler{}}
}

func testProject(name, release string) *unstructured.Unstructured {
	p := obj(ocAPI, "Project", "acme", name, M{"deploymentPipelineRef": M{"name": "default"}, "type": M{"kind": "ClusterProjectType", "name": "default"}})
	if release != "" {
		p.Object["status"] = M{"latestRelease": M{"name": release, "hash": "h"}}
	}
	return p
}

func testRelease(name, project string) *unstructured.Unstructured {
	return obj(ocAPI, "ProjectRelease", "acme", name, M{"owner": M{"projectName": project}})
}

func testBinding(name, project, env, release string, labels map[string]string) *unstructured.Unstructured {
	b := obj(ocAPI, "ProjectReleaseBinding", "acme", name, M{"owner": M{"projectName": project}, "environment": env, "mode": "Manage", "projectRelease": release})
	b.SetLabels(labels)
	return b
}

func operatorBindingLabels(o *api.Organization) map[string]string {
	return map[string]string{OwnerLabel: string(o.UID), ProjectBindingLabel: projectBindingFirstEnvironment}
}

func getBinding(t *testing.T, s *session, name string) *unstructured.Unstructured {
	t.Helper()
	b, err := s.cp.get(context.Background(), ocAPI, "projectreleasebindings", "acme", name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func countBindings(t *testing.T, s *session) int {
	t.Helper()
	l, err := s.cp.list(context.Background(), ocAPI, "projectreleasebindings", "acme")
	if err != nil {
		t.Fatal(err)
	}
	return len(l)
}

func TestProjectBindingCreatedForNonprodFirstEnvironment(t *testing.T) {
	o := organization()
	s := projectBindingSession(o, testProject("logdemo", "logdemo-abc"), testRelease("logdemo-abc", "logdemo"), testProject("fresh", ""))
	if err := s.projectBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := getBinding(t, s, "logdemo-dev")
	spec := b.Object["spec"].(map[string]any)
	if spec["environment"] != "dev" || spec["mode"] != "Manage" || spec["projectRelease"] != "logdemo-abc" || spec["owner"].(map[string]any)["projectName"] != "logdemo" {
		t.Fatalf("binding spec %v", spec)
	}
	if b.GetLabels()[OwnerLabel] != "org-uid" || b.GetLabels()[ProjectBindingLabel] != projectBindingFirstEnvironment {
		t.Fatalf("binding labels %v", b.GetLabels())
	}
	if countBindings(t, s) != 1 {
		t.Fatal("a project without a release must not be bound")
	}
	if !strings.Contains(s.projectBindingsMessage, "1 bound") || !strings.Contains(s.projectBindingsMessage, "1 waiting") {
		t.Fatalf("message %q", s.projectBindingsMessage)
	}
}

func TestProjectBindingWaitsForTheReleaseObject(t *testing.T) {
	s := projectBindingSession(organization(), testProject("logdemo", "logdemo-abc"))
	if err := s.projectBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if countBindings(t, s) != 0 {
		t.Fatal("bound a ProjectRelease that does not exist")
	}
}

func TestProjectBindingSkipsProductionFirstEnvironment(t *testing.T) {
	o := organization()
	// Admission keeps the operator's pipeline rooted in nonprod; a pipeline
	// rooted in production must still never be bound.
	o.Spec.Environments = []api.Environment{{Name: "prod", Tier: "prod"}, {Name: "dev", Tier: "nonprod"}}
	s := projectBindingSession(o, testProject("logdemo", "logdemo-abc"), testRelease("logdemo-abc", "logdemo"))
	if err := s.projectBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if countBindings(t, s) != 0 {
		t.Fatal("created a production binding")
	}
	if !strings.Contains(s.projectBindingsMessage, "production") {
		t.Fatalf("message %q", s.projectBindingsMessage)
	}
}

func TestProjectBindingFollowsNewReleaseOnlyWhenOwned(t *testing.T) {
	o := organization()
	s := projectBindingSession(o,
		testProject("logdemo", "logdemo-new"), testRelease("logdemo-new", "logdemo"),
		testBinding("logdemo-dev", "logdemo", "dev", "logdemo-old", operatorBindingLabels(o)))
	if err := s.projectBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := getBinding(t, s, "logdemo-dev").Object["spec"].(map[string]any)["projectRelease"]; got != "logdemo-new" {
		t.Fatalf("owned binding pins %v", got)
	}
}

func TestProjectBindingLeavesUserBindings(t *testing.T) {
	o := organization()
	pinnedElsewhere := testBinding("pinned-dev", "pinned", "dev", "pinned-old", operatorBindingLabels(o))
	pinnedElsewhere.SetManagedFields([]metav1.ManagedFieldsEntry{
		{Manager: operatorFieldManager, Operation: metav1.ManagedFieldsOperationUpdate, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:projectRelease":{}}}`)}},
		{Manager: "openchoreo-api", Operation: metav1.ManagedFieldsOperationUpdate, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:projectRelease":{}}}`)}},
	})
	flux := operatorBindingLabels(o)
	flux[fluxOwnerLabel] = "aep-gitops-acme"
	s := projectBindingSession(o,
		// Unlabelled, as from the organization repository or kubectl.
		testProject("gitopsdemo", "gitopsdemo-new"), testRelease("gitopsdemo-new", "gitopsdemo"),
		testBinding("gitopsdemo-dev", "gitopsdemo", "dev", "gitopsdemo-old", nil),
		// Another name for the same project and environment.
		testProject("other", "other-new"), testRelease("other-new", "other"),
		testBinding("other-development", "other", "dev", "other-old", nil),
		// Promoted by someone else after the operator created it.
		testProject("pinned", "pinned-new"), testRelease("pinned-new", "pinned"), pinnedElsewhere,
		// Applied over the operator's binding by Flux.
		testProject("fluxed", "fluxed-new"), testRelease("fluxed-new", "fluxed"),
		testBinding("fluxed-dev", "fluxed", "dev", "fluxed-old", flux),
		// Labelled for another organization.
		testProject("foreign", "foreign-new"), testRelease("foreign-new", "foreign"),
		testBinding("foreign-dev", "foreign", "dev", "foreign-old", map[string]string{OwnerLabel: "other-uid", ProjectBindingLabel: projectBindingFirstEnvironment}),
	)
	if err := s.projectBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, release := range map[string]string{"gitopsdemo-dev": "gitopsdemo-old", "other-development": "other-old", "pinned-dev": "pinned-old", "fluxed-dev": "fluxed-old", "foreign-dev": "foreign-old"} {
		if got := getBinding(t, s, name).Object["spec"].(map[string]any)["projectRelease"]; got != release {
			t.Fatalf("%s changed to %v", name, got)
		}
	}
	if countBindings(t, s) != 5 {
		t.Fatal("created a binding next to a user binding")
	}
	if !strings.Contains(s.projectBindingsMessage, "5 bound by their own") {
		t.Fatalf("message %q", s.projectBindingsMessage)
	}
}

func TestProjectBindingIgnoresDeletingProject(t *testing.T) {
	o := organization()
	deleting := testProject("logdemo", "logdemo-new")
	now := metav1.Now()
	deleting.SetDeletionTimestamp(&now)
	deleting.SetFinalizers([]string{"openchoreo.dev/project-cleanup"})
	gone := testProject("gone", "gone-new")
	gone.SetDeletionTimestamp(&now)
	gone.SetFinalizers([]string{"openchoreo.dev/project-cleanup"})
	s := projectBindingSession(o, deleting, testRelease("logdemo-new", "logdemo"),
		testBinding("logdemo-dev", "logdemo", "dev", "logdemo-old", operatorBindingLabels(o)),
		gone, testRelease("gone-new", "gone"))
	if err := s.projectBindings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := getBinding(t, s, "logdemo-dev").Object["spec"].(map[string]any)["projectRelease"]; got != "logdemo-old" {
		t.Fatalf("binding of a deleting project moved to %v", got)
	}
	if countBindings(t, s) != 1 {
		t.Fatal("recreated a binding for a deleting project")
	}
}

func TestPipelineRootRequiresOneFirstEnvironment(t *testing.T) {
	o := organization()
	s := projectBindingSession(o)
	if root, err := s.pipelineRoot(context.Background(), "default"); err != nil || root != "dev" {
		t.Fatalf("root %q err %v", root, err)
	}
	if root, err := s.pipelineRoot(context.Background(), "missing"); err != nil || root != "" {
		t.Fatalf("missing pipeline root %q err %v", root, err)
	}
}

func TestProjectBindingsStepFollowsGitOps(t *testing.T) {
	steps := organizationStepPolicy(organization(), (&session{}).steps())
	gitops, bindings := -1, -1
	for i, step := range steps {
		switch step.name {
		case GitOpsCondition:
			gitops = i
		case ProjectBindingsCondition:
			bindings = i
			if !step.nonBlocking {
				t.Fatal("project bindings must not block the Organization")
			}
		}
	}
	if gitops < 0 || bindings != gitops+1 {
		t.Fatalf("GitOpsReady at %d, ProjectBindingsReady at %d", gitops, bindings)
	}
}
