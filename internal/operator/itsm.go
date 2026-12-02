package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	api "github.com/tym83/aep/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ITSMCondition reports the organization's ITSM bridge: the Flux
// HelmRelease of the aep-itsm-bridge chart in the bridge namespace.
const ITSMCondition = "ITSMBridgeReady"

const (
	// ITSMReleaseName names the HelmRelease and its Helm release. It equals
	// the release name of a bridge installed by hand with `helm install itsm`,
	// so Flux takes such a release over instead of installing a second one.
	ITSMReleaseName = "itsm"
	// ITSMNamespaceLabel marks a bridge namespace the operator created; only
	// such a namespace is deleted with the bridge.
	ITSMNamespaceLabel = "aep.aenix.io/itsm-bridge"
	// DefaultITSMNamespaceTemplate names the bridge namespace; {org} is the
	// organization name.
	DefaultITSMNamespaceTemplate = "itsm-{org}"
	// DefaultITSMChart is the bridge chart in the AEP chart repository.
	DefaultITSMChart = "aep-itsm-bridge"
	itsmInterval     = "10m"
	itsmRetries      = int64(3)
)

// ITSMClientID is the Keycloak client the bridge authenticates to the change
// service with.
func ITSMClientID(org string) string { return "aep-itsm-" + org }

// ITSMClientSecretName is the operator-owned Secret in the bridge namespace
// carrying the credentials of ITSMClientID.
func ITSMClientSecretName(org string) string { return ITSMClientID(org) + "-client" }

// ITSMGroup is the realm group of the bridge's service account. The change
// service lets members of any aep-<org>-* group read the organization's
// changes and add notes; the group is not a role, so it grants nothing else
// (no change creation, no decision, no tenant access).
func ITSMGroup(org string) string { return "aep-" + org + "-itsm" }

// ITSMDerivedConfig are the chart config keys the operator derives; spec.itsm
// may not set them.
var ITSMDerivedConfig = []string{"organization", "changeNamespace", "aepUrl", "aepTokenUrl", "aepClientId", "confirmationUrl", "adapter", "vendorUrl"}

// ITSMNamespace is the bridge namespace of org.
func (o Options) ITSMNamespace(org string) string {
	return strings.ReplaceAll(orDefault(o.ITSMNamespaceTemplate, DefaultITSMNamespaceTemplate), "{org}", org)
}

// itsmError is a failure of the bridge with its own condition reason.
type itsmError struct{ reason, message string }

func (e *itsmError) Error() string { return e.message }

func itsmReason(err error) string {
	var failure *itsmError
	if errors.As(err, &failure) {
		return failure.reason
	}
	return ""
}

// validateITSM checks what the CRD schema may not have checked: an
// Organization stored before the CRD carried spec.itsm, or a CRD left behind
// on upgrade.
func validateITSM(o *api.Organization) error {
	spec := o.Spec.ITSM
	if spec == nil {
		return nil
	}
	if !slices.Contains([]string{"servicenow", "jira", "webhook"}, spec.Adapter) {
		return fmt.Errorf("spec.itsm.adapter must be servicenow, jira or webhook")
	}
	if spec.CredentialsSecret == "" {
		return fmt.Errorf("spec.itsm.credentialsSecret is required")
	}
	var derived []string
	for _, key := range ITSMDerivedConfig {
		if _, ok := spec.Config[key]; ok {
			derived = append(derived, key)
		}
	}
	if len(derived) > 0 {
		return fmt.Errorf("spec.itsm.config must not set %s: the operator derives it", strings.Join(derived, ", "))
	}
	for key, raw := range spec.Config {
		var v any
		if err := json.Unmarshal(raw.Raw, &v); err != nil {
			return fmt.Errorf("spec.itsm.config.%s is not valid JSON: %v", key, err)
		}
	}
	for _, t := range spec.Tiers {
		if !slices.Contains(Tiers(o), t) {
			return fmt.Errorf("spec.itsm.tiers names %s, which is not a tier of the organization", t)
		}
	}
	return nil
}

// itsmTiers are the tiers whose tenant namespaces the bridge reads.
func itsmTiers(o *api.Organization) []string {
	if len(o.Spec.ITSM.Tiers) > 0 {
		return o.Spec.ITSM.Tiers
	}
	return Tiers(o)
}

// itsmTokenURL is the token endpoint the bridge requests change service
// tokens from: the configured one, or the operator's Keycloak realm.
func (s *session) itsmTokenURL() string {
	if s.r.Options.ITSMAEPTokenURL != "" {
		return s.r.Options.ITSMAEPTokenURL
	}
	if s.r.Options.KeycloakURL == "" || s.r.Options.KeycloakRealm == "" {
		return ""
	}
	return s.tokenURL()
}

// ITSMHelmRelease renders the bridge HelmRelease of o. Every value naming the
// organization, the change service or the identity provider is derived; the
// adapter keys come from spec.itsm.config. clientSecret makes the pod read
// AEP_CLIENT_SECRET from the operator's client Secret instead of the
// credentials Secret.
func ITSMHelmRelease(o *api.Organization, opt Options, tokenURL string, clientSecret bool) (*unstructured.Unstructured, error) {
	spec := o.Spec.ITSM
	ns := opt.ITSMNamespace(o.Name)
	config := M{}
	for key, raw := range spec.Config {
		var v any
		if err := json.Unmarshal(raw.Raw, &v); err != nil {
			return nil, fmt.Errorf("spec.itsm.config.%s: %w", key, err)
		}
		config[key] = v
	}
	if _, ok := config["clientId"]; !ok {
		config["clientId"] = ITSMClientID(o.Name)
	}
	config["organization"] = o.Name
	config["changeNamespace"] = TenantNamespace(o.Name, "")
	config["adapter"] = spec.Adapter
	if spec.VendorURL != "" {
		config["vendorUrl"] = spec.VendorURL
	}
	config["aepUrl"] = opt.ITSMAEPURL
	config["aepTokenUrl"] = tokenURL
	config["aepClientId"] = ITSMClientID(o.Name)
	config["confirmationUrl"] = opt.ITSMConfirmationURL
	values := M{
		"credentialsSecret": spec.CredentialsSecret,
		"tiers":             stringsAny(itsmTiers(o)),
		"config":            config,
	}
	if clientSecret {
		values["aepClientSecret"] = M{"name": ITSMClientSecretName(o.Name), "key": "client-secret"}
	}
	// The chart already carries the release's aepVersion and image digests;
	// only the mirror and its pull credential are installation-specific.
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
		"chart": orDefault(opt.ITSMChartName, DefaultITSMChart),
		"sourceRef": M{
			"kind":      orDefault(opt.ITSMChartSourceKind, "HelmRepository"),
			"name":      opt.ITSMChartSourceName,
			"namespace": opt.ITSMChartSourceNamespace,
		},
	}
	if opt.ITSMChartVersion != "" {
		chart["version"] = opt.ITSMChartVersion
	}
	hr := obj(helmAPI, "HelmRelease", ns, ITSMReleaseName, M{
		"interval":         itsmInterval,
		"releaseName":      ITSMReleaseName,
		"storageNamespace": ns,
		"chart":            M{"spec": chart},
		// Drift detection restores the chart's Roles in the tenant
		// namespaces when the Organization and its tenants are recreated.
		"driftDetection": M{"mode": "enabled"},
		"install":        M{"remediation": M{"retries": itsmRetries}},
		"upgrade":        M{"remediation": M{"retries": itsmRetries}},
		"values":         values,
	})
	hr.SetLabels(map[string]string{ITSMNamespaceLabel: "true"})
	return hr, nil
}

// itsmMessage is the ITSMBridgeReady message after a successful step.
func (s *session) itsmStepMessage() string { return s.itsmMessage }

// itsmStepReason is the ITSMBridgeReady reason after a successful step.
func (s *session) itsmStepReason() string { return s.itsmOKReason }

// itsm runs the organization's ITSM bridge: the bridge namespace, the
// HelmRelease Flux installs the chart from, and its readiness. Without
// spec.itsm it removes what the operator created.
func (s *session) itsm(ctx context.Context) error {
	if s.o.Spec.ITSM == nil {
		s.itsmMessage, s.itsmOKReason = "ITSM bridge not configured", "NotConfigured"
		return s.cleanupITSM(ctx)
	}
	s.itsmOKReason = ""
	if err := validateITSM(s.o); err != nil {
		return &itsmError{reason: "InvalidSpec", message: err.Error()}
	}
	opt := s.r.Options
	tokenURL := s.itsmTokenURL()
	var missing []string
	for _, v := range []struct{ name, value string }{{"itsm.aepUrl", opt.ITSMAEPURL}, {"itsm.confirmationUrl", opt.ITSMConfirmationURL}, {"itsm.aepTokenUrl (or keycloak.url and keycloak.realm)", tokenURL}, {"itsm.chart.sourceRef", opt.ITSMChartSourceName}} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return &itsmError{reason: "NotConfigured", message: "the operator values " + strings.Join(missing, ", ") + " are not set"}
	}
	ns, err := s.ensureITSMNamespace(ctx)
	if err != nil {
		return err
	}
	if err = copyMirrorPull(ctx, opt, s.r.Management, s.r.Management, organizationOwner(s.o), []string{ns}); err != nil {
		return err
	}
	hr, err := ITSMHelmRelease(s.o, opt, tokenURL, s.manageKeycloakClients())
	if err != nil {
		return &itsmError{reason: "InvalidSpec", message: err.Error()}
	}
	if err = s.r.Management.apply(ctx, s.o, "helmreleases", hr); err != nil {
		return err
	}
	live, err := s.r.Management.get(ctx, helmAPI, "helmreleases", ns, ITSMReleaseName)
	if err != nil {
		return err
	}
	status, reason, message := fluxReady(live)
	switch {
	case status == "True" && ready(live):
		s.itsmMessage = "HelmRelease " + ns + "/" + ITSMReleaseName + ": " + message
		return nil
	case status == "False" && helmObserved(live):
		return &itsmError{reason: "ReleaseFailed", message: "HelmRelease " + ns + "/" + ITSMReleaseName + ": " + reason + ": " + message}
	}
	return pending("waiting for Flux to install HelmRelease %s/%s", ns, ITSMReleaseName)
}

// helmObserved reports whether the controller has processed the current spec.
func helmObserved(u *unstructured.Unstructured) bool {
	gen, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	return found && gen >= u.GetGeneration()
}

// ensureITSMNamespace creates the bridge namespace, marked as the operator's
// own, unless it exists. An existing namespace, such as the one of a bridge
// installed by hand or created by the platform repository, is used as it is
// and never adopted, so it outlives the bridge.
func (s *session) ensureITSMNamespace(ctx context.Context) (string, error) {
	ns := s.r.Options.ITSMNamespace(s.o.Name)
	live, err := s.r.Management.get(ctx, "v1", "namespaces", "", ns)
	switch {
	case err == nil:
		if live.GetDeletionTimestamp() != nil {
			return "", pending("waiting for namespace %s to be deleted before recreating the ITSM bridge", ns)
		}
		return ns, nil
	case !apierrors.IsNotFound(err):
		return "", err
	}
	u := obj("v1", "Namespace", "", ns, nil)
	u.SetLabels(map[string]string{OwnerLabel: string(s.o.UID), ITSMNamespaceLabel: "true"})
	if _, err = s.r.Management.resource("v1", "namespaces", "").Create(ctx, u, metav1.CreateOptions{FieldManager: "aep-operator"}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	return ns, nil
}

// cleanupITSM removes the bridge: the HelmRelease first, waiting while Flux
// uninstalls the release (its finalizer), then the operator's Secrets in the
// bridge namespace, then the namespace when the operator created it.
// Objects of other owners stay.
func (s *session) cleanupITSM(ctx context.Context) error {
	ns := s.r.Options.ITSMNamespace(s.o.Name)
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", ns, ITSMReleaseName)
	switch {
	case err == nil && hr.GetLabels()[OwnerLabel] == string(s.o.UID):
		if hr.GetDeletionTimestamp() == nil {
			if err = s.deleteObject(ctx, s.r.Management, "helmreleases", hr); err != nil {
				return err
			}
		}
		return pending("waiting for Flux to uninstall HelmRelease %s/%s", ns, ITSMReleaseName)
	case err != nil && !apierrors.IsNotFound(err):
		return err
	}
	for _, name := range []string{ITSMClientSecretName(s.o.Name), MirrorPullSecret} {
		if err = s.deleteOwnedNamed(ctx, s.r.Management, "v1", "secrets", ns, name); err != nil {
			return err
		}
	}
	live, err := s.r.Management.get(ctx, "v1", "namespaces", "", ns)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if live.GetLabels()[ITSMNamespaceLabel] != "true" || live.GetLabels()[OwnerLabel] != string(s.o.UID) || live.GetDeletionTimestamp() != nil {
		return nil
	}
	return s.deleteObject(ctx, s.r.Management, "namespaces", live)
}
