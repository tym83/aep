package main

import (
	"encoding/json"
	"flag"
	"fmt"
	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/operator"
	"github.com/tym83/aep/internal/version"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"os"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"strings"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}

// settings are the parsed command line beyond the reconciler options.
type settings struct {
	mgmt, fleetHub, fleetCharts, fleetGateway string
	fleetGitOps                               []string
	logOpts                                   zap.Options
}

func run() error {
	r, cli, e := parseFlags(flag.CommandLine, os.Args[1:])
	if e != nil {
		return e
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&cli.logOpts)))
	return start(r, cli)
}

// parseFlags parses and validates the operator command line.
func parseFlags(fs *flag.FlagSet, args []string) (*operator.Reconciler, *settings, error) {
	r := &operator.Reconciler{}
	o := &r.Options
	cli := &settings{}
	fs.StringVar(&o.ArgoCDChartURL, "argocd-chart-url", "https://argoproj.github.io/argo-helm", "Argo CD Helm repository mirror URL")
	fs.StringVar(&o.ArgoCDHostTemplate, "argocd-host-template", "", "Argo CD ingress hostname template with Organization and Tier")
	fs.StringVar(&o.ArgoCDACMEServer, "argocd-acme-server", "", "ACME directory URL for the Argo CD host certificate in the tier cluster; empty uses the ingress default certificate")
	fs.StringVar(&o.VCSWebhookURL, "vcs-webhook-url", "", "OpenChoreo HTTPS /api/v1alpha1/autobuild endpoint; empty disables hook registration")
	fs.StringVar(&o.ImageRegistryMirror, "image-registry-mirror", "", "Mirror registry prefix for every delivered image")
	fs.StringVar(&o.ChartRegistryMirror, "chart-registry-mirror", "", "Mirror registry prefix for OCI charts")
	fs.BoolVar(&o.RegistryInsecure, "registry-insecure", false, "Use HTTP for Flux OCI sources on the configured chart mirror")
	fs.StringVar(&o.RegistrySecret, "registry-secret", "", "Flux authentication Secret in each source namespace")
	fs.StringVar(&o.RegistryCASecret, "registry-ca-secret", "", "Flux CA Secret in each source namespace")
	fs.StringVar(&o.PolicyBundleRepository, "policy-bundle-repository", "oci://ghcr.io/tym83/aep/policies", "OCI repository containing the versioned AEP policy charts")
	fs.StringVar(&o.KyvernoChartURL, "kyverno-chart-url", "oci://ghcr.io/kyverno/charts/kyverno", "Kyverno OCI chart URL; override for air-gap mirror")
	fs.StringVar(&cli.fleetHub, "fleet-hub-config", "", "OCM hub config; empty uses management")
	fs.StringVar(&cli.fleetCharts, "fleet-chart-dir", "", "Enable fleet using locally staged pinned charts")
	fs.StringVar(&cli.fleetGateway, "fleet-gateway-url", "", "Externally reachable wss:// OpenChoreo gateway")
	fs.Func("fleet-gitops-identities", "Comma-separated identities (system:serviceaccount:<ns>:<name>) admitted to write GitOps-sourced ExternalClusters; must match the operator chart's admission policy", func(v string) error {
		cli.fleetGitOps = nil
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id == "" {
				continue
			} else if !strings.HasPrefix(id, "system:serviceaccount:") || strings.Count(id, ":") != 3 {
				return fmt.Errorf("GitOps identity %q is not a service account", id)
			}
			cli.fleetGitOps = append(cli.fleetGitOps, id)
		}
		return nil
	})
	fs.StringVar(&cli.mgmt, "mgmt-kubeconfig", "", "Management kubeconfig; default in-cluster")
	fs.StringVar(&o.Namespace, "namespace", "aep-system", "Operator namespace")
	fs.StringVar(&o.CPSecret, "aepcp-kubeconfig-secret", "", "Management namespace/name Secret, key super-admin.svc")
	fs.StringVar(&o.CPFile, "aepcp-kubeconfig", "", "Local control-plane kubeconfig")
	fs.StringVar(&o.DefaultControlPlane, "default-control-plane", "", "ControlPlane resource serving Organizations without controlPlaneRef; when set, the legacy aep-cp kubeconfig flags may be omitted")
	fs.StringVar(&o.CPNamespace, "aepcp-tenant-namespace", "tenant-aep-cp", "Management namespace containing the aep-cp cluster")
	fs.StringVar(&o.CPCluster, "aepcp-cluster", "aepcp", "Cozystack aep-cp cluster name")
	fs.StringVar(&o.AIBootstrapNamespace, "ai-bootstrap-namespace", "cozy-ai", "Namespace of cozyai bootstrap enrollment ConfigMaps")
	fs.StringVar(&o.AIGatewayURL, "ai-gateway-url", "", "Public HTTPS cozyai gateway base URL")
	fs.StringVar(&o.GatewayHostTemplate, "gateway-host-template", "cluster-gateway.{{.DashedIP}}.nip.io", "Go template with ClusterIP and DashedIP")
	fs.BoolVar(&o.TenantEgressWorkaround, "tenant-egress-workaround", true, "Allow root etcd and ingress until cozystack#5442 ships")
	fs.StringVar(&o.BridgeImage, "bridge-image", "ghcr.io/tym83/aep-bridge:"+version.Version, "Bridge container image (required)")
	fs.BoolVar(&o.PruneBootstrapBindings, "prune-bootstrap-bindings", true, "Remove chart-managed cluster-wide bootstrap authorization bindings")
	fs.StringVar(&o.BootstrapBindingSystemClients, "bootstrap-binding-system-clients", operator.DefaultBootstrapBindingSystemClients, "Comma-separated client IDs exempt from bootstrap binding pruning; empty exempts none")
	fs.BoolVar(&o.KeycloakEnabled, "keycloak-enabled", false, "Create groups in an existing Keycloak realm")
	fs.StringVar(&o.KeycloakURL, "keycloak-url", "", "Keycloak HTTPS URL")
	fs.StringVar(&o.KeycloakRealm, "keycloak-realm", "", "Existing isolated realm")
	fs.StringVar(&o.KeycloakCredentialsSecret, "keycloak-credentials-secret", "", "namespace/name with username and password")
	fs.StringVar(&o.KeycloakIdPAlias, "keycloak-idp-alias", "", "Realm identity provider whose external groups spec.access maps into AEP groups; empty maps nothing")
	fs.StringVar(&o.KeycloakIdPGroupsClaim, "keycloak-idp-groups-claim", "groups", "Identity provider claim or SAML attribute carrying external group names")
	fs.BoolVar(&o.KeycloakManageClients, "keycloak-manage-clients", true, "With keycloak-enabled, create, adopt and delete the per-organization Keycloak clients and write their credential Secrets")
	fs.StringVar(&o.ChangeRelease, "change-release", "aep-change", "aep-change Helm release whose ServiceAccounts receive access to organization namespaces; empty grants none")
	fs.StringVar(&o.ChangeNamespace, "change-service-account-namespace", "aep-system", "Namespace of the aep-change release and its ServiceAccounts")
	fs.StringVar(&o.ChangeSecretNameTemplate, "change-secret-name-template", "aep-change-{org}", "OpenChoreo credential Secret the change controller reads in tenant-<org>; {org} is the organization name")
	fs.BoolVar(&o.ChangeGitOps, "change-gitops", false, "Grant the change service's GitOps source (<change-release>-gitops) organization access and deliver its credentials")
	fs.StringVar(&o.ChangeGitOpsWebhookURL, "change-gitops-webhook-url", "", "HTTPS base URL of the GitOps source webhook, e.g. https://change.example.org/v1/vcs-events; empty registers no hooks")
	fs.StringVar(&o.MCPRelease, "mcp-release", "cozystack-mcp", "aep-mcp Helm release whose ServiceAccount reads tier namespaces; empty grants none")
	fs.StringVar(&o.MCPNamespace, "mcp-service-account-namespace", "aep-system", "Namespace of the aep-mcp release and its ServiceAccount")
	fs.StringVar(&o.SREAgentMCPURL, "sre-agent-mcp-url", "", "SRE agent mcp-url")
	fs.StringVar(&o.SREAgentTokenURL, "sre-agent-token-url", "", "SRE agent token-url")
	fs.StringVar(&o.SREAgentIssuer, "sre-agent-jwt-issuer", "", "SRE agent jwt-issuer")
	fs.StringVar(&o.SREAgentAudience, "sre-agent-jwt-audience", "", "SRE agent jwt-audience")
	fs.StringVar(&o.SREAgentJWKSURL, "sre-agent-jwt-jwks-url", "", "SRE agent jwt-jwks-url")
	fs.Func("mcp-agent-labels", "JSON pod labels admitted to MCP", func(v string) error { return json.Unmarshal([]byte(v), &o.MCPAgentLabels) })
	fs.StringVar(&o.ITSMNamespaceTemplate, "itsm-namespace-template", operator.DefaultITSMNamespaceTemplate, "Namespace of an organization's ITSM bridge; {org} is the organization name")
	fs.StringVar(&o.SREAgentChartName, "sre-agent-chart-name", operator.DefaultSREAgentChart, "SRE agent chart name in the chart source")
	fs.StringVar(&o.SREAgentChartVersion, "sre-agent-chart-version", releaseChartVersion(version.Version), "SRE agent chart version; empty follows the newest chart of the source")
	fs.Func("sre-agent-chart-source", "Flux source of the SRE agent chart as kind/namespace/name, e.g. HelmRepository/aep-gitops/aep", func(v string) error {
		parts := strings.Split(v, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return fmt.Errorf("sre-agent-chart-source must be kind/namespace/name")
		}
		o.SREAgentChartSourceKind, o.SREAgentChartSourceNamespace, o.SREAgentChartSourceName = parts[0], parts[1], parts[2]
		return nil
	})
	fs.StringVar(&o.ITSMChartName, "itsm-chart-name", operator.DefaultITSMChart, "ITSM bridge chart name in the chart source")
	fs.StringVar(&o.ITSMChartVersion, "itsm-chart-version", releaseChartVersion(version.Version), "ITSM bridge chart version; empty follows the newest chart of the source")
	fs.Func("itsm-chart-source", "Flux source of the ITSM bridge chart as kind/namespace/name, e.g. HelmRepository/aep-gitops/aep", func(v string) error {
		parts := strings.Split(v, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return fmt.Errorf("itsm-chart-source must be kind/namespace/name")
		}
		o.ITSMChartSourceKind, o.ITSMChartSourceNamespace, o.ITSMChartSourceName = parts[0], parts[1], parts[2]
		return nil
	})
	fs.StringVar(&o.ITSMAEPURL, "itsm-aep-url", "", "Change service URL the ITSM bridges call")
	fs.StringVar(&o.ITSMAEPTokenURL, "itsm-aep-token-url", "", "Token endpoint of the ITSM bridge clients; default the Keycloak realm's")
	fs.StringVar(&o.ITSMConfirmationURL, "itsm-confirmation-url", "", "Approval UI base URL the ITSM bridges link approvers to")
	fs.StringVar(&o.AuditNamespace, "audit-namespace", operator.DefaultAuditNamespace, "Namespace of the shared audit forwarder: organization audit configurations, destination Secrets and status")
	fs.StringVar(&o.AuditCASecret, "audit-ca-secret", operator.DefaultAuditCASecret, "Serving certificate Secret of the audit forwarder in the audit namespace; its ca.crt is trusted by control plane API servers")
	fs.StringVar(&o.ITSMAEPAudience, "itsm-aep-audience", "", "Audience added to the aep-itsm-<org> client tokens: the change service's oidc.audience; empty adds none")
	fs.StringVar(&o.AlertingChartName, "alerting-chart-name", operator.DefaultAlertNotifierChart, "Alert notifier chart name in the chart source")
	fs.StringVar(&o.AlertingChartVersion, "alerting-chart-version", releaseChartVersion(version.Version), "Alert notifier chart version; empty follows the newest chart of the source")
	fs.Func("alerting-chart-source", "Flux source of the alert notifier chart as kind/namespace/name, e.g. HelmRepository/aep-gitops/aep", func(v string) error {
		parts := strings.Split(v, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return fmt.Errorf("alerting-chart-source must be kind/namespace/name")
		}
		o.AlertingChartSourceKind, o.AlertingChartSourceNamespace, o.AlertingChartSourceName = parts[0], parts[1], parts[2]
		return nil
	})
	fs.StringVar(&o.AlertingReadAPIServiceAccount, "alerting-read-api-service-account", "aep-system/aep-read-api", "ServiceAccount (namespace/name) allowed to read each notifier's read model; empty grants none")
	fs.Func("alerting-trusted-service-account", "ServiceAccount username allowed to post to every notifier with a projected token (repeatable), e.g. system:serviceaccount:aep-system:aep-mcp-alert-router", func(v string) error {
		if !strings.HasPrefix(v, "system:serviceaccount:") || strings.Count(v, ":") != 3 {
			return fmt.Errorf("alerting-trusted-service-account must be system:serviceaccount:<namespace>:<name>")
		}
		o.AlertingTrustedServiceAccounts = append(o.AlertingTrustedServiceAccounts, v)
		return nil
	})
	fs.BoolVar(&o.RestoreVerification, "restore-verification", false, "Enable monthly same-namespace prod restore checks")
	cli.logOpts.BindFlags(fs)
	if e := fs.Parse(args); e != nil {
		return nil, nil, e
	}
	if o.CPSecret != "" && o.CPFile != "" {
		return nil, nil, fmt.Errorf("specify at most one aep-cp kubeconfig source")
	}
	if o.CPSecret == "" && o.CPFile == "" && o.DefaultControlPlane == "" {
		return nil, nil, fmt.Errorf("specify an aep-cp kubeconfig source or --default-control-plane")
	}
	if o.DefaultControlPlane != "" && len(validation.IsDNS1123Subdomain(o.DefaultControlPlane)) > 0 {
		return nil, nil, fmt.Errorf("default-control-plane must be a ControlPlane name")
	}
	if o.BridgeImage == "" {
		return nil, nil, fmt.Errorf("bridge-image required")
	}
	if o.KeycloakEnabled && (o.KeycloakURL == "" || o.KeycloakRealm == "" || o.KeycloakCredentialsSecret == "") {
		return nil, nil, fmt.Errorf("keycloak-url, keycloak-realm and keycloak-credentials-secret required when keycloak-enabled")
	}
	if o.KeycloakIdPAlias != "" && (!o.KeycloakEnabled || o.KeycloakIdPGroupsClaim == "") {
		return nil, nil, fmt.Errorf("keycloak-idp-alias requires keycloak-enabled and keycloak-idp-groups-claim")
	}
	if o.ChangeRelease != "" && (o.ChangeNamespace == "" || !strings.Contains(o.ChangeSecretNameTemplate, "{org}")) {
		return nil, nil, fmt.Errorf("change-release requires change-service-account-namespace and a change-secret-name-template containing {org}")
	}
	if o.ChangeGitOps && o.ChangeRelease == "" {
		return nil, nil, fmt.Errorf("change-gitops requires change-release")
	}
	if o.ChangeGitOpsWebhookURL != "" && !o.ChangeGitOps {
		return nil, nil, fmt.Errorf("change-gitops-webhook-url requires change-gitops")
	}
	if o.MCPRelease != "" && o.MCPNamespace == "" {
		return nil, nil, fmt.Errorf("mcp-release requires mcp-service-account-namespace")
	}
	if !strings.Contains(o.ITSMNamespaceTemplate, "{org}") {
		return nil, nil, fmt.Errorf("itsm-namespace-template must contain {org}")
	}
	return r, cli, nil
}

// releaseChartVersion is the chart version a release build publishes its
// charts with (internal/release): the build version without its v. Other
// builds have no matching chart, so they follow the newest one.
func releaseChartVersion(build string) string {
	if strings.HasPrefix(build, "v") {
		return strings.TrimPrefix(build, "v")
	}
	return ""
}

func start(r *operator.Reconciler, cli *settings) error {
	o := &r.Options
	var cfg *rest.Config
	var e error
	if cli.mgmt != "" {
		cfg, e = clientcmd.BuildConfigFromFlags("", cli.mgmt)
	} else {
		cfg, e = rest.InClusterConfig()
	}
	if e != nil {
		return e
	}
	r.Management, e = operator.NewCluster(cfg)
	if e != nil {
		return e
	}
	scheme := runtime.NewScheme()
	if e = api.AddToScheme(scheme); e != nil {
		return e
	}
	mgr, e := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, LeaderElection: true, LeaderElectionNamespace: o.Namespace, LeaderElectionID: "aep-operator", Metrics: metrics.Options{BindAddress: "0"}, HealthProbeBindAddress: ":8081"})
	if e != nil {
		return e
	}
	r.Client = mgr.GetClient()
	r.Recorder = mgr.GetEventRecorderFor("aep-operator")
	if e = r.SetupWithManager(mgr); e != nil {
		return e
	}
	cp := &operator.ControlPlaneReconciler{Client: mgr.GetClient(), Management: r.Management, Options: r.Options, Recorder: mgr.GetEventRecorderFor("aep-operator")}
	if e = cp.SetupWithManager(mgr); e != nil {
		return e
	}
	if cli.fleetCharts != "" {
		if !strings.HasPrefix(cli.fleetGateway, "wss://") {
			return fmt.Errorf("fleet-gateway-url must use wss://")
		}
		hub := r.Management
		if cli.fleetHub != "" {
			hc, err := clientcmd.BuildConfigFromFlags("", cli.fleetHub)
			if err != nil {
				return err
			}
			hub, err = operator.NewCluster(hc)
			if err != nil {
				return err
			}
		}
		fleet := &operator.FleetReconciler{Reconciler: r, Hub: hub, Renderer: operator.HelmFleetRenderer{Directory: cli.fleetCharts, Mirror: r.Options.ImageRegistryMirror}, Gateway: cli.fleetGateway, GitOpsIdentities: cli.fleetGitOps}
		if e = ctrl.NewControllerManagedBy(mgr).For(&api.ExternalCluster{}, builder.WithPredicates(operator.FleetPredicate())).Complete(fleet); e != nil {
			return e
		}
	}
	if e = mgr.AddHealthzCheck("healthz", healthz.Ping); e != nil {
		return e
	}
	if e = mgr.AddReadyzCheck("readyz", healthz.Ping); e != nil {
		return e
	}
	if o.RestoreVerification {
		if e = mgr.Add(&operator.RestoreVerifier{Reconciler: r}); e != nil {
			return e
		}
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}
