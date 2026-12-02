package operator

import (
	"context"
	"encoding/json"
	"errors"
	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/crdcheck"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
)

func sreAgentSpec() *api.SREAgentSpec {
	return &api.SREAgentSpec{SecretName: "sre-runtime", LLM: api.SREAgentLLM{BaseURL: "https://llm.example", ModelName: "model"}}
}
func sreAgentOptions() Options {
	return Options{Namespace: "aep-system", KeycloakURL: "https://id.example.org", KeycloakRealm: "aep", SREAgentChartName: DefaultSREAgentChart, SREAgentChartVersion: "0.4.0", SREAgentChartSourceKind: "HelmRepository", SREAgentChartSourceName: "aep", SREAgentChartSourceNamespace: "aep-gitops", SREAgentMCPURL: "https://mcp.example/mcp", SREAgentIssuer: "https://id.example.org/realms/aep", SREAgentAudience: "sre-agent", SREAgentJWKSURL: "https://id.example.org/realms/aep/protocol/openid-connect/certs", MCPRelease: "cozystack-mcp", MCPNamespace: "aep-system"}
}
func sreAgentSession(t *testing.T) *session {
	t.Helper()
	s := integrationSession(t)
	opt := sreAgentOptions()
	s.r.Options = opt
	s.o.Spec.SREAgent = sreAgentSpec()
	// A server-side apply of the spec keeps the status helm-controller wrote;
	// the fake's apply replaces the whole object.
	d := s.r.Management.Dynamic.(*dynamicfake.FakeDynamicClient)
	d.PrependReactor("patch", "helmreleases", func(a ktesting.Action) (bool, runtime.Object, error) {
		p := a.(ktesting.PatchAction)
		u := &unstructured.Unstructured{}
		if e := json.Unmarshal(p.GetPatch(), &u.Object); e != nil {
			return true, nil, e
		}
		old, e := d.Tracker().Get(p.GetResource(), p.GetNamespace(), p.GetName())
		if e != nil {
			return true, nil, e
		}
		if status, ok := old.(*unstructured.Unstructured).Object["status"]; ok {
			u.Object["status"] = status
		}
		return true, u, d.Tracker().Update(p.GetResource(), u, p.GetNamespace())
	})
	return s
}

func setSREHelmReady(t *testing.T, s *session, status, reason, message string) {
	t.Helper()
	ctx := context.Background()
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", "aep-acme", "sre-agent")
	if err != nil {
		t.Fatal(err)
	}
	hr.Object["status"] = M{"observedGeneration": hr.GetGeneration(), "conditions": []any{M{"type": "Ready", "status": status, "reason": reason, "message": message}}}
	if _, err = s.r.Management.resource(helmAPI, "helmreleases", "aep-acme").Update(ctx, hr, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestSREAgentLifecycle(t *testing.T) {
	s := sreAgentSession(t)
	ctx := context.Background()
	var waiting *pendingError
	if err := s.sreAgent(ctx); !errors.As(err, &waiting) {
		t.Fatalf("installing: %v", err)
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme")
	if err != nil || ns.GetLabels()[OwnerLabel] != "org-uid" || ns.GetLabels()[SREAgentLabel] != "" {
		t.Fatal("namespace", err)
	}
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", "aep-acme", "sre-agent")
	if err != nil || hr.GetLabels()[OwnerLabel] != "org-uid" {
		t.Fatal("helmrelease", err)
	}
	setSREHelmReady(t, s, "False", "UpgradeFailed", "context deadline exceeded")
	err = s.sreAgent(ctx)
	if sreAgentReason(err) != "ReleaseFailed" || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("failed release: %v", err)
	}
	setSREHelmReady(t, s, "True", "UpgradeSucceeded", "Helm upgrade succeeded")
	if err = s.sreAgent(ctx); err != nil {
		t.Fatal(err)
	}
	if s.sreAgentStepReason() != "" || !strings.Contains(s.sreAgentStepMessage(), "Helm upgrade succeeded") {
		t.Fatal(s.sreAgentStepReason(), s.sreAgentStepMessage())
	}
	// The operator's client Secret in the agent namespace.
	if _, err = s.r.Management.resource("v1", "secrets", "aep-acme").Create(ctx, func() *unstructured.Unstructured {
		u := secretObject("aep-acme", SREAgentClientSecretName("acme"), map[string][]byte{"client-secret": []byte("x")})
		u.SetLabels(map[string]string{OwnerLabel: "org-uid"})
		return u
	}(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Shared fleet credentials must survive removal of the agent.
	for _, kind := range []string{"Secret", "ServiceAccount"} {
		resource := "secrets"
		if kind == "ServiceAccount" {
			resource = "serviceaccounts"
		}
		u := obj("v1", kind, "aep-acme", "fleet-bootstrap", nil)
		u.SetLabels(map[string]string{OwnerLabel: "org-uid"})
		if _, err = s.r.Management.resource("v1", resource, "aep-acme").Create(ctx, u, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// Removing spec.sreAgent deletes the HelmRelease first and waits for Flux.
	s.o.Spec.SREAgent = nil
	if err = s.sreAgent(ctx); !errors.As(err, &waiting) {
		t.Fatalf("removal: %v", err)
	}
	if _, err = s.r.Management.get(ctx, helmAPI, "helmreleases", "aep-acme", "sre-agent"); !apierrors.IsNotFound(err) {
		t.Fatal("HelmRelease kept", err)
	}
	if err = s.sreAgent(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme"); err != nil {
		t.Fatal("operator-created shared namespace deleted", err)
	}
	for _, resource := range []string{"secrets", "serviceaccounts"} {
		if _, err = s.r.Management.get(ctx, "v1", resource, "aep-acme", "fleet-bootstrap"); err != nil {
			t.Fatal("fleet bootstrap object deleted", resource, err)
		}
	}
	if s.sreAgentStepReason() != "NotConfigured" {
		t.Fatal(s.sreAgentStepReason())
	}
	for _, item := range []struct{ resource, ns, name string }{{"secrets", "aep-acme", SREAgentClientSecretName("acme")}} {
		if _, err = s.r.Management.get(ctx, "v1", item.resource, item.ns, item.name); !apierrors.IsNotFound(err) {
			t.Fatalf("%s %s kept: %v", item.resource, item.name, err)
		}
	}
}

// A namespace that existed before the operator, such as the one of a bridge
// installed by hand, is used as it is and outlives the bridge.
func TestSREAgentKeepsForeignNamespace(t *testing.T) {
	s := sreAgentSession(t)
	ctx := context.Background()
	if _, err := s.r.Management.resource("v1", "namespaces", "").Create(ctx, obj("v1", "Namespace", "", "aep-acme", nil), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var waiting *pendingError
	if err := s.sreAgent(ctx); !errors.As(err, &waiting) {
		t.Fatal(err)
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme")
	if err != nil || len(ns.GetLabels()) != 0 {
		t.Fatal("existing namespace adopted", err, ns.GetLabels())
	}
	s.o.Spec.SREAgent = nil
	_ = s.sreAgent(ctx)
	if err = s.sreAgent(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme"); err != nil {
		t.Fatal("foreign namespace deleted", err)
	}
}

func TestSREAgentMissingOperatorValues(t *testing.T) {
	s := sreAgentSession(t)
	s.r.Options.SREAgentMCPURL = ""
	err := s.sreAgent(context.Background())
	if sreAgentReason(err) != "NotConfigured" || !strings.Contains(err.Error(), "sreAgent.mcpUrl") {
		t.Fatal(err)
	}
	s = sreAgentSession(t)
	s.o.Spec.SREAgent.SecretName = ""
	if err = s.sreAgent(context.Background()); sreAgentReason(err) != "InvalidSpec" {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(context.Background(), helmAPI, "helmreleases", "aep-acme", "sre-agent"); !apierrors.IsNotFound(err) {
		t.Fatal("HelmRelease rendered from an invalid spec")
	}
}

// SREAgentReady is True with NotConfigured without spec.sreAgent, False with the
// release's state otherwise, and never holds the Organization's phase.
func TestSREAgentConditionStates(t *testing.T) {
	scheme := runtime.NewScheme()
	if e := api.AddToScheme(scheme); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		name           string
		spec           *api.SREAgentSpec
		ready          string
		status, reason string
	}{
		{"not configured", nil, "", "True", "NotConfigured"},
		{"installing", sreAgentSpec(), "", "False", "Pending"},
		{"failed", sreAgentSpec(), "False", "False", "ReleaseFailed"},
		{"ready", sreAgentSpec(), "True", "True", "Reconciled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sreAgentSession(t)
			s.o.Spec.SREAgent = tc.spec
			setCondition(s.o, "ControlPlaneHardened", true, "Verified", "OK")
			s.r.Client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s.o).WithObjects(s.o).Build()
			if tc.ready != "" {
				_ = s.sreAgent(context.Background())
				setSREHelmReady(t, s, tc.ready, "Done", "release message")
			}
			var steps []reconcileStep
			for _, step := range s.steps() {
				if step.name == SREAgentCondition {
					steps = append(steps, step)
				}
			}
			if _, err := s.r.runSteps(context.Background(), s.o, steps); err != nil {
				t.Fatal(err)
			}
			c := meta.FindStatusCondition(s.o.Status.Conditions, SREAgentCondition)
			if c == nil || string(c.Status) != tc.status || c.Reason != tc.reason {
				t.Fatalf("condition %+v", c)
			}
			if s.o.Status.Phase != "Ready" {
				t.Fatalf("phase %s", s.o.Status.Phase)
			}
		})
	}
}

func TestSREAgentDerivedValues(t *testing.T) {
	o := organization()
	o.Spec.SREAgent = sreAgentSpec()
	opt := sreAgentOptions()
	opt.ImageRegistryMirror = "mirror.example/cache"
	hr, err := SREAgentHelmRelease(o, opt, "https://token", true)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]any{
		"spec.releaseName": "sre-agent", "spec.storageNamespace": "aep-acme", "spec.chart.spec.chart": "aep-sre-agent", "spec.chart.spec.version": "0.4.0", "spec.chart.spec.sourceRef.namespace": "aep-gitops", "spec.values.organization": "acme", "spec.values.secretName": "sre-runtime", "spec.values.oauthClientSecret.name": "aep-acme-sre-agent-client", "spec.values.oauthClientSecret.key": "client-secret", "spec.values.oauth.tokenUrl": "https://token", "spec.values.llm.baseUrl": "https://llm.example", "spec.values.llm.modelName": "model", "spec.values.jwt.audience": "sre-agent", "spec.values.global.imageRegistry": "mirror.example/cache",
	} {
		if got := hrField(t, hr, strings.Split(path, ".")...); got != want {
			t.Errorf("%s=%v want %v", path, got, want)
		}
	}
	o.Spec.SREAgent.ReportBackend = "postgresql"
	hr, err = SREAgentHelmRelease(o, opt, "https://token", false)
	if err != nil {
		t.Fatal(err)
	}
	values := hrField(t, hr, "spec", "values").(M)
	if _, ok := values["oauthClientSecret"]; ok {
		t.Fatal("managed secret without client management")
	}
	if values["reportBackend"] != "postgresql" {
		t.Fatal(values)
	}
	copy := o.DeepCopy()
	copy.Spec.SREAgent.LLM.ModelName = "other"
	if o.Spec.SREAgent.LLM.ModelName != "model" {
		t.Fatal("deepcopy aliases spec")
	}
}

func TestSREAgentNetworkPolicyPruning(t *testing.T) {
	s := sreAgentSession(t)
	ctx := context.Background()
	if err := s.sreAgentNetworkPolicy(ctx, true); err != nil {
		t.Fatal(err)
	}
	u, err := s.r.Management.get(ctx, "networking.k8s.io/v1", "networkpolicies", "aep-system", "aep-acme-sre-agent")
	if err != nil {
		t.Fatal(err)
	}
	spec := u.Object["spec"].(M)
	ingress := spec["ingress"].([]any)[0].(M)
	peer := ingress["from"].([]any)[0].(M)
	if peer["namespaceSelector"].(M)["matchLabels"].(M)["kubernetes.io/metadata.name"] != "aep-acme" {
		t.Fatal(peer)
	}
	if peer["podSelector"].(M)["matchLabels"].(M)["app.kubernetes.io/name"] != "aep-sre-agent" {
		t.Fatal(peer)
	}
	foreign := u.DeepCopy()
	foreign.SetName("foreign")
	foreign.SetLabels(map[string]string{OwnerLabel: "other", SREAgentLabel: "true"})
	if _, err = s.r.Management.resource("networking.k8s.io/v1", "networkpolicies", "aep-system").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	s.r.Options.MCPNamespace = "new-mcp"
	if err = s.sreAgentNetworkPolicy(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(ctx, "networking.k8s.io/v1", "networkpolicies", "aep-system", "aep-acme-sre-agent"); !apierrors.IsNotFound(err) {
		t.Fatal("old policy kept", err)
	}
	if err = s.sreAgentNetworkPolicy(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(ctx, "networking.k8s.io/v1", "networkpolicies", "new-mcp", "aep-acme-sre-agent"); !apierrors.IsNotFound(err) {
		t.Fatal("policy kept", err)
	}
	if _, err = s.r.Management.get(ctx, "networking.k8s.io/v1", "networkpolicies", "aep-system", "foreign"); err != nil {
		t.Fatal("foreign policy deleted", err)
	}
}

func TestSREAgentCRDSchema(t *testing.T) {
	v, err := crdcheck.Load("../../config/crd/aep.aenix.io_organizations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"", "secret", "model", "url"} {
		o := organization()
		o.Spec.SREAgent = sreAgentSpec()
		switch invalid {
		case "secret":
			o.Spec.SREAgent.SecretName = "Bad_Secret"
		case "model":
			o.Spec.SREAgent.LLM.ModelName = ""
		case "url":
			o.Spec.SREAgent.LLM.BaseURL = ""
		}
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		if err != nil {
			t.Fatal(err)
		}
		u["apiVersion"], u["kind"] = "aep.aenix.io/v1alpha1", "Organization"
		delete(u, "status")
		err = v.Validate(u, nil)
		if (err != nil) != (invalid != "") {
			t.Fatalf("%s: %v", invalid, err)
		}
	}
}

// Even the marker written by an older operator must not authorize deletion.
func TestSREAgentKeepsLegacyMarkedNamespace(t *testing.T) {
	s := sreAgentSession(t)
	ctx := context.Background()
	ns := obj("v1", "Namespace", "", "aep-acme", nil)
	ns.SetLabels(map[string]string{OwnerLabel: "org-uid", SREAgentLabel: "true"})
	if _, err := s.r.Management.resource("v1", "namespaces", "").Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	s.o.Spec.SREAgent = nil
	if err := s.cleanupSREAgent(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme"); err != nil {
		t.Fatal("legacy shared namespace deleted", err)
	}
}
