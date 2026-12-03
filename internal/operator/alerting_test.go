package operator

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/alertnotifier"
	"github.com/tym83/aep/internal/crdcheck"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func alertingSpec() *api.AlertingSpec {
	return &api.AlertingSpec{
		Destinations: []api.AlertDestination{
			{Name: "oncall", Type: "pagerduty", CredentialsSecretRef: api.SecretNameReference{Name: "pagerduty-acme"}},
			{Name: "ops", Type: "jsm", Region: "eu", CredentialsSecretRef: api.SecretNameReference{Name: "jsm-acme"}},
		},
		Routes: []api.AlertRoute{{Name: "prod", Match: api.AlertMatch{Tiers: []string{"prod"}, Severities: []string{"critical"}}, Destinations: []string{"oncall", "ops"}, RepeatInterval: "4h",
			Suppressions: []api.AlertSuppression{{Weekdays: []string{"sat"}, Start: "01:00", End: "03:00", TimeZone: "Europe/Berlin"}}}},
		RCA: &api.AlertRCASpec{Enabled: true},
	}
}

func alertingOptions() Options {
	return Options{Namespace: "aep-system", AlertingChartName: DefaultAlertNotifierChart, AlertingChartVersion: "0.5.0", AlertingChartSourceKind: "HelmRepository", AlertingChartSourceName: "aep", AlertingChartSourceNamespace: "aep-gitops",
		AlertingReadAPIServiceAccount: "aep-system/aep-read-api", AlertingTrustedServiceAccounts: []string{"system:serviceaccount:aep-system:aep-mcp-alert-router"}}
}

func alertingSession(t *testing.T) *session {
	t.Helper()
	s := sreAgentSession(t)
	s.r.Options = alertingOptions()
	s.o.Spec.SREAgent = nil
	s.o.Spec.Alerting = alertingSpec()
	return s
}

func setAlertHelmReady(t *testing.T, s *session) {
	t.Helper()
	ctx := context.Background()
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", "aep-acme", AlertNotifierReleaseName)
	if err != nil {
		t.Fatal(err)
	}
	hr.Object["status"] = M{"observedGeneration": hr.GetGeneration(), "conditions": []any{M{"type": "Ready", "status": "True", "reason": "InstallSucceeded", "message": "Helm install succeeded"}}}
	if _, err = s.r.Management.resource(helmAPI, "helmreleases", "aep-acme").Update(ctx, hr, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func createSecret(t *testing.T, s *session, name string, data map[string][]byte) {
	t.Helper()
	if _, err := s.r.Management.resource("v1", "secrets", "aep-acme").Create(context.Background(), secretObject("aep-acme", name, data), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func writeView(t *testing.T, s *session, view alertnotifier.View) {
	t.Helper()
	raw, _ := json.Marshal(view)
	cms := s.r.Management.Kube.CoreV1().ConfigMaps("aep-acme")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: alertnotifier.DefaultViewConfigMap, Labels: map[string]string{alertnotifier.OrganizationLabel: "acme"}}, Data: map[string]string{alertnotifier.ViewKey: string(raw)}}
	if _, err := cms.Update(context.Background(), cm, metav1.UpdateOptions{}); apierrors.IsNotFound(err) {
		_, err = cms.Create(context.Background(), cm, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
}

func TestAlertNotifierHelmReleaseDerivesValues(t *testing.T) {
	o := organization()
	o.Spec.Alerting = alertingSpec()
	opt := alertingOptions()
	opt.ImageRegistryMirror, opt.RegistrySecret = "registry.example.com/aep", "mirror-auth"
	hr, err := AlertNotifierHelmRelease(o, opt)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]any{
		"spec.releaseName":                   "alert-notifier",
		"spec.storageNamespace":              "aep-acme",
		"spec.chart.spec.chart":              "aep-alert-notifier",
		"spec.chart.spec.version":            "0.5.0",
		"spec.chart.spec.sourceRef.name":     "aep",
		"spec.values.config.organization":    "acme",
		"spec.values.config.ingestSecret":    AlertIngestSecretName,
		"spec.values.config.rca.enabled":     true,
		"spec.values.config.rca.url":         "http://sre-agent.aep-acme.svc:8080",
		"spec.values.config.tokenAudience":   DefaultAlertTokenAudience,
		"spec.values.readApi.namespace":      "aep-system",
		"spec.values.readApi.serviceAccount": "aep-read-api",
		"spec.values.global.imageRegistry":   "registry.example.com/aep",
	} {
		if got := hrField(t, hr, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	if hr.GetNamespace() != "aep-acme" || hr.GetLabels()[AlertNotifierLabel] != "true" {
		t.Fatal(hr.GetNamespace(), hr.GetLabels())
	}
	values := hr.Object["spec"].(M)["values"].(M)["config"].(M)
	if _, has := values["namespace"]; has {
		t.Error("state namespace is the release namespace, not a value")
	}
	dest := values["destinations"].([]any)[1].(map[string]any)
	if dest["name"] != "ops" || dest["type"] != "jsm" || dest["secret"] != "jsm-acme" || dest["region"] != "eu" {
		t.Fatal(dest)
	}
	route := values["routes"].([]any)[0].(map[string]any)
	if route["repeatInterval"] != "4h" || route["match"].(map[string]any)["tiers"].([]any)[0] != "prod" {
		t.Fatal(route)
	}
	if trusted := values["trustedServiceAccounts"].([]any); len(trusted) != 1 {
		t.Fatal(trusted)
	}
	// The rendered configuration is what the notifier accepts.
	raw, _ := json.Marshal(values)
	var cfg alertnotifier.Config
	if err = json.Unmarshal(raw, &cfg); err != nil || cfg.Validate() != nil {
		t.Fatal(err, cfg.Validate())
	}
}

func TestValidateAlerting(t *testing.T) {
	o := organization()
	o.Spec.Alerting = alertingSpec()
	if err := validateAlerting(o, alertingOptions()); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*api.Organization){
		"unknown destination": func(o *api.Organization) { o.Spec.Alerting.Routes[0].Destinations = []string{"absent"} },
		"operator secret": func(o *api.Organization) {
			o.Spec.Alerting.Destinations[0].CredentialsSecretRef.Name = AlertIngestSecretName
		},
		"repeat too short": func(o *api.Organization) { o.Spec.Alerting.Routes[0].RepeatInterval = "1m" },
		"time zone":        func(o *api.Organization) { o.Spec.Alerting.Routes[0].Suppressions[0].TimeZone = "Mars/Olympus" },
		"small prod": func(o *api.Organization) {
			o.Spec.Profile = "small"
		},
		"region and endpoint": func(o *api.Organization) { o.Spec.Alerting.Destinations[1].Endpoint = "https://jsm.example" },
		"opsgenie":            func(o *api.Organization) { o.Spec.Alerting.Destinations[0].Type = "opsgenie" },
	} {
		bad := o.DeepCopy()
		edit(bad)
		if err := validateAlerting(bad, alertingOptions()); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestAlertingCRDSchema(t *testing.T) {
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
	o.Spec.Alerting = alertingSpec()
	o.Spec.Alerting.Routes = append(o.Spec.Alerting.Routes, api.AlertRoute{Name: "window", Destinations: []string{"oncall"}, Suppressions: []api.AlertSuppression{{From: "2026-12-24T00:00:00Z", Until: "2026-12-27T00:00:00Z"}}})
	if err := v.Validate(convert(o), nil); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*api.Organization){
		"opsgenie":          func(o *api.Organization) { o.Spec.Alerting.Destinations[0].Type = "opsgenie" },
		"no destinations":   func(o *api.Organization) { o.Spec.Alerting.Destinations = nil },
		"unknown route dst": func(o *api.Organization) { o.Spec.Alerting.Routes[0].Destinations = []string{"absent"} },
		"bad tier":          func(o *api.Organization) { o.Spec.Alerting.Routes[0].Match.Tiers = []string{"staging"} },
		"bad severity":      func(o *api.Organization) { o.Spec.Alerting.Routes[0].Match.Severities = []string{"sev1"} },
		"mixed window": func(o *api.Organization) {
			o.Spec.Alerting.Routes[0].Suppressions[0].From = "2026-12-24T00:00:00Z"
		},
		"reversed window": func(o *api.Organization) {
			o.Spec.Alerting.Routes[1].Suppressions[0].Until = "2026-12-01T00:00:00Z"
		},
		"region and endpoint": func(o *api.Organization) { o.Spec.Alerting.Destinations[1].Endpoint = "https://jsm.example" },
		"small prod":          func(o *api.Organization) { o.Spec.Profile = "small" },
		"group by":            func(o *api.Organization) { o.Spec.Alerting.Routes[0].GroupBy = []string{"namespace"} },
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

func TestAlertingLifecycle(t *testing.T) {
	s := alertingSession(t)
	ctx := context.Background()
	var waiting *pendingError
	if err := s.alerting(ctx); !errors.As(err, &waiting) {
		t.Fatalf("installing: %v", err)
	}
	ingest, err := s.r.Management.get(ctx, "v1", "secrets", "aep-acme", AlertIngestSecretName)
	if err != nil || ingest.GetLabels()[OwnerLabel] != "org-uid" {
		t.Fatal("ingest Secret", err)
	}
	token := dataValue(t, ingest, alertnotifier.IngestTokenKey)
	if len(token) != 64 || len(dataValue(t, ingest, alertnotifier.IngestHMACKey)) != 64 || token == dataValue(t, ingest, alertnotifier.IngestHMACKey) {
		t.Fatal("ingest keys not generated")
	}
	setAlertHelmReady(t, s)
	err = s.alerting(ctx)
	if alertingReason(err) != "CredentialsMissing" || !strings.Contains(err.Error(), "pagerduty-acme") {
		t.Fatalf("missing credentials: %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("credential in condition")
	}
	createSecret(t, s, "pagerduty-acme", map[string][]byte{alertnotifier.PagerDutyKey: []byte("routing")})
	createSecret(t, s, "jsm-acme", map[string][]byte{alertnotifier.JSMKey: []byte("genie")})
	if err = s.alerting(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.alertingStepMessage(), "Helm install succeeded") {
		t.Fatal(s.alertingStepMessage())
	}
	// The generated credential is kept across reconciles.
	again, _ := s.r.Management.get(ctx, "v1", "secrets", "aep-acme", AlertIngestSecretName)
	if dataValue(t, again, alertnotifier.IngestTokenKey) != token {
		t.Fatal("ingest token regenerated")
	}

	// Delivery health comes from the read model; absent or stale is never healthy.
	if err = s.alertDelivery(ctx); alertingReason(err) != "Unknown" {
		t.Fatalf("no view: %v", err)
	}
	view := alertnotifier.View{Organization: "acme", UpdatedAt: time.Now().Add(-10 * time.Minute), Destinations: []alertnotifier.DestinationView{{Name: "oncall", Healthy: true}}}
	writeView(t, s, view)
	if err = s.alertDelivery(ctx); alertingReason(err) != "Stale" {
		t.Fatalf("stale view: %v", err)
	}
	view.UpdatedAt = time.Now()
	view.Destinations = append(view.Destinations, alertnotifier.DestinationView{Name: "ops", DeadLetters: 2, LastError: "rejected (401)"})
	writeView(t, s, view)
	if err = s.alertDelivery(ctx); alertingReason(err) != "DeadLetters" || !strings.Contains(err.Error(), "ops: 2 dead letters") {
		t.Fatalf("dead letters: %v", err)
	}
	view.Destinations[1] = alertnotifier.DestinationView{Name: "ops", Healthy: true}
	view.Alerts = []alertnotifier.AlertView{{Status: "firing"}}
	writeView(t, s, view)
	if err = s.alertDelivery(ctx); err != nil || s.alertDeliveryStepMessage() != "2 destinations healthy, 1 firing incidents" {
		t.Fatal(err, s.alertDeliveryStepMessage())
	}

	// State of the notifier and objects of others.
	group := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "alert-abc", Labels: map[string]string{alertnotifier.GroupLabel: "true", alertnotifier.OrganizationLabel: "acme"}}}
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fleet", Labels: map[string]string{alertnotifier.OrganizationLabel: "acme"}}}
	for _, cm := range []*corev1.ConfigMap{group, foreign} {
		if _, err = s.r.Management.Kube.CoreV1().ConfigMaps("aep-acme").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// Removing spec.alerting uninstalls first, then removes the state.
	s.o.Spec.Alerting = nil
	if err = s.alerting(ctx); !errors.As(err, &waiting) {
		t.Fatalf("removal: %v", err)
	}
	if _, err = s.r.Management.get(ctx, helmAPI, "helmreleases", "aep-acme", AlertNotifierReleaseName); !apierrors.IsNotFound(err) {
		t.Fatal("HelmRelease kept", err)
	}
	if err = s.alerting(ctx); err != nil {
		t.Fatal(err)
	}
	if s.alertingStepReason() != "NotConfigured" {
		t.Fatal(s.alertingStepReason())
	}
	if _, err = s.r.Management.get(ctx, "v1", "secrets", "aep-acme", AlertIngestSecretName); !apierrors.IsNotFound(err) {
		t.Fatal("ingest Secret kept", err)
	}
	for name, gone := range map[string]bool{"alert-abc": true, alertnotifier.DefaultViewConfigMap: true, "fleet": false} {
		_, err = s.r.Management.Kube.CoreV1().ConfigMaps("aep-acme").Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) != gone {
			t.Errorf("ConfigMap %s: gone=%v", name, apierrors.IsNotFound(err))
		}
	}
	for _, name := range []string{"pagerduty-acme", "jsm-acme"} {
		if _, err = s.r.Management.get(ctx, "v1", "secrets", "aep-acme", name); err != nil {
			t.Fatal("platform credential deleted", name)
		}
	}
	if _, err = s.r.Management.get(ctx, "v1", "namespaces", "", "aep-acme"); err != nil {
		t.Fatal("shared namespace deleted")
	}
	if err = s.alertDelivery(ctx); err != nil || s.alertDeliveryStepReason() != "NotConfigured" {
		t.Fatal(err)
	}
}

func TestAlertingInvalidAndUnconfigured(t *testing.T) {
	s := alertingSession(t)
	s.o.Spec.Alerting.Routes[0].Destinations = []string{"absent"}
	if err := s.alerting(context.Background()); alertingReason(err) != "InvalidSpec" {
		t.Fatal(err)
	}
	s = alertingSession(t)
	s.r.Options.AlertingChartSourceName = ""
	if err := s.alerting(context.Background()); alertingReason(err) != "NotConfigured" {
		t.Fatal(err)
	}
	// An existing ingest Secret of the platform is used, never replaced.
	s = alertingSession(t)
	createSecret(t, s, AlertIngestSecretName, map[string][]byte{"token": []byte("platform")})
	_ = s.alerting(context.Background())
	u, _ := s.r.Management.get(context.Background(), "v1", "secrets", "aep-acme", AlertIngestSecretName)
	if dataValue(t, u, "token") != "platform" || u.GetLabels()[OwnerLabel] != "" {
		t.Fatal("platform ingest Secret replaced or adopted")
	}
}
