package operator

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/alertnotifier"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Conditions of spec.alerting: AlertingReady reports the notifier release
// and its credentials, AlertDeliveryHealthy what the notifier reports about
// delivery (retries, dead letters, a stale read model).
const (
	AlertingCondition      = "AlertingReady"
	AlertDeliveryCondition = "AlertDeliveryHealthy"
)

const (
	// AlertNotifierReleaseName names the HelmRelease and its Helm release.
	AlertNotifierReleaseName = "alert-notifier"
	// AlertNotifierLabel identifies notifier resources; never namespaces.
	AlertNotifierLabel = "aep.aenix.io/alert-notifier"
	// AlertIngestSecretName is the operator-generated ingest credential
	// Secret (keys token and hmac) in aep-<org>.
	AlertIngestSecretName = "alert-notifier-ingest"
	// DefaultAlertNotifierChart is the notifier chart in the AEP chart repository.
	DefaultAlertNotifierChart = "aep-alert-notifier"
	// DefaultAlertTokenAudience is the audience of projected tokens that
	// trusted service accounts (the platform alert router) present.
	DefaultAlertTokenAudience = "aep-alert-notifier"
	alertNotifierInterval     = "10m"
	alertNotifierRetries      = int64(3)
	// alertViewStale marks the read model stale; the notifier writes it
	// every 15 seconds.
	alertViewStale = 3 * time.Minute
)

// AlertNotifierNamespace is the organization namespace the notifier runs
// in, shared with the SRE agent so RCA forwarding stays local.
func (o Options) AlertNotifierNamespace(org string) string { return "aep-" + org }

// AlertNotifierURL is the in-cluster ingest base URL of org's notifier.
func (o Options) AlertNotifierURL(org string) string {
	return "http://" + AlertNotifierReleaseName + "." + o.AlertNotifierNamespace(org) + ".svc:8080"
}

// alertingState carries the step results into the conditions.
type alertingState struct {
	message, okReason                 string
	deliveryMessage, deliveryOKReason string
}

type alertingError struct{ reason, message string }

func (e *alertingError) Error() string { return e.message }

func alertingReason(err error) string {
	var failure *alertingError
	if errors.As(err, &failure) {
		return failure.reason
	}
	return ""
}

// alertingConfig renders spec.alerting as notifier configuration.
func alertingConfig(o *api.Organization, opt Options) *alertnotifier.Config {
	spec := o.Spec.Alerting
	cfg := &alertnotifier.Config{Organization: o.Name, IngestSecret: AlertIngestSecretName, Routes: spec.Routes, Namespace: opt.AlertNotifierNamespace(o.Name)}
	for _, d := range spec.Destinations {
		cfg.Destinations = append(cfg.Destinations, alertnotifier.DestinationConfig{Name: d.Name, Type: d.Type, Secret: d.CredentialsSecretRef.Name, Region: d.Region, Endpoint: d.Endpoint})
	}
	if spec.RCA != nil && spec.RCA.Enabled {
		cfg.RCA = alertnotifier.RCAConfig{Enabled: true, URL: "http://" + SREAgentReleaseName + "." + opt.SREAgentNamespace(o.Name) + ".svc:8080"}
	}
	cfg.TrustedServiceAccounts = opt.AlertingTrustedServiceAccounts
	if len(cfg.TrustedServiceAccounts) > 0 {
		cfg.TokenAudience = DefaultAlertTokenAudience
	}
	return cfg
}

// validateAlerting checks what the CRD schema may not have checked: an
// Organization stored before the CRD carried spec.alerting, or values CEL
// cannot evaluate (durations, time zones).
func validateAlerting(o *api.Organization, opt Options) error {
	spec := o.Spec.Alerting
	if spec == nil {
		return nil
	}
	reserved := []string{AlertIngestSecretName, MirrorPullSecret, SREAgentClientSecretName(o.Name)}
	for _, d := range spec.Destinations {
		if slices.Contains(reserved, d.CredentialsSecretRef.Name) {
			return fmt.Errorf("spec.alerting.destinations[%s].credentialsSecretRef must not name an operator Secret", d.Name)
		}
		if d.Region != "" && d.Endpoint != "" {
			return fmt.Errorf("spec.alerting.destinations[%s] sets both region and endpoint", d.Name)
		}
	}
	for _, r := range spec.Routes {
		for _, t := range r.Match.Tiers {
			if !slices.Contains(Tiers(o), t) {
				return fmt.Errorf("spec.alerting.routes[%s] matches tier %s, which is not a tier of the organization", r.Name, t)
			}
		}
	}
	cfg := alertingConfig(o, opt)
	if cfg.RCA.Enabled {
		cfg.RCA.URL = "http://sre-agent.example:8080"
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("spec.alerting: %w", err)
	}
	return nil
}

// AlertNotifierHelmRelease renders the notifier HelmRelease of o.
func AlertNotifierHelmRelease(o *api.Organization, opt Options) (*unstructured.Unstructured, error) {
	ns := opt.AlertNotifierNamespace(o.Name)
	raw, err := json.Marshal(alertingConfig(o, opt))
	if err != nil {
		return nil, err
	}
	config := M{}
	if err = json.Unmarshal(raw, &config); err != nil {
		return nil, err
	}
	// The release namespace is the state namespace; the chart sets it.
	delete(config, "namespace")
	values := M{"config": config}
	if ns, name, ok := strings.Cut(opt.AlertingReadAPIServiceAccount, "/"); ok && ns != "" && name != "" {
		values["readApi"] = M{"namespace": ns, "serviceAccount": name}
	}
	global := M{}
	if opt.ImageRegistryMirror != "" {
		global["imageRegistry"] = opt.ImageRegistryMirror
	}
	if opt.mirrorPull() {
		global["imagePullSecrets"] = []any{M{"name": MirrorPullSecret}}
	}
	if len(global) > 0 {
		values["global"] = global
	}
	chart := M{
		"chart": orDefault(opt.AlertingChartName, DefaultAlertNotifierChart),
		"sourceRef": M{
			"kind":      orDefault(opt.AlertingChartSourceKind, "HelmRepository"),
			"name":      opt.AlertingChartSourceName,
			"namespace": opt.AlertingChartSourceNamespace,
		},
	}
	if opt.AlertingChartVersion != "" {
		chart["version"] = opt.AlertingChartVersion
	}
	hr := obj(helmAPI, "HelmRelease", ns, AlertNotifierReleaseName, M{
		"interval":         alertNotifierInterval,
		"releaseName":      AlertNotifierReleaseName,
		"storageNamespace": ns,
		"chart":            M{"spec": chart},
		"driftDetection":   M{"mode": "enabled"},
		"install":          M{"remediation": M{"retries": alertNotifierRetries}},
		"upgrade":          M{"remediation": M{"retries": alertNotifierRetries}},
		"values":           values,
	})
	hr.SetLabels(map[string]string{AlertNotifierLabel: "true"})
	return hr, nil
}

func (s *session) alertingStepMessage() string { return s.alertingState.message }
func (s *session) alertingStepReason() string  { return s.alertingState.okReason }
func (s *session) alertDeliveryStepMessage() string {
	return s.alertingState.deliveryMessage
}
func (s *session) alertDeliveryStepReason() string { return s.alertingState.deliveryOKReason }

// alerting runs the organization's alert notifier: the namespace, the
// ingest credentials, the HelmRelease and its readiness. Without
// spec.alerting it removes what the operator created.
func (s *session) alerting(ctx context.Context) error {
	st := &s.alertingState
	if s.o.Spec.Alerting == nil {
		st.message, st.okReason = "Alerting not configured", "NotConfigured"
		return s.cleanupAlerting(ctx)
	}
	st.okReason = ""
	opt := s.r.Options
	if err := validateAlerting(s.o, opt); err != nil {
		return &alertingError{reason: "InvalidSpec", message: err.Error()}
	}
	if opt.AlertingChartSourceName == "" {
		return &alertingError{reason: "NotConfigured", message: "the operator value alerting.chart.sourceRef is not set"}
	}
	ns, err := s.ensureAlertNotifierNamespace(ctx)
	if err != nil {
		return err
	}
	if err = s.alertIngestSecret(ctx, ns); err != nil {
		return err
	}
	if err = copyMirrorPull(ctx, opt, s.r.Management, s.r.Management, organizationOwner(s.o), []string{ns}); err != nil {
		return err
	}
	hr, err := AlertNotifierHelmRelease(s.o, opt)
	if err != nil {
		return &alertingError{reason: "InvalidSpec", message: err.Error()}
	}
	if err = s.r.Management.apply(ctx, s.o, "helmreleases", hr); err != nil {
		return err
	}
	live, err := s.r.Management.get(ctx, helmAPI, "helmreleases", ns, AlertNotifierReleaseName)
	if err != nil {
		return err
	}
	status, reason, message := fluxReady(live)
	switch {
	case status == "False" && helmObserved(live):
		return &alertingError{reason: "ReleaseFailed", message: "HelmRelease " + ns + "/" + AlertNotifierReleaseName + ": " + reason + ": " + message}
	case status != "True" || !ready(live):
		return pending("waiting for Flux to install HelmRelease %s/%s", ns, AlertNotifierReleaseName)
	}
	// The notifier runs and keeps events; deliveries to a destination
	// without usable credentials go to the dead letter state until the
	// Secret appears.
	if missing := s.missingAlertCredentials(ctx, ns); len(missing) > 0 {
		return &alertingError{reason: "CredentialsMissing", message: "destination credentials unavailable: " + strings.Join(missing, "; ")}
	}
	st.message = "HelmRelease " + ns + "/" + AlertNotifierReleaseName + ": " + message
	return nil
}

// missingAlertCredentials names destinations whose Secret or key is absent.
// It reads only the key names, never values into messages.
func (s *session) missingAlertCredentials(ctx context.Context, ns string) []string {
	var missing []string
	for _, d := range s.o.Spec.Alerting.Destinations {
		key := alertnotifier.PagerDutyKey
		if d.Type == alertnotifier.TypeJSM {
			key = alertnotifier.JSMKey
		}
		secret, err := s.r.Management.get(ctx, "v1", "secrets", ns, d.CredentialsSecretRef.Name)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s: Secret %s/%s not readable", d.Name, ns, d.CredentialsSecretRef.Name))
			continue
		}
		data, _ := secret.Object["data"].(map[string]any)
		if v, _ := data[key].(string); v == "" {
			missing = append(missing, fmt.Sprintf("%s: Secret %s/%s has no key %s", d.Name, ns, d.CredentialsSecretRef.Name, key))
		}
	}
	return missing
}

// alertIngestSecret generates the ingest token and HMAC key once. An
// existing Secret is kept as it is, so senders stay configured and the
// platform may rotate it by adding token-previous and hmac-previous.
func (s *session) alertIngestSecret(ctx context.Context, ns string) error {
	_, err := s.r.Management.get(ctx, "v1", "secrets", ns, AlertIngestSecretName)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	data := map[string][]byte{}
	for _, key := range []string{alertnotifier.IngestTokenKey, alertnotifier.IngestHMACKey} {
		raw := make([]byte, 32)
		if _, err = rand.Read(raw); err != nil {
			return err
		}
		data[key] = []byte(hex.EncodeToString(raw))
	}
	u := secretObject(ns, AlertIngestSecretName, data)
	u.SetLabels(map[string]string{AlertNotifierLabel: "true"})
	return s.r.Management.apply(ctx, s.o, "secrets", u)
}

// alertDelivery reads the notifier's read model and reports delivery
// health. A missing or old read model is never reported as healthy.
func (s *session) alertDelivery(ctx context.Context) error {
	st := &s.alertingState
	st.deliveryOKReason = ""
	if s.o.Spec.Alerting == nil {
		st.deliveryMessage, st.deliveryOKReason = "Alerting not configured", "NotConfigured"
		return nil
	}
	ns := s.r.Options.AlertNotifierNamespace(s.o.Name)
	if s.r.Management.Kube == nil {
		return &alertingError{reason: "Unknown", message: "the management cluster client cannot read the alert notifier read model"}
	}
	cm, err := s.r.Management.Kube.CoreV1().ConfigMaps(ns).Get(ctx, alertnotifier.DefaultViewConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return &alertingError{reason: "Unknown", message: "the alert notifier has not reported delivery yet"}
	}
	if err != nil {
		return err
	}
	var view alertnotifier.View
	if json.Unmarshal([]byte(cm.Data[alertnotifier.ViewKey]), &view) != nil || view.Organization != s.o.Name || cm.Labels[alertnotifier.OrganizationLabel] != s.o.Name {
		return &alertingError{reason: "Unknown", message: "the alert notifier read model is unreadable"}
	}
	if age := time.Since(view.UpdatedAt); age > alertViewStale {
		return &alertingError{reason: "Stale", message: fmt.Sprintf("the alert notifier last reported %s ago", age.Round(time.Second))}
	}
	var dead, retrying []string
	firing := 0
	for _, a := range view.Alerts {
		if a.Status == alertnotifier.StatusFiring {
			firing++
		}
	}
	for _, d := range view.Destinations {
		switch {
		case d.DeadLetters > 0:
			dead = append(dead, fmt.Sprintf("%s: %d dead letters (%s)", d.Name, d.DeadLetters, d.LastError))
		case d.Retrying > 0:
			retrying = append(retrying, fmt.Sprintf("%s: %d retrying (%s)", d.Name, d.Retrying, d.LastError))
		}
	}
	switch {
	case len(dead) > 0:
		return &alertingError{reason: "DeadLetters", message: strings.Join(append(dead, retrying...), "; ")}
	case len(retrying) > 0:
		return &alertingError{reason: "Retrying", message: strings.Join(retrying, "; ")}
	}
	st.deliveryMessage = fmt.Sprintf("%d destinations healthy, %d firing incidents", len(view.Destinations), firing)
	return nil
}

// ensureAlertNotifierNamespace creates the shared organization namespace
// if absent. Existing namespaces are used and never adopted; cleanup never
// deletes it (fleet bootstrap objects and the SRE agent live there too).
func (s *session) ensureAlertNotifierNamespace(ctx context.Context) (string, error) {
	ns := s.r.Options.AlertNotifierNamespace(s.o.Name)
	live, err := s.r.Management.get(ctx, "v1", "namespaces", "", ns)
	switch {
	case err == nil:
		if live.GetDeletionTimestamp() != nil {
			return "", pending("waiting for namespace %s to be deleted before recreating the alert notifier", ns)
		}
		return ns, nil
	case !apierrors.IsNotFound(err):
		return "", err
	}
	u := obj("v1", "Namespace", "", ns, nil)
	u.SetLabels(map[string]string{OwnerLabel: string(s.o.UID)})
	if _, err = s.r.Management.resource("v1", "namespaces", "").Create(ctx, u, metav1.CreateOptions{FieldManager: "aep-operator"}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	return ns, nil
}

// cleanupAlerting removes the notifier: the HelmRelease first, waiting
// while Flux uninstalls it, then the notifier's state and read model
// ConfigMaps of this organization, the operator's ingest Secret and,
// unless the SRE agent still uses it, the mirror pull Secret. The
// namespace and the platform's destination Secrets stay.
func (s *session) cleanupAlerting(ctx context.Context) error {
	ns := s.r.Options.AlertNotifierNamespace(s.o.Name)
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", ns, AlertNotifierReleaseName)
	switch {
	case err == nil && hr.GetLabels()[OwnerLabel] == string(s.o.UID):
		if hr.GetDeletionTimestamp() == nil {
			if err = s.deleteObject(ctx, s.r.Management, "helmreleases", hr); err != nil {
				return err
			}
		}
		return pending("waiting for Flux to uninstall HelmRelease %s/%s", ns, AlertNotifierReleaseName)
	case err != nil && !apierrors.IsNotFound(err):
		return err
	}
	// The notifier's own records: group state and the read model.
	if s.r.Management.Kube != nil {
		if err = s.cleanupAlertState(ctx, ns); err != nil {
			return err
		}
	}
	names := []string{AlertIngestSecretName}
	if s.o.Spec.SREAgent == nil || !s.o.DeletionTimestamp.IsZero() {
		names = append(names, MirrorPullSecret)
	}
	for _, name := range names {
		if err = s.deleteOwnedNamed(ctx, s.r.Management, "v1", "secrets", ns, name); err != nil {
			return err
		}
	}
	return nil
}

// cleanupAlertState deletes the notifier's group records and read model of
// this organization; other ConfigMaps of the shared namespace stay.
func (s *session) cleanupAlertState(ctx context.Context, ns string) error {
	cms := s.r.Management.Kube.CoreV1().ConfigMaps(ns)
	records, err := cms.List(ctx, metav1.ListOptions{LabelSelector: alertnotifier.OrganizationLabel + "=" + s.o.Name})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if records != nil {
		for _, cm := range records.Items {
			if cm.Labels[alertnotifier.GroupLabel] != "true" && cm.Name != alertnotifier.DefaultViewConfigMap {
				continue
			}
			if err = cms.Delete(ctx, cm.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}
