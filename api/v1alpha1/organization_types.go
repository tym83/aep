package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type Quotas map[string]string
type EnvironmentDataPlane struct {
	External string `json:"external"`
}
type Environment struct {
	DataPlane   EnvironmentDataPlane `json:"dataPlane,omitzero"`
	Name        string               `json:"name"`
	Tier        string               `json:"tier"`
	ChangeModel string               `json:"changeModel"`
}
type NodeGroup struct {
	MinReplicas  int32  `json:"minReplicas"`
	MaxReplicas  int32  `json:"maxReplicas"`
	InstanceType string `json:"instanceType"`
}
type ClusterSpec struct {
	Version    string               `json:"version"`
	NodeGroups map[string]NodeGroup `json:"nodeGroups"`
}
type ServicesSpec struct {
	AllowedKinds []string `json:"allowedKinds"`
	MaxPreset    string   `json:"maxPreset,omitempty"`
	BackupPolicy string   `json:"backupPolicy,omitempty"`
}
type ArgoCDSpec struct {
	Enabled bool   `json:"enabled"`
	Version string `json:"version,omitempty"`
}
type SecretNameReference struct {
	Name string `json:"name"`
}
type VCSSpec struct {
	Provider                 string               `json:"provider"`
	URL                      string               `json:"url"`
	GroupPath                string               `json:"groupPath,omitempty"`
	Org                      string               `json:"org,omitempty"`
	EnsureGroup              bool                 `json:"ensureGroup,omitempty"`
	ReadCredentialsSecretRef SecretNameReference  `json:"readCredentialsSecretRef"`
	CredentialsSecretRef     SecretNameReference  `json:"credentialsSecretRef"`
	CABundleSecretRef        *SecretNameReference `json:"caBundleSecretRef,omitempty"`
}

// GitOpsSpec declares the organization repository: a repository in the
// corporate VCS group (spec.vcs) whose OpenChoreo objects are applied to the
// organization namespace on the OpenChoreo control plane. It serves
// non-production only; production bindings go through change requests.
type GitOpsSpec struct {
	// Repository is the repository path inside spec.vcs groupPath (GitLab,
	// subgroups allowed) or org (GitHub, a single name).
	Repository string `json:"repository"`
	// Branch is the branch Flux follows; default main.
	Branch string `json:"branch,omitempty"`
	// Path is the directory inside the repository; default the root.
	Path string `json:"path,omitempty"`
	// Interval is how often Flux fetches and applies the repository, a Go
	// duration between 1m and 24h; default 5m.
	Interval string `json:"interval,omitempty"`
	// Suspend stops applying new revisions without removing anything.
	Suspend bool `json:"suspend,omitempty"`
}

// ITSMSpec declares the organization's ITSM bridge (docs/itsm.md). The
// operator installs the aep-itsm-bridge chart for it, manages its Keycloak
// client aep-itsm-<org> and derives every value that names the organization,
// the change service or the identity provider.
type ITSMSpec struct {
	// Adapter is the ITSM product the bridge talks to.
	// +kubebuilder:validation:Enum=servicenow;jira;webhook
	Adapter string `json:"adapter"`
	// VendorURL is the base HTTPS URL of the ITSM instance.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://`
	VendorURL string `json:"vendorUrl,omitempty"`
	// CredentialsSecret names a Secret in the bridge namespace with the vendor
	// credentials (ITSM_CLIENT_SECRET or ITSM_TOKEN) and the inbound HMAC keys
	// (ITSM_INBOUND_HMAC_SECRET, ITSM_INBOUND_HMAC_KEY_ID). The platform
	// repository provides it; the operator never writes it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	CredentialsSecret string `json:"credentialsSecret"`
	// Config holds adapter-specific keys of the chart's config block, such as
	// assignmentGroup, jiraProject or mirrorSince. The operator rejects the
	// keys it derives (organization, changeNamespace, aepUrl, aepTokenUrl,
	// aepClientId, confirmationUrl, adapter, vendorUrl) with ITSMBridgeReady
	// reason InvalidSpec: CEL cannot read the keys of free-form values.
	Config map[string]apiextensionsv1.JSON `json:"config,omitempty"`
	// Tiers whose tenant namespaces the bridge reads for CMDB inventory;
	// default every tier of the organization.
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:Enum=nonprod;prod
	// +listType=set
	Tiers []string `json:"tiers,omitempty"`
}

type TierSpec struct {
	ArgoCD   *ArgoCDSpec  `json:"argocd,omitempty"`
	Cluster  ClusterSpec  `json:"cluster"`
	Services ServicesSpec `json:"services"`
}

// PlatformImageTrust separates vendor image trust from organization signing keys.
type PlatformImageTrust struct {
	Mode             string   `json:"mode,omitempty"`
	VendorPublicKeys []string `json:"vendorPublicKeys,omitempty"`
	AllowedImages    []string `json:"allowedImages,omitempty"`
}

// PolicySpec controls baseline reporting and the platform image trust boundary.
type PolicySpec struct {
	// PlatformNamespaces adds exact addon namespace names; dp-* cells cannot be excluded.
	PlatformNamespaces []string           `json:"platformNamespaces,omitempty"`
	PlatformImageTrust PlatformImageTrust `json:"platformImageTrust,omitempty"`
	Registries         []string           `json:"registries,omitempty"`
	// RegistryPullSecretRef names a kubernetes.io/dockerconfigjson Secret in the
	// operator namespace (the organization's registry pull robot). The operator
	// delivers it to every OpenChoreo environment namespace of the organization
	// as aep-registry-pull, which the AEP component types reference.
	RegistryPullSecretRef *SecretNameReference `json:"registryPullSecretRef,omitempty"`
	// CosignPublicKey is an inline PEM public key, never a private signing key.
	CosignPublicKey string `json:"cosignPublicKey,omitempty"`
	Mode            string `json:"mode,omitempty"`
}

// AdoptControlPlaneAnnotation permits setting spec.controlPlaneRef on an
// Organization that was already reconciled without one; its value must equal
// the reference.
const AdoptControlPlaneAnnotation = "aep.aenix.io/adopt-control-plane"

// SREAgentSpec configures the organization agent. SecretName is supplied externally.
type SREAgentSpec struct {
	LLM           SREAgentLLM `json:"llm"`
	SecretName    string      `json:"secretName"`
	ReportBackend string      `json:"reportBackend,omitempty"`
}
type SREAgentLLM struct {
	BaseURL   string `json:"baseUrl"`
	ModelName string `json:"modelName"`
}

type OrganizationSpec struct {
	AI       *AISpec       `json:"ai,omitempty"`
	SREAgent *SREAgentSpec `json:"sreAgent,omitempty"`
	VCS      *VCSSpec      `json:"vcs,omitempty"`
	GitOps   *GitOpsSpec   `json:"gitops,omitempty"`
	// ITSM, when set, makes the operator run the organization's ITSM bridge.
	ITSM *ITSMSpec `json:"itsm,omitempty"`
	// Audit, when set, delivers the organization's audit stream to its SIEM.
	Audit *AuditSpec `json:"audit,omitempty"`
	// Compliance, when set, makes the operator run vulnerability and CIS
	// scanners in the configured tiers.
	Compliance *ComplianceSpec `json:"compliance,omitempty"`
	// Alerting, when set, makes the operator run the organization's alert
	// notifier (docs/alerting.md).
	Alerting     *AlertingSpec       `json:"alerting,omitempty"`
	Policy       PolicySpec          `json:"policy,omitempty"`
	DisplayName  string              `json:"displayName"`
	Profile      string              `json:"profile"`
	CostCenter   string              `json:"costCenter,omitempty"`
	Quotas       Quotas              `json:"quotas"`
	Environments []Environment       `json:"environments"`
	Tiers        map[string]TierSpec `json:"tiers"`
	Access       map[string][]string `json:"access,omitempty"`
	// ControlPlaneRef names the ControlPlane serving this Organization. It is
	// immutable once set; an existing Organization may set it once only with
	// the AdoptControlPlaneAnnotation naming the same ControlPlane.
	ControlPlaneRef string `json:"controlPlaneRef,omitempty"`
}
type Remediation struct {
	Time      metav1.Time `json:"time"`
	Namespace string      `json:"namespace"`
	Release   string      `json:"release"`
	Reason    string      `json:"reason"`
}
type OrganizationStatus struct {
	ArgoCDURL       string `json:"argocdURL,omitempty"`
	DeletionStarted bool   `json:"deletionStarted,omitempty"`
	Phase           string `json:"phase,omitempty"`
	// ControlPlaneRef records the accepted spec.controlPlaneRef.
	ControlPlaneRef        string                 `json:"controlPlaneRef,omitempty"`
	Conditions             []metav1.Condition     `json:"conditions,omitempty"`
	ControlPlaneReadySince map[string]metav1.Time `json:"controlPlaneReadySince,omitempty"`
	Remediations           []Remediation          `json:"remediations,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
type Organization struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              OrganizationSpec   `json:"spec"`
	Status            OrganizationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type OrganizationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Organization `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Organization{}, &OrganizationList{})
		return nil
	})
}
