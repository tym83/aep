package operator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ComplianceCondition reports the organization's compliance scanners: the
// trivy-operator releases of the tiers with Trivy enabled. CIS runs are
// scheduled by the maintenance loop and reported in the scan snapshots.
const ComplianceCondition = "ComplianceScanningReady"

const (
	// ScanningNamespace holds trivy-operator, its scan jobs and kube-bench
	// jobs in every tier cluster.
	ScanningNamespace = "aep-scanning"
	// TrivyOperatorChart is the pinned upstream trivy-operator chart.
	TrivyOperatorChart        = "trivy-operator"
	TrivyOperatorChartVersion = "0.32.1"
	TrivyOperatorChartOCI     = "oci://ghcr.io/aquasecurity/helm-charts/trivy-operator"
	trivyReleaseName          = "aep-trivy-operator"
	// TrivyDBCredentialsSecret holds the registry mirror login that scan jobs
	// use to download the vulnerability database; it lives next to the
	// HelmRelease in the management tenant namespace and reaches the chart
	// through valuesFrom, never through inline values.
	TrivyDBCredentialsSecret = "aep-trivy-db-credentials"
	// KubeBenchImage is the pinned kube-bench image (release inventory).
	KubeBenchImage   = "index.docker.io/aquasec/kube-bench"
	KubeBenchVersion = "v0.17.0"
	// DefaultCISBenchmark is the kube-bench benchmark of Kubernetes 1.34-1.35.
	DefaultCISBenchmark = "cis-2.0"
	// Upstream locations of the scanner data the AEP mirror carries.
	trivyUpstreamRegistry = "mirror.gcr.io"
	trivyDBRepository     = "aquasec/trivy-db"
	trivyJavaDBRepository = "aquasec/trivy-java-db"
)

var trivyDeliveryChart = DeliveryChart{Name: TrivyOperatorChart, Version: TrivyOperatorChartVersion, URL: TrivyOperatorChartOCI, Namespace: ScanningNamespace, Target: TargetTier}

// DefaultTrivySeverities are reported when spec.compliance.tiers[].trivy.severities is empty.
var DefaultTrivySeverities = []string{"CRITICAL", "HIGH", "MEDIUM"}

// complianceError is a failure with its own ComplianceScanningReady reason.
type complianceError struct{ reason, message string }

func (e *complianceError) Error() string { return e.message }

func complianceReason(err error) string {
	var failure *complianceError
	if errors.As(err, &failure) {
		return failure.reason
	}
	return ""
}

func durationIn(value, def string, low, high time.Duration) (time.Duration, error) {
	if value == "" {
		value = def
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < low || d > high {
		return 0, fmt.Errorf("must be a duration between %s and %s", low, high)
	}
	return d, nil
}

// TrivySchedule is the report validity of spec, default 24h.
func TrivySchedule(t *api.TrivyScanSpec) time.Duration {
	d, err := durationIn(t.Schedule, "24h", time.Hour, 168*time.Hour)
	if err != nil {
		return 24 * time.Hour
	}
	return d
}

// CISSchedule is the run interval of spec, default 24h.
func CISSchedule(c *api.CISScanSpec) time.Duration {
	d, err := durationIn(c.Schedule, "24h", time.Hour, 720*time.Hour)
	if err != nil {
		return 24 * time.Hour
	}
	return d
}

// CISBenchmark is the configured benchmark or the default.
func CISBenchmark(c *api.CISScanSpec) string {
	if c == nil || c.Benchmark == "" {
		return DefaultCISBenchmark
	}
	return c.Benchmark
}

// TrivySeverities is the configured severity list or the default.
func TrivySeverities(t *api.TrivyScanSpec) []string {
	if t == nil || len(t.Severities) == 0 {
		return DefaultTrivySeverities
	}
	return t.Severities
}

// validateCompliance checks what the CRD schema cannot: tiers of the profile
// and duration ranges.
func validateCompliance(o *api.Organization) error {
	if o.Spec.Compliance == nil {
		return nil
	}
	tiers := Tiers(o)
	for _, t := range o.Spec.Compliance.Tiers {
		found := false
		for _, tier := range tiers {
			found = found || tier == t.Tier
		}
		if !found {
			return fmt.Errorf("spec.compliance.tiers: tier %s does not exist in profile %s", t.Tier, o.Spec.Profile)
		}
		if t.Trivy != nil {
			if _, err := durationIn(t.Trivy.Schedule, "24h", time.Hour, 168*time.Hour); err != nil {
				return fmt.Errorf("spec.compliance.tiers[%s].trivy.schedule %v", t.Tier, err)
			}
			if t.Trivy.ConcurrentScans < 0 || t.Trivy.ConcurrentScans > 10 {
				return fmt.Errorf("spec.compliance.tiers[%s].trivy.concurrentScans must be 1..10", t.Tier)
			}
		}
		if t.CIS != nil {
			if _, err := durationIn(t.CIS.Schedule, "24h", time.Hour, 720*time.Hour); err != nil {
				return fmt.Errorf("spec.compliance.tiers[%s].cis.schedule %v", t.Tier, err)
			}
		}
	}
	return nil
}

func splitRepository(ref string) (registry, repository string) {
	registry, repository, _ = strings.Cut(ref, "/")
	return
}

func resourceList(l corev1.ResourceList) M {
	out := M{}
	for k, v := range l {
		out[string(k)] = v.String()
	}
	return out
}

// TrivyValues derives the trivy-operator chart values of one tier. Only
// vulnerability and configuration audit scanners run: exposed-secret, RBAC,
// infrastructure and node-collector scanners stay off, so no scanner pod
// needs host access and no report can carry secret contents. Pods satisfy
// restricted Pod Security and the baseline resource-limit rules.
func TrivyValues(t *api.TrivyScanSpec, opt Options) M {
	concurrent := int64(2)
	if t.ConcurrentScans > 0 {
		concurrent = int64(t.ConcurrentScans)
	}
	scanResources := M{"requests": M{"cpu": "100m", "memory": "128Mi"}, "limits": M{"cpu": "500m", "memory": "512Mi"}}
	if t.Resources != nil {
		custom := M{}
		if len(t.Resources.Requests) > 0 {
			custom["requests"] = resourceList(t.Resources.Requests)
		}
		if len(t.Resources.Limits) > 0 {
			custom["limits"] = resourceList(t.Resources.Limits)
		}
		mergeObject(scanResources, custom)
	}
	nonRoot := M{"runAsNonRoot": true, "runAsUser": int64(65534), "runAsGroup": int64(65534), "fsGroup": int64(65534), "seccompProfile": M{"type": "RuntimeDefault"}}
	container := M{"privileged": false, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": M{"drop": []any{"ALL"}}}
	trivy := M{
		"mode": "Standalone", "severity": strings.Join(TrivySeverities(t), ","), "resources": scanResources,
		"ignoreUnfixed": false, "offlineScan": opt.ImageRegistryMirror != "",
	}
	if t.DBRepository != "" {
		trivy["dbRegistry"], trivy["dbRepository"] = splitRepository(t.DBRepository)
	}
	if t.JavaDBRepository != "" {
		trivy["javaDbRegistry"], trivy["javaDbRepository"] = splitRepository(t.JavaDBRepository)
	}
	return M{
		"excludeNamespaces": ScanningNamespace,
		"operator": M{
			"vulnerabilityScannerEnabled": true, "configAuditScannerEnabled": true,
			"rbacAssessmentScannerEnabled": false, "infraAssessmentScannerEnabled": false,
			"clusterComplianceEnabled": false, "exposedSecretScannerEnabled": false,
			"sbomGenerationEnabled": false, "builtInTrivyServer": false,
			"scannerReportTTL": TrivySchedule(t).String(), "scanJobsConcurrentLimit": concurrent,
			"scanJobTimeout": "10m", "scanJobTTL": "10m", "accessGlobalSecretsAndServiceAccount": false,
		},
		"trivyOperator":      M{"scanJobPodTemplatePodSecurityContext": nonRoot, "scanJobPodTemplateContainerSecurityContext": container, "scanJobAutomountServiceAccountToken": false},
		"trivy":              trivy,
		"podSecurityContext": nonRoot,
		"securityContext":    container,
		"resources":          M{"requests": M{"cpu": "100m", "memory": "128Mi"}, "limits": M{"cpu": "500m", "memory": "512Mi"}},
		"serviceMonitor":     M{"enabled": false},
	}
}

// TrivyDBRepository is the database source of a tier, for reporting.
func TrivyDBRepository(t *api.TrivyScanSpec, opt Options) string {
	if t != nil && t.DBRepository != "" {
		return t.DBRepository
	}
	if opt.ImageRegistryMirror != "" {
		return opt.ImageRegistryMirror + "/" + trivyUpstreamRegistry + "/" + trivyDBRepository
	}
	return trivyUpstreamRegistry + "/" + trivyDBRepository
}

func trivyRelease(o *api.Organization, tier string, values M, valuesFrom []any) *unstructured.Unstructured {
	spec := M{"interval": "10m", "timeout": "10m", "releaseName": trivyReleaseName, "targetNamespace": ScanningNamespace, "storageNamespace": ScanningNamespace,
		"chartRef":   M{"kind": "OCIRepository", "name": trivyReleaseName},
		"kubeConfig": M{"secretRef": M{"name": "kubernetes-apps-admin-kubeconfig", "key": "super-admin.svc"}},
		// The scanner namespace is admitted by the baseline bundle's rules.
		"dependsOn": []any{M{"name": "aep-app-cluster-baseline"}},
		"install":   M{"createNamespace": true, "crds": "CreateReplace", "remediation": M{"retries": int64(-1)}},
		"upgrade":   M{"crds": "CreateReplace", "remediation": M{"retries": int64(-1)}},
		"values":    values}
	if len(valuesFrom) > 0 {
		spec["valuesFrom"] = valuesFrom
	}
	hr := obj(helmAPI, "HelmRelease", TenantNamespace(o.Name, tier), trivyReleaseName, spec)
	hr.SetLabels(map[string]string{"cozystack.io/target-cluster-name": "kubernetes-apps", "internal.cozystack.io/tenantresource": "true", "sharding.fluxcd.io/key": "tenants"})
	return hr
}

// registryHost is the host of a registry or repository reference.
func registryHost(ref string) string {
	ref = strings.TrimPrefix(strings.TrimPrefix(ref, "https://"), "http://")
	host, _, _ := strings.Cut(ref, "/")
	return host
}

// RegistryLogin returns the username and password for host from a
// kubernetes.io/dockerconfigjson payload.
func RegistryLogin(dockerconfig []byte, host string) (string, string, error) {
	var cfg struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(dockerconfig, &cfg); err != nil {
		return "", "", fmt.Errorf("registry Secret is not a valid dockerconfigjson")
	}
	for key, a := range cfg.Auths {
		if registryHost(key) != host {
			continue
		}
		user, password := a.Username, a.Password
		if user == "" && a.Auth != "" {
			raw, err := base64.StdEncoding.DecodeString(a.Auth)
			if err != nil {
				return "", "", fmt.Errorf("registry Secret has an unreadable auth for %s", host)
			}
			user, password, _ = strings.Cut(string(raw), ":")
		}
		if user == "" || password == "" {
			return "", "", fmt.Errorf("registry Secret has no username and password for %s", host)
		}
		return user, password, nil
	}
	return "", "", fmt.Errorf("registry Secret has no login for %s", host)
}

// trivyDBValuesFrom passes the mirror login to the scan jobs when the
// vulnerability database comes from the authenticated image mirror: without
// it the database download of every scan job is refused and no image is
// ever assessed. The login stays in a management Secret that Flux reads.
func trivyDBValuesFrom(dbRegistry string, opt Options) bool {
	return opt.mirrorPull() && dbRegistry != "" && registryHost(dbRegistry) == registryHost(opt.ImageRegistryMirror)
}

func (s *session) trivyDBCredentials(ctx context.Context, ns string, values M) ([]any, error) {
	trivy, _ := values["trivy"].(M)
	dbRegistry, _ := trivy["dbRegistry"].(string)
	if !trivyDBValuesFrom(dbRegistry, s.r.Options) {
		return nil, s.deleteOwnedNamed(ctx, s.r.Management, "v1", "secrets", ns, TrivyDBCredentialsSecret)
	}
	if s.r.Management.Kube == nil {
		return nil, fmt.Errorf("the management cluster client cannot read the registry Secret")
	}
	src, err := s.r.Management.Kube.CoreV1().Secrets(s.r.Options.Namespace).Get(ctx, s.r.Options.RegistrySecret, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	user, password, err := RegistryLogin(src.Data[corev1.DockerConfigJsonKey], registryHost(dbRegistry))
	if err != nil {
		return nil, &complianceError{reason: "RegistryCredentials", message: err.Error()}
	}
	// A values document instead of targetPath: passwords are merged verbatim,
	// whatever characters they contain.
	doc, err := json.Marshal(M{"trivy": M{"dbRepositoryUsername": user, "dbRepositoryPassword": password}})
	if err != nil {
		return nil, err
	}
	if err = s.r.Management.apply(ctx, s.o, "secrets", secretObject(ns, TrivyDBCredentialsSecret, map[string][]byte{trivyDBValuesKey: doc})); err != nil {
		return nil, err
	}
	return []any{M{"kind": "Secret", "name": TrivyDBCredentialsSecret, "valuesKey": trivyDBValuesKey}}, nil
}

const trivyDBValuesKey = "values.yaml"

func trivyEnabled(o *api.Organization, tier string) (*api.TrivyScanSpec, bool) {
	t := o.ComplianceTier(tier)
	if t == nil || t.Trivy == nil || !t.Trivy.Enabled {
		return nil, false
	}
	return t.Trivy, true
}

func cisEnabled(o *api.Organization, tier string) (*api.CISScanSpec, bool) {
	t := o.ComplianceTier(tier)
	if t == nil || t.CIS == nil || !t.CIS.Enabled {
		return nil, false
	}
	return t.CIS, true
}

func (s *session) complianceStepMessage() string { return s.complianceMessage }
func (s *session) complianceStepReason() string  { return s.complianceOKReason }

// complianceScanning installs trivy-operator in the tiers with Trivy enabled
// and removes owned releases from the others.
func (s *session) complianceScanning(ctx context.Context) error {
	s.complianceOKReason = ""
	if err := validateCompliance(s.o); err != nil {
		return &complianceError{reason: "InvalidSpec", message: err.Error()}
	}
	var enabled, cis []string
	var waiting error
	for _, tier := range Tiers(s.o) {
		ns := TenantNamespace(s.o.Name, tier)
		if _, ok := cisEnabled(s.o, tier); ok {
			cis = append(cis, tier)
		}
		spec, ok := trivyEnabled(s.o, tier)
		if !ok {
			if err := s.deleteNamed(ctx, s.r.Management, helmAPI, "helmreleases", ns, trivyReleaseName); err != nil {
				waiting = err
				continue
			}
			if err := s.deleteNamed(ctx, s.r.Management, "source.toolkit.fluxcd.io/v1", "ocirepositories", ns, trivyReleaseName); err != nil {
				waiting = err
				continue
			}
			if err := s.deleteOwnedNamed(ctx, s.r.Management, "v1", "secrets", ns, TrivyDBCredentialsSecret); err != nil {
				waiting = err
			}
			continue
		}
		enabled = append(enabled, tier)
		source := obj("source.toolkit.fluxcd.io/v1", "OCIRepository", ns, trivyReleaseName, M{"interval": "10m", "url": TrivyOperatorChartOCI, "ref": M{"tag": TrivyOperatorChartVersion}})
		if err := s.r.Options.chartSource(source); err != nil {
			return err
		}
		if err := s.r.Management.apply(ctx, s.o, "ocirepositories", source); err != nil {
			return err
		}
		values := s.chartValues(TrivyOperatorChart, ScanningNamespace, TrivyValues(spec, s.r.Options))
		valuesFrom, err := s.trivyDBCredentials(ctx, ns, values)
		if err != nil {
			return err
		}
		if err := s.r.Management.apply(ctx, s.o, "helmreleases", trivyRelease(s.o, tier, values, valuesFrom)); err != nil {
			return err
		}
	}
	if waiting != nil {
		return waiting
	}
	for _, tier := range enabled {
		ns := TenantNamespace(s.o.Name, tier)
		live, err := s.r.Management.get(ctx, helmAPI, "helmreleases", ns, trivyReleaseName)
		if err != nil {
			return err
		}
		status, reason, message := fluxReady(live)
		switch {
		case status == "True" && ready(live):
		case status == "False" && helmObserved(live):
			return &complianceError{reason: "ReleaseFailed", message: "HelmRelease " + ns + "/" + trivyReleaseName + ": " + reason + ": " + message}
		default:
			return pending("waiting for Flux to install HelmRelease %s/%s", ns, trivyReleaseName)
		}
	}
	if len(enabled) == 0 && len(cis) == 0 {
		s.complianceMessage, s.complianceOKReason = "Compliance scanning not configured", "NotConfigured"
		return nil
	}
	parts := []string{}
	if len(enabled) > 0 {
		parts = append(parts, "Trivy ready in "+strings.Join(enabled, ", "))
	}
	if len(cis) > 0 {
		parts = append(parts, "CIS runs scheduled in "+strings.Join(cis, ", "))
	}
	s.complianceMessage = strings.Join(parts, "; ")
	return nil
}
