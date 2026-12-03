package v1alpha1

import corev1 "k8s.io/api/core/v1"

// ComplianceSpec declares per-tier compliance scanning (docs/compliance.md).
// The operator installs a pinned trivy-operator in every tier with Trivy
// enabled and runs kube-bench on the tier's worker nodes for CIS. Results
// are normalized into management snapshots served by the read API.
type ComplianceSpec struct {
	// Tiers configures scanning per physical tier; a tier absent here is
	// not scanned and its scan results are reported as not configured.
	// +kubebuilder:validation:MaxItems=2
	// +listType=map
	// +listMapKey=tier
	Tiers []ComplianceTierSpec `json:"tiers,omitempty"`
}

// ComplianceTierSpec configures the scanners of one tier.
type ComplianceTierSpec struct {
	// Tier is the physical tier: nonprod, or prod outside the small profile.
	// +kubebuilder:validation:Enum=nonprod;prod
	Tier string `json:"tier"`
	// Trivy configures workload image vulnerability and configuration scans.
	Trivy *TrivyScanSpec `json:"trivy,omitempty"`
	// CIS configures CIS Kubernetes Benchmark runs on worker nodes.
	CIS *CISScanSpec `json:"cis,omitempty"`
}

// TrivyScanSpec configures the tier's trivy-operator.
type TrivyScanSpec struct {
	// Enabled installs the scanner; false removes it.
	Enabled bool `json:"enabled"`
	// Schedule is how long a scan report stays valid before the workload is
	// rescanned, a Go duration between 1h and 168h; default 24h. Rescans
	// pick up vulnerability database updates.
	// +kubebuilder:validation:Pattern=`^([0-9]+h)?([0-9]+m)?$`
	// +kubebuilder:validation:MaxLength=16
	Schedule string `json:"schedule,omitempty"`
	// Severities are the reported severities; default CRITICAL, HIGH, MEDIUM.
	// +kubebuilder:validation:MaxItems=5
	// +kubebuilder:validation:items:Enum=CRITICAL;HIGH;MEDIUM;LOW;UNKNOWN
	// +listType=set
	Severities []string `json:"severities,omitempty"`
	// Resources bounds every scan job container; default requests 100m/128Mi
	// and limits 500m/512Mi.
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// ConcurrentScans limits parallel scan jobs; default 2.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	ConcurrentScans int32 `json:"concurrentScans,omitempty"`
	// DBRepository is the OCI repository of the vulnerability database
	// (registry/repository, without tag), normally the AEP mirror. Default:
	// the operator's image mirror copy of mirror.gcr.io/aquasec/trivy-db, or
	// that upstream repository without a mirror.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9.-]*(:[0-9]+)?(/[a-z0-9._-]+)+$`
	DBRepository string `json:"dbRepository,omitempty"`
	// JavaDBRepository is the OCI repository of the Java index database;
	// default derived like DBRepository from mirror.gcr.io/aquasec/trivy-java-db.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9.-]*(:[0-9]+)?(/[a-z0-9._-]+)+$`
	JavaDBRepository string `json:"javaDbRepository,omitempty"`
}

// CISScanSpec configures kube-bench runs on the tier's worker nodes. Hosted
// (Kamaji) control-plane sections are reported as not assessed.
type CISScanSpec struct {
	// Enabled schedules benchmark runs; false stops them.
	Enabled bool `json:"enabled"`
	// Benchmark is the kube-bench benchmark identifier; default cis-2.0,
	// the benchmark of Kubernetes 1.34 and 1.35.
	// +kubebuilder:validation:Pattern=`^[a-z]+-[0-9]+(\.[0-9]+)*$`
	// +kubebuilder:validation:MaxLength=32
	Benchmark string `json:"benchmark,omitempty"`
	// Schedule is the interval between runs, a Go duration between 1h and
	// 720h; default 24h.
	// +kubebuilder:validation:Pattern=`^([0-9]+h)?([0-9]+m)?$`
	// +kubebuilder:validation:MaxLength=16
	Schedule string `json:"schedule,omitempty"`
}

// ComplianceTier returns the scanning configuration of tier, or nil.
func (o *Organization) ComplianceTier(tier string) *ComplianceTierSpec {
	if o.Spec.Compliance == nil {
		return nil
	}
	for i := range o.Spec.Compliance.Tiers {
		if o.Spec.Compliance.Tiers[i].Tier == tier {
			return &o.Spec.Compliance.Tiers[i]
		}
	}
	return nil
}

func (in *ComplianceSpec) DeepCopyInto(out *ComplianceSpec) {
	*out = *in
	if in.Tiers != nil {
		out.Tiers = make([]ComplianceTierSpec, len(in.Tiers))
		for i := range in.Tiers {
			in.Tiers[i].DeepCopyInto(&out.Tiers[i])
		}
	}
}

func (in *ComplianceSpec) DeepCopy() *ComplianceSpec {
	if in == nil {
		return nil
	}
	out := new(ComplianceSpec)
	in.DeepCopyInto(out)
	return out
}

func (in *ComplianceTierSpec) DeepCopyInto(out *ComplianceTierSpec) {
	*out = *in
	if in.Trivy != nil {
		t := *in.Trivy
		t.Severities = append([]string(nil), in.Trivy.Severities...)
		if in.Trivy.Resources != nil {
			t.Resources = in.Trivy.Resources.DeepCopy()
		}
		out.Trivy = &t
	}
	if in.CIS != nil {
		c := *in.CIS
		out.CIS = &c
	}
}
