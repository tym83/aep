package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	api "github.com/tym83/aep/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// SREAgentCondition reports the organization's SRE agent: the Flux
// HelmRelease of the aep-sre-agent chart in the agent namespace.
const SREAgentCondition = "SREAgentReady"

const (
	// SREAgentReleaseName names the HelmRelease and its Helm release. It equals
	// the release name of an agent installed by hand with `helm install sre-agent`,
	// so Flux takes such a release over instead of installing a second one.
	SREAgentReleaseName = "sre-agent"
	// SREAgentNamespaceLabel marks an agent namespace the operator created; only
	// such a namespace is deleted with the agent.
	SREAgentNamespaceLabel = "aep.aenix.io/sre-agent"
	// DefaultSREAgentChart is the agent chart in the AEP chart repository.
	DefaultSREAgentChart = "aep-sre-agent"
	sreAgentInterval     = "10m"
	sreAgentRetries      = int64(3)
)

// SREAgentClientID is the Keycloak client the agent authenticates to the MCP
// service with.
func SREAgentClientID(org string) string { return "aep-" + org + "-sre-agent" }

// SREAgentClientSecretName is the operator-owned Secret in the agent namespace
// carrying the credentials of SREAgentClientID.
func SREAgentClientSecretName(org string) string { return SREAgentClientID(org) + "-client" }

// SREAgentNamespace is the namespace expected by the agent and alert router.
func (o Options) SREAgentNamespace(org string) string { return "aep-" + org }

// sreAgentError is a failure of the agent with its own condition reason.
type sreAgentError struct{ reason, message string }

func (e *sreAgentError) Error() string { return e.message }

func sreAgentReason(err error) string {
	var failure *sreAgentError
	if errors.As(err, &failure) {
		return failure.reason
	}
	return ""
}

// validateSREAgent checks what the CRD schema may not have checked: an
// Organization stored before the CRD carried spec.sreAgent, or a CRD left behind
// on upgrade.
func validateSREAgent(o *api.Organization) error {
	spec := o.Spec.SREAgent
	if spec != nil && (spec.SecretName == SREAgentClientSecretName(o.Name) || spec.SecretName == MirrorPullSecret) {
		return fmt.Errorf("spec.sreAgent.secretName must not name an operator credential Secret")
	}
	if spec != nil && (spec.SecretName == "" || spec.LLM.BaseURL == "" || spec.LLM.ModelName == "") {
		return fmt.Errorf("spec.sreAgent requires secretName, llm.baseUrl and llm.modelName")
	}
	return nil
}

// sreAgentTokenURL is the token endpoint the agent requests MCP
// tokens from: the configured one, or the operator's Keycloak realm.
func (s *session) sreAgentTokenURL() string {
	if s.r.Options.SREAgentTokenURL != "" {
		return s.r.Options.SREAgentTokenURL
	}
	if s.r.Options.KeycloakURL == "" || s.r.Options.KeycloakRealm == "" {
		return ""
	}
	return s.tokenURL()
}

// SREAgentHelmRelease derives the agent values and preserves the release identity
// of hand-installed sre-agent releases in aep-<org>.
func SREAgentHelmRelease(o *api.Organization, opt Options, tokenURL string, clientSecret bool) (*unstructured.Unstructured, error) {
	spec := o.Spec.SREAgent
	ns := opt.SREAgentNamespace(o.Name)
	values := M{
		"organization": o.Name, "secretName": spec.SecretName,
		"llm":    M{"baseUrl": spec.LLM.BaseURL, "modelName": spec.LLM.ModelName},
		"mcpUrl": opt.SREAgentMCPURL, "oauth": M{"tokenUrl": tokenURL},
		"jwt": M{"issuer": opt.SREAgentIssuer, "audience": opt.SREAgentAudience, "jwksUrl": opt.SREAgentJWKSURL},
	}
	if spec.ReportBackend != "" {
		values["reportBackend"] = spec.ReportBackend
	}
	if clientSecret {
		values["oauthClientSecret"] = M{"name": SREAgentClientSecretName(o.Name), "key": "client-secret"}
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
		"chart": orDefault(opt.SREAgentChartName, DefaultSREAgentChart),
		"sourceRef": M{
			"kind":      orDefault(opt.SREAgentChartSourceKind, "HelmRepository"),
			"name":      opt.SREAgentChartSourceName,
			"namespace": opt.SREAgentChartSourceNamespace,
		},
	}
	if opt.SREAgentChartVersion != "" {
		chart["version"] = opt.SREAgentChartVersion
	}
	hr := obj(helmAPI, "HelmRelease", ns, SREAgentReleaseName, M{
		"interval":         sreAgentInterval,
		"releaseName":      SREAgentReleaseName,
		"storageNamespace": ns,
		"chart":            M{"spec": chart},
		// Drift detection restores the agent resources after manual changes.
		"driftDetection": M{"mode": "enabled"},
		"install":        M{"remediation": M{"retries": sreAgentRetries}},
		"upgrade":        M{"remediation": M{"retries": sreAgentRetries}},
		"values":         values,
	})
	hr.SetLabels(map[string]string{SREAgentNamespaceLabel: "true"})
	return hr, nil
}

// sreAgentMessage is the SREAgentReady message after a successful step.
func (s *session) sreAgentStepMessage() string { return s.sreAgentMessage }

// sreAgentStepReason is the SREAgentReady reason after a successful step.
func (s *session) sreAgentStepReason() string { return s.sreAgentOKReason }

// sreAgent runs the organization's SRE agent: the agent namespace, the
// HelmRelease Flux installs the chart from, and its readiness. Without
// spec.sreAgent it removes what the operator created.
func (s *session) sreAgent(ctx context.Context) error {
	if s.o.Spec.SREAgent == nil {
		s.sreAgentMessage, s.sreAgentOKReason = "SRE agent not configured", "NotConfigured"
		return s.cleanupSREAgent(ctx)
	}
	s.sreAgentOKReason = ""
	if err := validateSREAgent(s.o); err != nil {
		return &sreAgentError{reason: "InvalidSpec", message: err.Error()}
	}
	opt := s.r.Options
	tokenURL := s.sreAgentTokenURL()
	var missing []string
	for _, v := range []struct{ name, value string }{{"sreAgent.mcpUrl", opt.SREAgentMCPURL}, {"sreAgent.oauth.tokenUrl (or keycloak.url and keycloak.realm)", tokenURL}, {"sreAgent.jwt.issuer", opt.SREAgentIssuer}, {"sreAgent.jwt.audience", opt.SREAgentAudience}, {"sreAgent.jwt.jwksUrl", opt.SREAgentJWKSURL}, {"sreAgent.chart.sourceRef", opt.SREAgentChartSourceName}, {"componentAccess.mcp.release", opt.MCPRelease}, {"componentAccess.mcp.namespace", opt.MCPNamespace}} {
		if v.value == "" {
			missing = append(missing, v.name)
		}
	}
	if len(missing) > 0 {
		return &sreAgentError{reason: "NotConfigured", message: "the operator values " + strings.Join(missing, ", ") + " are not set"}
	}
	ns, err := s.ensureSREAgentNamespace(ctx)
	if err != nil {
		return err
	}
	if err = copyMirrorPull(ctx, opt, s.r.Management, s.r.Management, organizationOwner(s.o), []string{ns}); err != nil {
		return err
	}
	if err = s.sreAgentNetworkPolicy(ctx, true); err != nil {
		return err
	}
	hr, err := SREAgentHelmRelease(s.o, opt, tokenURL, s.manageKeycloakClients())
	if err != nil {
		return &sreAgentError{reason: "InvalidSpec", message: err.Error()}
	}
	if err = s.r.Management.apply(ctx, s.o, "helmreleases", hr); err != nil {
		return err
	}
	live, err := s.r.Management.get(ctx, helmAPI, "helmreleases", ns, SREAgentReleaseName)
	if err != nil {
		return err
	}
	status, reason, message := fluxReady(live)
	switch {
	case status == "True" && ready(live):
		s.sreAgentMessage = "HelmRelease " + ns + "/" + SREAgentReleaseName + ": " + message
		return nil
	case status == "False" && helmObserved(live):
		return &sreAgentError{reason: "ReleaseFailed", message: "HelmRelease " + ns + "/" + SREAgentReleaseName + ": " + reason + ": " + message}
	}
	return pending("waiting for Flux to install HelmRelease %s/%s", ns, SREAgentReleaseName)
}

// ensureSREAgentNamespace creates the agent namespace, marked as the operator's
// own, unless it exists. An existing namespace, such as the one of an agent
// installed by hand or created by the platform repository, is used as it is
// and never adopted, so it outlives the agent.
func (s *session) ensureSREAgentNamespace(ctx context.Context) (string, error) {
	ns := s.r.Options.SREAgentNamespace(s.o.Name)
	live, err := s.r.Management.get(ctx, "v1", "namespaces", "", ns)
	switch {
	case err == nil:
		if live.GetDeletionTimestamp() != nil {
			return "", pending("waiting for namespace %s to be deleted before recreating the SRE agent", ns)
		}
		return ns, nil
	case !apierrors.IsNotFound(err):
		return "", err
	}
	u := obj("v1", "Namespace", "", ns, nil)
	u.SetLabels(map[string]string{OwnerLabel: string(s.o.UID), SREAgentNamespaceLabel: "true"})
	if _, err = s.r.Management.resource("v1", "namespaces", "").Create(ctx, u, metav1.CreateOptions{FieldManager: "aep-operator"}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	return ns, nil
}

// cleanupSREAgent removes the agent: the HelmRelease first, waiting while Flux
// uninstalls the release (its finalizer), then the operator's Secrets in the
// agent namespace, then the namespace when the operator created it.
// Objects of other owners stay.
func (s *session) cleanupSREAgent(ctx context.Context) error {
	if err := s.sreAgentNetworkPolicy(ctx, false); err != nil {
		return err
	}
	ns := s.r.Options.SREAgentNamespace(s.o.Name)
	hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", ns, SREAgentReleaseName)
	switch {
	case err == nil && hr.GetLabels()[OwnerLabel] == string(s.o.UID):
		if hr.GetDeletionTimestamp() == nil {
			if err = s.deleteObject(ctx, s.r.Management, "helmreleases", hr); err != nil {
				return err
			}
		}
		return pending("waiting for Flux to uninstall HelmRelease %s/%s", ns, SREAgentReleaseName)
	case err != nil && !apierrors.IsNotFound(err):
		return err
	}
	for _, name := range []string{SREAgentClientSecretName(s.o.Name), MirrorPullSecret} {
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
	if live.GetLabels()[SREAgentNamespaceLabel] != "true" || live.GetLabels()[OwnerLabel] != string(s.o.UID) || live.GetDeletionTimestamp() != nil {
		return nil
	}
	return s.deleteObject(ctx, s.r.Management, "namespaces", live)
}
