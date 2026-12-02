package operator

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/crdcheck"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/clientcmd"
)

const gitopsCPNamespace = "tenant-aep-cp"

func gitopsOrg() *api.Organization {
	o := organization()
	o.Spec.Environments = []api.Environment{{Name: "dev", Tier: "nonprod", ChangeModel: "none"}, {Name: "stage", Tier: "nonprod", ChangeModel: "none"}, {Name: "prod", Tier: "prod", ChangeModel: "required"}}
	o.Spec.VCS = &api.VCSSpec{Provider: "gitlab", URL: "https://git.example.org", GroupPath: "engineering/acme", CredentialsSecretRef: api.SecretNameReference{Name: "acme-vcs"}, ReadCredentialsSecretRef: api.SecretNameReference{Name: "acme-vcs-read"}}
	o.Spec.GitOps = &api.GitOpsSpec{Repository: "openchoreo"}
	return o
}

func TestValidateGitOps(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*api.Organization)
		ok   bool
	}{
		{"defaults", func(*api.Organization) {}, true},
		{"subgroup path branch interval", func(o *api.Organization) {
			o.Spec.GitOps = &api.GitOpsSpec{Repository: "apps/openchoreo", Branch: "release/1.x", Path: "./envs/dev", Interval: "10m"}
		}, true},
		{"no vcs", func(o *api.Organization) { o.Spec.VCS = nil }, false},
		{"gitea", func(o *api.Organization) { o.Spec.VCS.Provider = "gitea" }, false},
		{"github nested", func(o *api.Organization) {
			o.Spec.VCS.Provider, o.Spec.VCS.GroupPath, o.Spec.VCS.Org = "github", "", "acme"
			o.Spec.GitOps.Repository = "a/b"
		}, false},
		{"traversal", func(o *api.Organization) { o.Spec.GitOps.Repository = "../other/repo" }, false},
		{"absolute url", func(o *api.Organization) { o.Spec.GitOps.Repository = "https://evil.example/x" }, false},
		{"branch dots", func(o *api.Organization) { o.Spec.GitOps.Branch = "a..b" }, false},
		{"path escape", func(o *api.Organization) { o.Spec.GitOps.Path = "./../x" }, false},
		{"absolute path", func(o *api.Organization) { o.Spec.GitOps.Path = "/etc" }, false},
		{"interval too short", func(o *api.Organization) { o.Spec.GitOps.Interval = "10s" }, false},
		{"interval too long", func(o *api.Organization) { o.Spec.GitOps.Interval = "25h" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := gitopsOrg()
			tc.edit(o)
			if err := validateGitOps(o); (err == nil) != tc.ok {
				t.Fatalf("validateGitOps = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

// The CRD enforces the same contract at admission, so an invalid repository
// never reaches the operator.
func TestGitOpsCRDSchema(t *testing.T) {
	v, err := crdcheck.Load("../../config/crd/aep.aenix.io_organizations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	convert := func(o *api.Organization) map[string]any {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		if err != nil {
			t.Fatal(err)
		}
		u["apiVersion"], u["kind"] = "aep.aenix.io/v1alpha1", "Organization"
		delete(u, "status")
		return u
	}
	o := gitopsOrg()
	o.Spec.GitOps = &api.GitOpsSpec{Repository: "apps/openchoreo", Branch: "main", Path: "./", Interval: "5m"}
	if err := v.Validate(convert(o), nil); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*api.Organization){
		"no vcs":    func(o *api.Organization) { o.Spec.VCS = nil },
		"traversal": func(o *api.Organization) { o.Spec.GitOps.Repository = "../x" },
		"github nested": func(o *api.Organization) {
			o.Spec.VCS.Provider, o.Spec.VCS.GroupPath, o.Spec.VCS.Org = "github", "", "acme"
		},
		"gitea": func(o *api.Organization) {
			o.Spec.VCS.Provider, o.Spec.VCS.GroupPath, o.Spec.VCS.Org = "gitea", "", "acme"
		},
		"branch lock":    func(o *api.Organization) { o.Spec.GitOps.Branch = "main.lock" },
		"path escape":    func(o *api.Organization) { o.Spec.GitOps.Path = "../x" },
		"bad interval":   func(o *api.Organization) { o.Spec.GitOps.Interval = "soon" },
		"no repository":  func(o *api.Organization) { o.Spec.GitOps.Repository = "" },
		"branch leading": func(o *api.Organization) { o.Spec.GitOps.Branch = "-x" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := o.DeepCopy()
			edit(bad)
			if err := v.Validate(convert(bad), nil); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestGitOpsRepositoryURLAndPath(t *testing.T) {
	o := gitopsOrg()
	if got := gitOpsRepositoryURL(o.Spec.VCS, &api.GitOpsSpec{Repository: "apps/openchoreo.git"}); got != "https://git.example.org/engineering/acme/apps/openchoreo.git" {
		t.Fatal(got)
	}
	for in, want := range map[string]string{"": "./", ".": "./", "./": "./", "envs/dev/": "./envs/dev", "./envs/dev": "./envs/dev"} {
		if got := gitOpsPath(&api.GitOpsSpec{Path: in}); got != want {
			t.Errorf("path %q = %q, want %q", in, got, want)
		}
	}
}

// The GitOps identity holds rights on developer kinds and secret references
// only: no platform objects, roles, status or anything outside OpenChoreo.
func TestGitOpsRulesLeastPrivilege(t *testing.T) {
	rules := GitOpsRules()
	if len(rules) != 1 {
		t.Fatalf("rules: %v", rules)
	}
	r := rules[0].(M)
	if !slices.Equal(r["apiGroups"].([]any), []any{"openchoreo.dev"}) {
		t.Fatal(r)
	}
	for _, res := range r["resources"].([]any) {
		name := res.(string)
		if strings.Contains(name, "*") || strings.Contains(name, "/") || slices.Contains([]string{"authzroles", "authzrolebindings", "environments", "dataplanes", "deploymentpipelines", "componentreleases", "workflowruns", "componenttypes", "traits", "workflows"}, name) {
			t.Errorf("GitOps identity may write %s", name)
		}
	}
	if slices.Contains(r["verbs"].([]any), any("*")) || slices.Contains(r["verbs"].([]any), any("escalate")) || slices.Contains(r["verbs"].([]any), any("impersonate")) {
		t.Fatal(r)
	}
}

// admit evaluates the GitOps policies for one request as the API server does.
func admit(t *testing.T, policies []*unstructured.Unstructured, request M, object, oldObject any) []string {
	t.Helper()
	denied, err := crdcheck.Admit(policies, request, object, oldObject)
	if err != nil {
		t.Fatal(err)
	}
	return denied
}

func gitopsRequest(identity, op, ns, resource string) M {
	return M{"operation": op, "namespace": ns, "userInfo": M{"username": identity}, "resource": M{"group": "openchoreo.dev", "version": "v1alpha1", "resource": resource}}
}

// Production protection: whatever the repository contains, the GitOps
// identity cannot create, change or delete a binding of a production
// environment, nor any object outside the developer kinds and namespace.
func TestGitOpsAdmissionProtectsProduction(t *testing.T) {
	o := gitopsOrg()
	identity := GitOpsIdentity(gitopsCPNamespace, o.Name)
	policies := GitOpsAdmission(o, identity)
	binding := func(env string) M {
		return M{"metadata": M{"name": "checkout-" + env, "namespace": "acme"}, "spec": M{"environment": env, "owner": M{"projectName": "payments", "componentName": "checkout"}}}
	}
	for _, resource := range gitOpsBindingResources {
		for _, tc := range []struct {
			op       string
			obj, old any
			allowed  bool
		}{
			{"CREATE", binding("dev"), nil, true},
			{"CREATE", binding("stage"), nil, true},
			{"UPDATE", binding("dev"), binding("dev"), true},
			{"DELETE", nil, binding("stage"), true},
			{"CREATE", binding("prod"), nil, false},
			{"UPDATE", binding("prod"), binding("prod"), false},
			{"UPDATE", binding("dev"), binding("prod"), false},
			{"DELETE", nil, binding("prod"), false},
			{"CREATE", binding("unknown"), nil, false},
		} {
			denied := admit(t, policies, gitopsRequest(identity, tc.op, "acme", resource), tc.obj, tc.old)
			if (len(denied) == 0) != tc.allowed {
				t.Errorf("%s %s %v/%v: denied=%v, want allowed=%v", tc.op, resource, tc.obj, tc.old, denied, tc.allowed)
			}
			if !tc.allowed && !strings.Contains(strings.Join(denied, " "), "change requests") {
				t.Errorf("denial does not point to change requests: %v", denied)
			}
		}
	}
	// Other identities, such as the OpenChoreo API acting for the change
	// controller, are not matched by these policies.
	if denied := admit(t, policies, gitopsRequest("system:serviceaccount:openchoreo-control-plane:openchoreo-api", "CREATE", "acme", "releasebindings"), binding("prod"), nil); len(denied) > 0 {
		t.Fatalf("policy matched another identity: %v", denied)
	}
	for _, tc := range []struct{ group, resource, ns string }{
		{"openchoreo.dev", "environments", "acme"},
		{"openchoreo.dev", "authzrolebindings", "acme"},
		{"openchoreo.dev", "components", "other"},
		{"", "secrets", "acme"},
		{"rbac.authorization.k8s.io", "rolebindings", "acme"},
	} {
		req := gitopsRequest(identity, "CREATE", tc.ns, tc.resource)
		req["resource"].(M)["group"] = tc.group
		if denied := admit(t, policies, req, M{"metadata": M{"name": "x"}, "spec": M{}}, nil); len(denied) == 0 {
			t.Errorf("GitOps identity may create %s %s in %s", tc.group, tc.resource, tc.ns)
		}
	}
	for _, resource := range GitOpsResources {
		if resource == "components" || slices.Contains(gitOpsBindingResources, resource) {
			continue
		}
		if denied := admit(t, policies, gitopsRequest(identity, "CREATE", "acme", resource), M{"metadata": M{"name": "x"}, "spec": M{}}, nil); len(denied) > 0 {
			t.Errorf("%s denied: %v", resource, denied)
		}
	}
	// Secret references resolve in data planes only; the workflow plane's
	// store holds operator credentials.
	reference := func(target M) M {
		spec := M{"template": M{}, "data": []any{M{"secretKey": "password", "remoteRef": M{"key": "db", "property": "password"}}}}
		if target != nil {
			spec["targetPlane"] = target
		}
		return M{"metadata": M{"name": "db"}, "spec": spec}
	}
	for _, tc := range []struct {
		target  M
		allowed bool
	}{
		{nil, true},
		{M{"kind": "DataPlane", "name": "dev"}, true},
		{M{"kind": "ClusterDataPlane", "name": "shared"}, true},
		{M{"kind": "WorkflowPlane", "name": "nonprod"}, false},
		{M{"kind": "ClusterWorkflowPlane", "name": "default"}, false},
		{M{"kind": "ObservabilityPlane", "name": "default"}, false},
	} {
		denied := admit(t, policies, gitopsRequest(identity, "CREATE", "acme", "secretreferences"), reference(tc.target), nil)
		if (len(denied) == 0) != tc.allowed {
			t.Errorf("secret reference with target %v: denied %v, want allowed=%v", tc.target, denied, tc.allowed)
		}
	}
	if denied := admit(t, policies, gitopsRequest(identity, "UPDATE", "acme", "secretreferences"), reference(M{"kind": "WorkflowPlane", "name": "nonprod"}), reference(nil)); len(denied) == 0 {
		t.Error("an update retargeted a secret reference to the workflow plane")
	}
	component := func(autoDeploy bool) M { return M{"spec": M{"autoDeploy": autoDeploy}} }
	if denied := admit(t, policies, gitopsRequest(identity, "CREATE", "acme", "components"), component(true), nil); len(denied) > 0 {
		t.Fatalf("autoDeploy to nonprod dev denied: %v", denied)
	}
	// When the first environment is production, autoDeploy would deploy there.
	o.Spec.Environments = []api.Environment{{Name: "prod", Tier: "prod", ChangeModel: "required"}, {Name: "dev", Tier: "nonprod", ChangeModel: "none"}}
	policies = GitOpsAdmission(o, identity)
	if denied := admit(t, policies, gitopsRequest(identity, "CREATE", "acme", "components"), component(true), nil); len(denied) == 0 {
		t.Fatal("autoDeploy into production admitted")
	}
	if denied := admit(t, policies, gitopsRequest(identity, "CREATE", "acme", "components"), component(false), nil); len(denied) > 0 {
		t.Fatalf("component without autoDeploy denied: %v", denied)
	}
}

const gitopsSourceKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: aepcp
  cluster:
    server: https://kubernetes-aepcp.tenant-aep-cp.svc:6443
    certificate-authority-data: Q0E=
users:
- name: admin
  user:
    token: secret-token
contexts:
- name: aepcp
  context: {cluster: aepcp, user: admin}
current-context: aepcp
`

func gitopsSession(o *api.Organization) (*session, *dynamicfake.FakeDynamicClient, *dynamicfake.FakeDynamicClient) {
	kubeconfig := secretObject(gitopsCPNamespace, "kubernetes-aepcp-admin-kubeconfig", map[string][]byte{"super-admin.svc": []byte(gitopsSourceKubeconfig)})
	service := obj("v1", "Service", gitopsCPNamespace, "kubernetes-aepcp", M{"clusterIP": "10.96.3.226"})
	mgmt := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), kubeconfig, service)
	cp := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	read := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "acme-vcs-read", Namespace: "aep-system", Labels: map[string]string{OwnerLabel: "acme"}}, Data: map[string][]byte{"token": []byte("read-token")}}
	s := &session{o: o, r: &Reconciler{Management: &Cluster{Dynamic: mgmt, Kube: kubefake.NewSimpleClientset(read)}, Options: Options{Namespace: "aep-system"}}, cp: &Cluster{Dynamic: cp}, resolved: &controlPlaneTarget{namespace: gitopsCPNamespace, cluster: "aepcp"}, tiers: map[string]*Cluster{}}
	return s, mgmt, cp
}

func TestGitOpsDelivery(t *testing.T) {
	ctx := context.Background()
	o := gitopsOrg()
	o.Spec.GitOps = &api.GitOpsSpec{Repository: "apps/openchoreo", Branch: "develop", Path: "envs/dev", Interval: "2m"}
	s, mgmt, cp := gitopsSession(o)
	if err := s.gitops(ctx); err == nil || !strings.Contains(err.Error(), "waiting for Kustomization") {
		t.Fatalf("first pass: %v", err)
	}
	// Admission is in force before the identity receives any right.
	var order []string
	for _, a := range cp.Actions() {
		if a.GetVerb() == "create" {
			order = append(order, a.GetResource().Resource)
		}
	}
	if len(order) != 10 || order[8] != "roles" || order[9] != "rolebindings" {
		t.Fatalf("control plane creation order: %v", order)
	}
	name := GitOpsName("acme")
	get := func(c *dynamicfake.FakeDynamicClient, av, resource, ns, n string) *unstructured.Unstructured {
		u, err := c.Resource(gvr(av, resource)).Namespace(ns).Get(ctx, n, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if u.GetLabels()[OwnerLabel] != "org-uid" {
			t.Fatalf("%s %s not owned", resource, n)
		}
		return u
	}
	binding := get(cp, "rbac.authorization.k8s.io/v1", "rolebindings", "acme", gitOpsRole)
	subject := binding.Object["subjects"].([]any)[0].(M)
	if subject["namespace"] != gitopsCPNamespace || subject["name"] != name || subject["kind"] != "ServiceAccount" {
		t.Fatal(subject)
	}
	sa := get(mgmt, "v1", "serviceaccounts", gitopsCPNamespace, name)
	if sa.Object["automountServiceAccountToken"] != false {
		t.Fatal("GitOps ServiceAccount mounts a token")
	}
	secret := get(mgmt, "v1", "secrets", gitopsCPNamespace, name)
	if _, ok := secret.Object["data"].(M)["password"]; !ok {
		t.Fatal("credential Secret has no password")
	}
	source := get(mgmt, sourceAPI, "gitrepositories", gitopsCPNamespace, name)
	for path, want := range map[string]string{"url": "https://git.example.org/engineering/acme/apps/openchoreo.git", "interval": "2m"} {
		if got, _, _ := unstructured.NestedString(source.Object, "spec", path); got != want {
			t.Errorf("GitRepository %s = %q, want %q", path, got, want)
		}
	}
	if got, _, _ := unstructured.NestedString(source.Object, "spec", "ref", "branch"); got != "develop" {
		t.Error(got)
	}
	if got, _, _ := unstructured.NestedString(source.Object, "spec", "ignore"); !strings.Contains(got, "\n/production/\n") || !strings.Contains(got, "/**/.git/") {
		t.Errorf("GitRepository ignore %q does not exclude production/", got)
	}
	k := get(mgmt, kustomizeAPI, "kustomizations", gitopsCPNamespace, name)
	for _, check := range []struct {
		path []string
		want any
	}{
		{[]string{"spec", "targetNamespace"}, "acme"},
		{[]string{"spec", "serviceAccountName"}, name},
		{[]string{"spec", "path"}, "./envs/dev"},
		{[]string{"spec", "prune"}, true},
		{[]string{"spec", "deletionPolicy"}, "Orphan"},
		{[]string{"spec", "kubeConfig", "secretRef", "name"}, GitOpsKubeconfigName("acme")},
		{[]string{"spec", "kubeConfig", "secretRef", "key"}, "value"},
		{[]string{"spec", "sourceRef", "name"}, name},
	} {
		got, _, _ := unstructured.NestedFieldNoCopy(k.Object, check.path...)
		if got != check.want {
			t.Errorf("%v = %v, want %v", check.path, got, check.want)
		}
	}
	// kustomize-controller runs on the host network in Cozystack and cannot
	// resolve Service names: the derived kubeconfig dials the ClusterIP and
	// verifies the certificate against the Service host name.
	derived := get(mgmt, "v1", "secrets", gitopsCPNamespace, GitOpsKubeconfigName("acme"))
	encoded, _, _ := unstructured.NestedString(derived.Object, "data", "value")
	raw, _ := base64.StdEncoding.DecodeString(encoded)
	cfg, loadErr := clientcmd.Load(raw)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if c := cfg.Clusters["aepcp"]; c.Server != "https://10.96.3.226:6443" || c.TLSServerName != "kubernetes-aepcp.tenant-aep-cp.svc" || string(c.CertificateAuthorityData) != "CA" {
		t.Fatalf("derived cluster %+v", c)
	}
	if cfg.AuthInfos["admin"].Token != "secret-token" {
		t.Fatal("derived kubeconfig lost the credential")
	}
	// The Kustomization's Ready condition and revision become the condition.
	k.Object["status"] = M{"lastAppliedRevision": "develop@sha1:abc", "observedGeneration": int64(0), "conditions": []any{M{"type": "Ready", "status": "True", "reason": "ReconciliationSucceeded"}}}
	if _, err := mgmt.Resource(gvr(kustomizeAPI, "kustomizations")).Namespace(gitopsCPNamespace).Update(ctx, k, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The fake client cannot server-side apply an existing object, so the
	// later passes check the status step alone.
	target := *s.resolved
	if err := s.gitopsStatus(ctx, target); err != nil || s.gitopsMessage != "Applied revision develop@sha1:abc" {
		t.Fatalf("%v %q", err, s.gitopsMessage)
	}
	// A rejected production binding surfaces as the Kustomization failure.
	k = get(mgmt, kustomizeAPI, "kustomizations", gitopsCPNamespace, name)
	k.Object["status"] = M{"conditions": []any{M{"type": "Ready", "status": "False", "reason": "ReconciliationFailed", "message": "ReleaseBinding/acme/checkout-prod dry-run failed: Production goes through change requests"}}}
	if _, err := mgmt.Resource(gvr(kustomizeAPI, "kustomizations")).Namespace(gitopsCPNamespace).Update(ctx, k, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	err := s.gitopsStatus(ctx, target)
	if err == nil || gitOpsReason(err) != "ReconciliationFailed" || !strings.Contains(err.Error(), "change requests") {
		t.Fatalf("%v", err)
	}
}

// Removing spec.gitops orphans the applied objects: the Kustomization stops
// pruning before it is deleted, and the identity loses its rights only after
// Flux no longer uses it.
func TestGitOpsRemovalOrphans(t *testing.T) {
	ctx := context.Background()
	o := gitopsOrg()
	s, mgmt, cp := gitopsSession(o)
	if err := s.gitops(ctx); err == nil {
		t.Fatal("expected pending")
	}
	o.Spec.GitOps = nil
	mgmt.ClearActions()
	cp.ClearActions()
	if err := s.gitops(ctx); err == nil || !strings.Contains(err.Error(), "without pruning") {
		t.Fatalf("%v", err)
	}
	name := GitOpsName("acme")
	var patched, deleted bool
	for _, a := range mgmt.Actions() {
		switch {
		case a.GetVerb() == "patch" && a.GetResource().Resource == "kustomizations":
			patched = !deleted
		case a.GetVerb() == "delete":
			if a.GetResource().Resource != "kustomizations" || !patched {
				t.Fatalf("deleted %s before the Kustomization stopped pruning", a.GetResource().Resource)
			}
			deleted = true
		}
	}
	if !patched || !deleted {
		t.Fatal("Kustomization not switched to orphan and deleted")
	}
	if len(cp.Actions()) != 0 {
		t.Fatal("control plane rights revoked while Flux may still apply")
	}
	if _, err := mgmt.Resource(gvr(kustomizeAPI, "kustomizations")).Namespace(gitopsCPNamespace).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Kustomization still present: %v", err)
	}
	if err := s.gitops(ctx); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		c              *dynamicfake.FakeDynamicClient
		av, res, ns, n string
	}{
		{mgmt, sourceAPI, "gitrepositories", gitopsCPNamespace, name},
		{mgmt, "v1", "secrets", gitopsCPNamespace, name},
		{mgmt, "v1", "serviceaccounts", gitopsCPNamespace, name},
		{cp, "rbac.authorization.k8s.io/v1", "roles", "acme", gitOpsRole},
		{cp, "rbac.authorization.k8s.io/v1", "rolebindings", "acme", gitOpsRole},
		{cp, admissionAPI, "validatingadmissionpolicies", "", "aep-acme-gitops-bindings"},
	} {
		if _, err := check.c.Resource(gvr(check.av, check.res)).Namespace(check.ns).Get(ctx, check.n, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s %s remains: %v", check.res, check.n, err)
		}
	}
	// Nothing configured, nothing left: one control plane read per pass.
	cp.ClearActions()
	if err := s.gitops(ctx); err != nil || len(cp.Actions()) != 1 {
		t.Fatalf("%v %v", err, cp.Actions())
	}
}
