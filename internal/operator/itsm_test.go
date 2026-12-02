package operator

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/crdcheck"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func itsmSpec() *api.ITSMSpec {
	return &api.ITSMSpec{
		Adapter: "servicenow", VendorURL: "https://acme.service-now.com", CredentialsSecret: "itsm-acme",
		Config: map[string]apiextensionsv1.JSON{
			"assignmentGroup": {Raw: []byte(`"group-sys-id"`)},
			"tokenUrl":        {Raw: []byte(`"https://acme.service-now.com/oauth_token.do"`)},
			"services":        {Raw: []byte(`[{"uid":"u1","name":"orders"}]`)},
		},
	}
}

func itsmOptions() Options {
	return Options{
		Namespace:   "aep-system",
		KeycloakURL: "https://id.example.org", KeycloakRealm: "aep",
		ITSMChartName: DefaultITSMChart, ITSMChartVersion: "0.4.0",
		ITSMChartSourceKind: "HelmRepository", ITSMChartSourceName: "aep", ITSMChartSourceNamespace: "aep-gitops",
		ITSMAEPURL: "https://change.example.org", ITSMConfirmationURL: "https://portal.example.org/changes",
	}
}

func hrField(t *testing.T, u *unstructured.Unstructured, path ...string) any {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(u.Object, path...)
	if err != nil || !found {
		t.Fatalf("%s: found=%v err=%v", strings.Join(path, "."), found, err)
	}
	return v
}

func TestITSMHelmReleaseDerivesValues(t *testing.T) {
	o := organization()
	o.Spec.ITSM = itsmSpec()
	opt := itsmOptions()
	opt.ImageRegistryMirror, opt.RegistrySecret = "registry.example.com/aep", "mirror-auth"
	hr, err := ITSMHelmRelease(o, opt, "https://id.example.org/realms/aep/protocol/openid-connect/token", true)
	if err != nil {
		t.Fatal(err)
	}
	if hr.GetNamespace() != "itsm-acme" || hr.GetName() != "itsm" || hr.GetKind() != "HelmRelease" || hr.GetAPIVersion() != helmAPI {
		t.Fatal(hr.GetNamespace(), hr.GetName())
	}
	for path, want := range map[string]any{
		"spec.releaseName":                    "itsm",
		"spec.storageNamespace":               "itsm-acme",
		"spec.interval":                       "10m",
		"spec.driftDetection.mode":            "enabled",
		"spec.install.remediation.retries":    int64(3),
		"spec.upgrade.remediation.retries":    int64(3),
		"spec.chart.spec.chart":               "aep-itsm-bridge",
		"spec.chart.spec.version":             "0.4.0",
		"spec.chart.spec.sourceRef.kind":      "HelmRepository",
		"spec.chart.spec.sourceRef.name":      "aep",
		"spec.chart.spec.sourceRef.namespace": "aep-gitops",
		"spec.values.credentialsSecret":       "itsm-acme",
		"spec.values.aepClientSecret.name":    "aep-itsm-acme-client",
		"spec.values.aepClientSecret.key":     "client-secret",
		"spec.values.global.imageRegistry":    "registry.example.com/aep",
		"spec.values.config.organization":     "acme",
		"spec.values.config.changeNamespace":  "tenant-acme",
		"spec.values.config.adapter":          "servicenow",
		"spec.values.config.vendorUrl":        "https://acme.service-now.com",
		"spec.values.config.aepUrl":           "https://change.example.org",
		"spec.values.config.aepTokenUrl":      "https://id.example.org/realms/aep/protocol/openid-connect/token",
		"spec.values.config.aepClientId":      "aep-itsm-acme",
		"spec.values.config.confirmationUrl":  "https://portal.example.org/changes",
		"spec.values.config.clientId":         "aep-itsm-acme",
		"spec.values.config.assignmentGroup":  "group-sys-id",
		"spec.values.config.tokenUrl":         "https://acme.service-now.com/oauth_token.do",
	} {
		if got := hrField(t, hr, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	if tiers := hrField(t, hr, "spec", "values", "tiers").([]any); !slices.Equal(tiers, []any{"nonprod", "prod"}) {
		t.Errorf("default tiers %v", tiers)
	}
	if pull := hrField(t, hr, "spec", "values", "global", "imagePullSecrets").([]any); len(pull) != 1 || pull[0].(M)["name"] != MirrorPullSecret {
		t.Errorf("pull secrets %v", pull)
	}
	if services := hrField(t, hr, "spec", "values", "config", "services").([]any); len(services) != 1 || services[0].(map[string]any)["name"] != "orders" {
		t.Errorf("structured config %v", services)
	}
	if _, has := hr.Object["spec"].(M)["targetNamespace"]; has {
		t.Error("targetNamespace set: the release must live in the HelmRelease namespace")
	}

	// Without client management the pod keeps reading AEP_CLIENT_SECRET from
	// the credentials Secret; explicit tiers and vendor client ID win.
	o.Spec.ITSM.Tiers = []string{"prod"}
	o.Spec.ITSM.Config["clientId"] = apiextensionsv1.JSON{Raw: []byte(`"servicenow-oauth"`)}
	opt.ImageRegistryMirror, opt.RegistrySecret = "", ""
	hr, err = ITSMHelmRelease(o, opt, "https://token", false)
	if err != nil {
		t.Fatal(err)
	}
	values := hr.Object["spec"].(M)["values"].(M)
	if _, has := values["aepClientSecret"]; has {
		t.Error("aepClientSecret without client management")
	}
	if _, has := values["global"]; has {
		t.Error("global values without a mirror")
	}
	if values["config"].(M)["clientId"] != "servicenow-oauth" || !slices.Equal(values["tiers"].([]any), []any{"prod"}) {
		t.Errorf("overrides lost: %v %v", values["config"].(M)["clientId"], values["tiers"])
	}
}

func TestValidateITSMRejectsDerivedKeys(t *testing.T) {
	for _, key := range ITSMDerivedConfig {
		o := organization()
		o.Spec.ITSM = itsmSpec()
		o.Spec.ITSM.Config[key] = apiextensionsv1.JSON{Raw: []byte(`"x"`)}
		err := validateITSM(o)
		if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "operator derives") {
			t.Errorf("%s: %v", key, err)
		}
	}
	o := organization()
	o.Spec.ITSM = itsmSpec()
	if err := validateITSM(o); err != nil {
		t.Fatal(err)
	}
	o.Spec.Profile = "small"
	o.Spec.ITSM.Tiers = []string{"prod"}
	if err := validateITSM(o); err == nil {
		t.Error("prod accepted for a small organization")
	}
	o = organization()
	o.Spec.ITSM = itsmSpec()
	o.Spec.ITSM.Adapter = "remedy"
	if err := validateITSM(o); err == nil {
		t.Error("unknown adapter accepted")
	}
}

func TestITSMCRDSchema(t *testing.T) {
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
	o := organization()
	o.Spec.ITSM = itsmSpec()
	o.Spec.ITSM.Tiers = []string{"nonprod", "prod"}
	if err := v.Validate(convert(o), nil); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*api.Organization){
		"adapter":    func(o *api.Organization) { o.Spec.ITSM.Adapter = "remedy" },
		"no secret":  func(o *api.Organization) { o.Spec.ITSM.CredentialsSecret = "" },
		"bad secret": func(o *api.Organization) { o.Spec.ITSM.CredentialsSecret = "Itsm_Acme" },
		"bad tier":   func(o *api.Organization) { o.Spec.ITSM.Tiers = []string{"staging"} },
		"small prod": func(o *api.Organization) {
			o.Spec.Profile = "small"
			o.Spec.ITSM.Tiers = []string{"prod"}
		},
		"vendor scheme": func(o *api.Organization) { o.Spec.ITSM.VendorURL = "ftp://x" },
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

func itsmSession(t *testing.T) *session {
	t.Helper()
	s := integrationSession(t)
	opt := itsmOptions()
	s.r.Options = opt
	s.o.Spec.ITSM = itsmSpec()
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

func setHelmReady(t *testing.T, s *session, status, reason, message string) {
	t.Helper()
	ctx := context.Background()
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", "itsm-acme", "itsm")
	if err != nil {
		t.Fatal(err)
	}
	hr.Object["status"] = M{"observedGeneration": hr.GetGeneration(), "conditions": []any{M{"type": "Ready", "status": status, "reason": reason, "message": message}}}
	if _, err = s.r.Management.resource(helmAPI, "helmreleases", "itsm-acme").Update(ctx, hr, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestITSMBridgeLifecycle(t *testing.T) {
	s := itsmSession(t)
	ctx := context.Background()
	var waiting *pendingError
	if err := s.itsm(ctx); !errors.As(err, &waiting) {
		t.Fatalf("installing: %v", err)
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "itsm-acme")
	if err != nil || ns.GetLabels()[OwnerLabel] != "org-uid" || ns.GetLabels()[ITSMNamespaceLabel] != "true" {
		t.Fatal("namespace", err)
	}
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", "itsm-acme", "itsm")
	if err != nil || hr.GetLabels()[OwnerLabel] != "org-uid" {
		t.Fatal("helmrelease", err)
	}
	setHelmReady(t, s, "False", "UpgradeFailed", "context deadline exceeded")
	err = s.itsm(ctx)
	if itsmReason(err) != "ReleaseFailed" || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("failed release: %v", err)
	}
	setHelmReady(t, s, "True", "UpgradeSucceeded", "Helm upgrade succeeded")
	if err = s.itsm(ctx); err != nil {
		t.Fatal(err)
	}
	if s.itsmStepReason() != "" || !strings.Contains(s.itsmStepMessage(), "Helm upgrade succeeded") {
		t.Fatal(s.itsmStepReason(), s.itsmStepMessage())
	}
	// The operator's client Secret in the bridge namespace.
	if _, err = s.r.Management.resource("v1", "secrets", "itsm-acme").Create(ctx, func() *unstructured.Unstructured {
		u := secretObject("itsm-acme", ITSMClientSecretName("acme"), map[string][]byte{"client-secret": []byte("x")})
		u.SetLabels(map[string]string{OwnerLabel: "org-uid"})
		return u
	}(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Removing spec.itsm deletes the HelmRelease first and waits for Flux.
	s.o.Spec.ITSM = nil
	if err = s.itsm(ctx); !errors.As(err, &waiting) {
		t.Fatalf("removal: %v", err)
	}
	if _, err = s.r.Management.get(ctx, helmAPI, "helmreleases", "itsm-acme", "itsm"); !apierrors.IsNotFound(err) {
		t.Fatal("HelmRelease kept", err)
	}
	if err = s.itsm(ctx); err != nil {
		t.Fatal(err)
	}
	if s.itsmStepReason() != "NotConfigured" {
		t.Fatal(s.itsmStepReason())
	}
	for _, item := range []struct{ resource, ns, name string }{{"secrets", "itsm-acme", ITSMClientSecretName("acme")}, {"namespaces", "", "itsm-acme"}} {
		if _, err = s.r.Management.get(ctx, "v1", item.resource, item.ns, item.name); !apierrors.IsNotFound(err) {
			t.Fatalf("%s %s kept: %v", item.resource, item.name, err)
		}
	}
}

// A namespace that existed before the operator, such as the one of a bridge
// installed by hand, is used as it is and outlives the bridge.
func TestITSMKeepsForeignNamespace(t *testing.T) {
	s := itsmSession(t)
	ctx := context.Background()
	if _, err := s.r.Management.resource("v1", "namespaces", "").Create(ctx, obj("v1", "Namespace", "", "itsm-acme", nil), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var waiting *pendingError
	if err := s.itsm(ctx); !errors.As(err, &waiting) {
		t.Fatal(err)
	}
	ns, err := s.r.Management.get(ctx, "v1", "namespaces", "", "itsm-acme")
	if err != nil || len(ns.GetLabels()) != 0 {
		t.Fatal("existing namespace adopted", err, ns.GetLabels())
	}
	s.o.Spec.ITSM = nil
	_ = s.itsm(ctx)
	if err = s.itsm(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(ctx, "v1", "namespaces", "", "itsm-acme"); err != nil {
		t.Fatal("foreign namespace deleted", err)
	}
}

func TestITSMMissingOperatorValues(t *testing.T) {
	s := itsmSession(t)
	s.r.Options.ITSMAEPURL = ""
	err := s.itsm(context.Background())
	if itsmReason(err) != "NotConfigured" || !strings.Contains(err.Error(), "itsm.aepUrl") {
		t.Fatal(err)
	}
	s = itsmSession(t)
	s.o.Spec.ITSM.Config["organization"] = apiextensionsv1.JSON{Raw: []byte(`"other"`)}
	if err = s.itsm(context.Background()); itsmReason(err) != "InvalidSpec" {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(context.Background(), helmAPI, "helmreleases", "itsm-acme", "itsm"); !apierrors.IsNotFound(err) {
		t.Fatal("HelmRelease rendered from an invalid spec")
	}
}

// ITSMBridgeReady is True with NotConfigured without spec.itsm, False with the
// release's state otherwise, and never holds the Organization's phase.
func TestITSMConditionStates(t *testing.T) {
	scheme := runtime.NewScheme()
	if e := api.AddToScheme(scheme); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		name           string
		spec           *api.ITSMSpec
		ready          string
		status, reason string
	}{
		{"not configured", nil, "", "True", "NotConfigured"},
		{"installing", itsmSpec(), "", "False", "Pending"},
		{"failed", itsmSpec(), "False", "False", "ReleaseFailed"},
		{"ready", itsmSpec(), "True", "True", "Reconciled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := itsmSession(t)
			s.o.Spec.ITSM = tc.spec
			setCondition(s.o, "ControlPlaneHardened", true, "Verified", "OK")
			s.r.Client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s.o).WithObjects(s.o).Build()
			if tc.ready != "" {
				_ = s.itsm(context.Background())
				setHelmReady(t, s, tc.ready, "Done", "release message")
			}
			var steps []reconcileStep
			for _, step := range s.steps() {
				if step.name == ITSMCondition {
					steps = append(steps, step)
				}
			}
			if _, err := s.r.runSteps(context.Background(), s.o, steps); err != nil {
				t.Fatal(err)
			}
			c := meta.FindStatusCondition(s.o.Status.Conditions, ITSMCondition)
			if c == nil || string(c.Status) != tc.status || c.Reason != tc.reason {
				t.Fatalf("condition %+v", c)
			}
			if s.o.Status.Phase != "Ready" {
				t.Fatalf("phase %s", s.o.Status.Phase)
			}
		})
	}
}
