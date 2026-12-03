package operator

import (
	"context"
	"errors"
	"fmt"
	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
	"sync"
	"time"
)

type Options struct {
	AIGatewayURL                                                                        string
	AIBootstrapNamespace                                                                string
	SREAgentChartName, SREAgentChartVersion                                             string
	SREAgentChartSourceKind, SREAgentChartSourceName, SREAgentChartSourceNamespace      string
	SREAgentMCPURL, SREAgentTokenURL, SREAgentIssuer, SREAgentAudience, SREAgentJWKSURL string
	MCPAgentLabels                                                                      map[string]string
	ArgoCDHostTemplate, ArgoCDChartURL, VCSWebhookURL                                   string
	// ArgoCDACMEServer, when set, makes the operator issue the Argo CD host
	// certificate through cert-manager in the tier cluster with this ACME server.
	ArgoCDACMEServer                                                                      string
	RegistryInsecure                                                                      bool
	ImageRegistryMirror, ChartRegistryMirror, RegistrySecret, RegistryCASecret            string
	PolicyBundleRepository, KyvernoChartURL                                               string
	PruneBootstrapBindings                                                                bool
	BootstrapBindingSystemClients                                                         string
	RestoreVerification                                                                   bool
	Namespace, CPSecret, CPFile, CPNamespace, CPCluster, GatewayHostTemplate, BridgeImage string
	TenantEgressWorkaround, KeycloakEnabled                                               bool
	KeycloakURL, KeycloakRealm, KeycloakCredentialsSecret                                 string
	// KeycloakIdPAlias names the realm's identity provider (OIDC or SAML
	// broker) whose external groups spec.access lists. Empty maps nothing.
	KeycloakIdPAlias string
	// KeycloakIdPGroupsClaim is the claim (OIDC) or attribute (SAML) of that
	// provider carrying the external group names.
	KeycloakIdPGroupsClaim string
	// KeycloakManageClients lets the operator create, adopt and delete the
	// organization's Keycloak clients and write their credentials; it takes
	// effect only with KeycloakEnabled.
	KeycloakManageClients bool
	// DefaultControlPlane names the ControlPlane serving Organizations
	// without controlPlaneRef when no legacy aep-cp kubeconfig is configured.
	DefaultControlPlane string
	// ChangeRelease is the aep-change Helm release whose ServiceAccounts
	// <release>-api and <release>-controller in ChangeNamespace receive
	// access to every organization namespace; empty grants none.
	ChangeRelease, ChangeNamespace string
	// ChangeSecretNameTemplate names the organization's OpenChoreo credential
	// Secret read by the change controller; {org} is the organization name.
	ChangeSecretNameTemplate string
	// ChangeGitOps enables the change service's GitOps source: its
	// ServiceAccount <release>-gitops gets organization access, and every
	// Organization with a repository gets its read credential and webhook
	// secret in tenant-<org>.
	ChangeGitOps bool
	// ChangeGitOpsWebhookURL is the base URL of the source's webhook
	// endpoint; the operator registers <url>/<org> on the organization
	// repository for merge request events. Empty registers nothing.
	ChangeGitOpsWebhookURL string
	// MCPRelease is the aep-mcp Helm release whose ServiceAccount <release> in
	// MCPNamespace reads every tier namespace; empty grants none.
	MCPRelease, MCPNamespace string
	// ITSMNamespaceTemplate names the bridge namespace of an Organization
	// with spec.itsm; {org} is the organization name.
	ITSMNamespaceTemplate string
	// ITSMChartName, ITSMChartVersion and ITSMChartSource* select the
	// aep-itsm-bridge chart the bridge HelmReleases install; an empty
	// version follows the newest chart of the source.
	ITSMChartName, ITSMChartVersion                                    string
	ITSMChartSourceKind, ITSMChartSourceName, ITSMChartSourceNamespace string
	// ITSMAEPURL is the change service URL, ITSMAEPTokenURL the token
	// endpoint (default the Keycloak realm's), ITSMConfirmationURL the
	// approval UI base URL the bridge links to.
	ITSMAEPURL, ITSMAEPTokenURL, ITSMConfirmationURL string
	// ITSMAEPAudience, when set, is added to the access tokens of the
	// aep-itsm-<org> clients: the change service's oidc.audience.
	ITSMAEPAudience string
	// AuditNamespace is the namespace of the shared audit forwarder, where
	// organization audit configurations, destination Secrets and status
	// live; default aep-system.
	AuditNamespace string
	// AuditCASecret is the forwarder's serving certificate Secret in
	// AuditNamespace whose ca.crt API servers trust; default aep-audit-tls.
	AuditCASecret string
	// AlertingChartName, AlertingChartVersion and AlertingChartSource*
	// select the aep-alert-notifier chart of spec.alerting.
	AlertingChartName, AlertingChartVersion                                        string
	AlertingChartSourceKind, AlertingChartSourceName, AlertingChartSourceNamespace string
	// AlertingReadAPIServiceAccount (namespace/name) may read each
	// notifier's read model.
	AlertingReadAPIServiceAccount string
	// AlertingTrustedServiceAccounts may post to every notifier with a
	// projected token (the platform alert router).
	AlertingTrustedServiceAccounts []string
}
type Reconciler struct {
	client.Client
	Management   *Cluster
	Options      Options
	Recorder     record.EventRecorder
	ResolveHost  hostResolver
	hookMu       sync.Mutex
	hookAttempts map[string]time.Time

	// OpenBaoURL returns the operator's address of the control plane OpenBao
	// in a tenant namespace; nil uses its in-cluster Service.
	OpenBaoURL func(namespace string) string
	// ServiceAccountIssuer returns a tier cluster's service account issuer
	// and signing keys (JWKS); nil asks the cluster's discovery endpoints.
	ServiceAccountIssuer func(context.Context, *Cluster) (string, []byte, error)
}
type session struct {
	vcsVerified bool
	r           *Reconciler
	o           *api.Organization
	cp          *Cluster
	tiers       map[string]*Cluster
	gateway     string
	// resolved is the aep-cp serving the Organization, once resolved.
	resolved *controlPlaneTarget
	// gitopsMessage is the GitOpsReady message after a successful step.
	gitopsMessage string
	// projectBindingsMessage is the ProjectBindingsReady message after a
	// successful step.
	projectBindingsMessage string
	// itsmMessage and itsmOKReason are the ITSMBridgeReady message and
	// reason after a successful step.
	itsmMessage, itsmOKReason         string
	sreAgentMessage, sreAgentOKReason string
	// auditMessages are the success messages of the audit conditions.
	auditMessages map[string]string
	// complianceMessage and complianceOKReason are the
	// ComplianceScanningReady message and reason after a successful step.
	complianceMessage, complianceOKReason string
	alertingState                         alertingState
}

var conditionTypes = []string{"TenantsReady", ComponentAccessCondition, "ClustersReady", "NetworkPathsReady", "DataPlanesConnected", "PoliciesReady", "OpenChoreoNamespaceReady", "BridgesReady", AICondition, "AccessReady", KeycloakClientsCondition, "SecretStoreReady", "VCSReady", GitOpsCondition, ProjectBindingsCondition, "ArgoCDReady", ITSMCondition, SREAgentCondition, AlertingCondition, AlertDeliveryCondition, ComplianceCondition, AuditDestinationsCondition, AuditSourcesCondition, AuditDeliveryCondition}

func retryLimiter() workqueue.TypedRateLimiter[ctrl.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](5*time.Millisecond, 2*time.Minute)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	o := &api.Organization{}
	if e := r.Get(ctx, req.NamespacedName, o); e != nil {
		return ctrl.Result{}, client.IgnoreNotFound(e)
	}
	s := &session{r: r, o: o, tiers: map[string]*Cluster{}}
	s.hardenControlPlane(ctx)
	if e := r.Status().Update(ctx, o); e != nil {
		return ctrl.Result{}, e
	}
	if !o.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, o)
	}
	if slices.Contains(o.Finalizers, finalizer) {
		if e := s.renewCredentials(ctx); e != nil {
			setCondition(o, "BridgesReady", false, "CredentialRenewalFailed", e.Error())
			if err := r.Status().Update(ctx, o); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, e
		}

	}
	if e := Validate(o); e != nil {
		return r.reject(ctx, o, e.Error())
	}
	rejection, e := r.controlPlaneRejection(ctx, o)
	if e != nil {
		return ctrl.Result{}, e
	}
	if rejection != "" {
		return r.reject(ctx, o, rejection)
	}
	// Record an accepted reference before the finalizer marks the
	// Organization as reconciled, so a failed status write cannot turn a
	// reference given at creation into an unannotated late change.
	if o.Spec.ControlPlaneRef != "" && o.Status.ControlPlaneRef == "" {
		o.Status.ControlPlaneRef = o.Spec.ControlPlaneRef
		if e := r.Status().Update(ctx, o); e != nil {
			return ctrl.Result{}, e
		}
	}
	if !slices.Contains(o.Finalizers, finalizer) {
		base := o.DeepCopy()
		o.Finalizers = append(o.Finalizers, finalizer)
		if e := r.Patch(ctx, o, client.MergeFrom(base)); e != nil {
			return ctrl.Result{}, e
		}
	}
	return r.runSteps(ctx, o, s.steps())
}

// reject records an invalid Organization; nothing is reconciled until it changes.
func (r *Reconciler) reject(ctx context.Context, o *api.Organization, message string) (ctrl.Result, error) {
	for _, t := range conditionTypes {
		setCondition(o, t, false, "InvalidSpec", message)
	}
	o.Status.Phase = "Rejected"
	return ctrl.Result{RequeueAfter: time.Minute}, r.Status().Update(ctx, o)
}

// steps lists the organization reconcile steps in dependency order.
func (s *session) steps() []reconcileStep {
	return []reconcileStep{
		{name: "TenantsReady", run: s.tenants},
		// Component service accounts need only the tenant namespaces.
		{name: ComponentAccessCondition, run: s.componentAccess},
		// Root etcd must be reachable before a control plane can become Ready.
		{name: "NetworkPathsReady", run: s.workaround, partial: true},
		// Tier clusters receive the gateway host of a managed control plane,
		// and everything after them talks to it.
		{name: "ClustersReady", run: s.controlPlaneReady, partial: true, reason: controlPlaneNotReadyReason},
		{name: "ClustersReady", run: s.clusters},
		{name: "NetworkPathsReady", run: s.network},
		// Policies need only the tier cluster. Delivering them after the data
		// plane deadlocks when a policy blocks the data plane's own upgrade:
		// the corrected bundle could never arrive.
		{name: "PoliciesReady", run: s.policies},
		{name: "DataPlanesConnected", run: s.delivery, partial: true},
		{name: "OpenChoreoNamespaceReady", run: s.openChoreo},
		{name: "DataPlanesConnected", run: s.connected},
		{name: "SecretStoreReady", run: s.secretStore},
		{name: "AccessReady", run: s.access},
		// Clients after the groups; Argo CD and builds read their Secrets.
		{name: KeycloakClientsCondition, run: s.keycloakClients, message: s.keycloakClientsMessage},
		{name: "BridgesReady", run: s.bridges},
		{name: AICondition, run: s.ai, message: s.aiMessage},
		{name: "VCSReady", run: s.vcs},
		// The organization repository confines its identity before Flux
		// applies anything; it reads the same VCS read credential.
		{name: GitOpsCondition, run: s.gitops, message: func() string { return s.gitopsMessage }, reason: gitOpsReason},
		// Projects, including those the repository just applied, get their
		// first environment binding; production is never bound.
		{name: ProjectBindingsCondition, run: s.projectBindings, message: func() string { return s.projectBindingsMessage }},
		{name: "ArgoCDReady", run: s.argocd},
		// The bridge reads ChangeRequests in tenant-<org> and authenticates
		// with the client written by the Keycloak step.
		{name: SREAgentCondition, run: s.sreAgent, message: s.sreAgentStepMessage, okReason: s.sreAgentStepReason, reason: sreAgentReason},
		{name: ITSMCondition, run: s.itsm, message: s.itsmStepMessage, okReason: s.itsmStepReason, reason: itsmReason},
		// Audit delivery reads the forwarder status the configuration step
		// waits for; sources and delivery are reported from it.
		{name: AuditDestinationsCondition, run: s.auditDestinations, message: s.auditStepMessage(AuditDestinationsCondition), okReason: s.auditStepReason, reason: auditReason},
		{name: AuditSourcesCondition, run: s.auditSources, message: s.auditStepMessage(AuditSourcesCondition), okReason: s.auditStepReason, reason: auditReason},
		{name: AuditDeliveryCondition, run: s.auditDelivery, message: s.auditStepMessage(AuditDeliveryCondition), okReason: s.auditStepReason, reason: auditReason},
		// Paging never waits for the SRE agent; RCA is an optional consumer.
		{name: AlertingCondition, run: s.alerting, message: s.alertingStepMessage, okReason: s.alertingStepReason, reason: alertingReason},
		{name: AlertDeliveryCondition, run: s.alertDelivery, message: s.alertDeliveryStepMessage, okReason: s.alertDeliveryStepReason, reason: alertingReason},
		// Scanners depend on the baseline bundle that admits their namespace.
		{name: ComplianceCondition, run: s.complianceScanning, message: s.complianceStepMessage, okReason: s.complianceStepReason, reason: complianceReason},
	}
}

type reconcileStep struct {
	name string
	run  func(context.Context) error
	// partial steps are the first half of a condition completed by a later
	// step; success does not mark the condition True.
	partial bool
	// nonBlocking failures leave later steps running.
	nonBlocking bool
	// holdsReady failures, when nonBlocking, keep the phase Pending after
	// all other steps succeeded.
	holdsReady bool
	// holds, when set, decides holdsReady for each failure.
	holds func(error) bool
	// reason, when it returns non-empty, replaces the failure reason.
	reason func(error) string
	// message replaces the success message.
	message func() string
	// okReason, when it returns non-empty, replaces the success reason.
	okReason func() string
}

// stepStatus is the status surface of a resource driven by runReconcileSteps.
type stepStatus interface {
	// conditionTypes are reset to Pending when stale for the generation.
	conditionTypes() []string
	conditions() []metav1.Condition
	generation() int64
	setCondition(t string, ok bool, reason, msg string)
	setPhase(string)
	// readyPhase is the phase after every step succeeded.
	readyPhase() string
	updateStatus(context.Context) error
}

// organizationStatus adapts an Organization to the step runner.
type organizationStatus struct {
	r *Reconciler
	o *api.Organization
}

func (s organizationStatus) conditionTypes() []string       { return conditionTypes }
func (s organizationStatus) conditions() []metav1.Condition { return s.o.Status.Conditions }
func (s organizationStatus) generation() int64              { return s.o.Generation }
func (s organizationStatus) setPhase(phase string)          { s.o.Status.Phase = phase }
func (s organizationStatus) updateStatus(ctx context.Context) error {
	return s.r.Status().Update(ctx, s.o)
}
func (s organizationStatus) setCondition(t string, ok bool, reason, msg string) {
	setCondition(s.o, t, ok, reason, msg)
}
func (s organizationStatus) readyPhase() string {
	if !meta.IsStatusConditionTrue(s.o.Status.Conditions, "ControlPlaneHardened") {
		return "Pending"
	}
	return "Ready"
}

// organizationStepPolicy marks the Organization steps that do not block the
// others. Policy delivery is observable independently of organization access.
func organizationStepPolicy(o *api.Organization, steps []reconcileStep) []reconcileStep {
	out := slices.Clone(steps)
	for i := range out {
		switch out[i].name {
		case "VCSReady":
			out[i].nonBlocking = true
			out[i].message = func() string {
				if o.Spec.VCS == nil {
					return "Corporate VCS not configured"
				}
				return "Desired state verified"
			}
		case GitOpsCondition:
			// Repository content is the developers'; a failing revision
			// does not hold the Organization.
			out[i].nonBlocking = true
		case AuditDestinationsCondition, AuditSourcesCondition, AuditDeliveryCondition:
			// Audit delivery depends on external SIEMs and sources; it is
			// reported, not a reason to hold the Organization.
			out[i].nonBlocking = true
		case ITSMCondition, SREAgentCondition, AlertingCondition, AlertDeliveryCondition, ComplianceCondition:
			// Like the organization repository, the bridge is one
			// integration: an install in progress or a failing release does
			// not hold the Organization.
			out[i].nonBlocking = true
		case ProjectBindingsCondition:
			// A project that cannot be bound breaks that project only.
			out[i].nonBlocking = true
		case "ArgoCDReady":
			out[i].nonBlocking = true
			out[i].message = func() string {
				if o.Status.ArgoCDURL != "" {
					return o.Status.ArgoCDURL
				}
				return "Argo CD disabled"
			}
		case AICondition:
			out[i].nonBlocking, out[i].holdsReady = true, true
		case ComponentAccessCondition:
			// A missing grant breaks a component for this organization only;
			// the Organization stays Pending until it is fixed.
			out[i].nonBlocking, out[i].holdsReady = true, true
		case KeycloakClientsCondition:
			// A missing client breaks one feature of this organization only.
			out[i].nonBlocking, out[i].holdsReady = true, true
		case "SecretStoreReady":
			out[i].nonBlocking, out[i].holds, out[i].reason = true, secretStoreHolds, secretStoreReason
		case "PoliciesReady":
			out[i].nonBlocking, out[i].holdsReady = true, true
			out[i].reason = func(err error) string {
				if errors.Is(err, errCosignKeyMissing) {
					return "CosignKeyMissing"
				}
				return ""
			}
		}
	}
	return out
}

func (r *Reconciler) runSteps(ctx context.Context, o *api.Organization, steps []reconcileStep) (ctrl.Result, error) {
	return runReconcileSteps(ctx, organizationStatus{r: r, o: o}, organizationStepPolicy(o, steps))
}

// runReconcileSteps runs steps in order and records one condition per step
// name. A blocking failure marks later steps DependencyPending and stops.
func runReconcileSteps(ctx context.Context, st stepStatus, steps []reconcileStep) (ctrl.Result, error) {
	st.setPhase("Reconciling")
	for _, t := range st.conditionTypes() {
		if c := meta.FindStatusCondition(st.conditions(), t); c == nil || c.ObservedGeneration != st.generation() {
			st.setCondition(t, false, "Pending", "Waiting for dependencies")
		}
	}
	held := false
	for index, step := range steps {
		err := step.run(ctx)
		if err != nil {
			var waiting *pendingError
			reason := "Retrying"
			if errors.As(err, &waiting) {
				reason = "Pending"
			}
			if step.reason != nil {
				if custom := step.reason(err); custom != "" {
					reason = custom
				}
			}
			st.setCondition(step.name, false, reason, err.Error())
			if step.nonBlocking {
				holds := step.holdsReady
				if step.holds != nil {
					holds = step.holds(err)
				}
				held = held || holds
				continue
			}
			for _, dependent := range steps[index+1:] {
				if dependent.name != step.name {
					st.setCondition(dependent.name, false, "DependencyPending", "Waiting for "+step.name)
				}
			}
			st.setPhase("Pending")
			if e := st.updateStatus(ctx); e != nil {
				return ctrl.Result{}, e
			}
			if waiting != nil {
				return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
			}
			return ctrl.Result{}, fmt.Errorf("%s: %w", step.name, err)
		}
		if !step.partial {
			message := "Desired state verified"
			if step.message != nil {
				message = step.message()
			}
			reason := "Reconciled"
			if step.okReason != nil {
				if custom := step.okReason(); custom != "" {
					reason = custom
				}
			}
			st.setCondition(step.name, true, reason, message)
		}
	}
	if held {
		st.setPhase("Pending")
		if err := st.updateStatus(ctx); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	st.setPhase(st.readyPhase())
	return ctrl.Result{RequeueAfter: time.Minute}, st.updateStatus(ctx)
}
func setCondition(o *api.Organization, t string, ok bool, reason, msg string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&o.Status.Conditions, metav1.Condition{Type: t, Status: status, ObservedGeneration: o.Generation, Reason: reason, Message: msg})
}
