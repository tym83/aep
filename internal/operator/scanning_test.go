package operator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	"github.com/tym83/aep/internal/compliance"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

func compliantOrganization() *api.Organization {
	o := organization()
	o.Spec.Compliance = &api.ComplianceSpec{Tiers: []api.ComplianceTierSpec{
		{Tier: "nonprod", Trivy: &api.TrivyScanSpec{Enabled: true, Schedule: "12h", Severities: []string{"CRITICAL", "HIGH"}, DBRepository: "registry.example.com/aep/trivy-db"}, CIS: &api.CISScanSpec{Enabled: true}},
		{Tier: "prod", CIS: &api.CISScanSpec{Enabled: false}},
	}}
	return o
}

func TestComplianceValidation(t *testing.T) {
	o := compliantOrganization()
	if err := validateCompliance(o); err != nil {
		t.Fatal(err)
	}
	o.Spec.Compliance.Tiers[0].Trivy.Schedule = "10m"
	if err := validateCompliance(o); err == nil || !strings.Contains(err.Error(), "schedule") {
		t.Fatal(err)
	}
	o = compliantOrganization()
	o.Spec.Profile = "small"
	if err := validateCompliance(o); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatal(err)
	}
	copied := compliantOrganization().DeepCopy()
	copied.Spec.Compliance.Tiers[0].Trivy.Severities[0] = "LOW"
	if compliantOrganization().Spec.Compliance.Tiers[0].Trivy.Severities[0] != "CRITICAL" {
		t.Fatal("deep copy shares severities")
	}
}

func TestTrivyValuesStayNarrowAndMirrored(t *testing.T) {
	o := compliantOrganization()
	spec, _ := trivyEnabled(o, "nonprod")
	opt := Options{ImageRegistryMirror: "mirror.local/aep", RegistrySecret: "mirror-auth"}
	values := opt.chartValues(TrivyOperatorChart, ScanningNamespace, TrivyValues(spec, opt))
	op := values["operator"].(M)
	for _, k := range []string{"rbacAssessmentScannerEnabled", "infraAssessmentScannerEnabled", "clusterComplianceEnabled", "exposedSecretScannerEnabled", "sbomGenerationEnabled"} {
		if op[k] != false {
			t.Fatalf("%s must be disabled", k)
		}
	}
	if op["scannerReportTTL"] != "12h0m0s" || values["trivy"].(M)["severity"] != "CRITICAL,HIGH" {
		t.Fatal(op, values["trivy"])
	}
	trivy := values["trivy"].(M)
	if trivy["dbRegistry"] != "registry.example.com" || trivy["dbRepository"] != "aep/trivy-db" {
		t.Fatal("explicit database repository must win over the mirror default", trivy)
	}
	if trivy["javaDbRegistry"] != "mirror.local/aep" || trivy["javaDbRepository"] != "mirror.gcr.io/aquasec/trivy-java-db" || trivy["offlineScan"] != true {
		t.Fatal(trivy)
	}
	image := values["image"].(M)
	if image["registry"] != "mirror.local/aep/mirror.gcr.io" || !strings.Contains(image["tag"].(string), "@sha256:") {
		t.Fatal(image)
	}
	if !strings.Contains(trivy["image"].(M)["tag"].(string), "@sha256:") || trivy["image"].(M)["imagePullSecret"] != MirrorPullSecret {
		t.Fatal(trivy["image"])
	}
	pod := values["trivyOperator"].(M)["scanJobPodTemplatePodSecurityContext"].(M)
	if pod["runAsNonRoot"] != true || pod["seccompProfile"].(M)["type"] != "RuntimeDefault" {
		t.Fatal("scan jobs must satisfy restricted Pod Security")
	}
	if TrivyDBRepository(&api.TrivyScanSpec{}, opt) != "mirror.local/aep/mirror.gcr.io/aquasec/trivy-db" {
		t.Fatal(TrivyDBRepository(&api.TrivyScanSpec{}, opt))
	}
	hr := trivyRelease(o, "nonprod", values, nil)
	deps, _, _ := unstructured.NestedSlice(hr.Object, "spec", "dependsOn")
	if hr.GetNamespace() != "tenant-acme-nonprod" || deps[0].(M)["name"] != "aep-app-cluster-baseline" {
		t.Fatal(hr.Object)
	}
}

// The admission guard of the baseline bundle allows exactly the host paths
// the operator mounts, read-only.
func TestKubeBenchJobMatchesAdmissionGuard(t *testing.T) {
	raw, err := os.ReadFile("../../policies/app-cluster-baseline/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Scanner struct {
			Namespace, OperatorUsername string
			HostPaths                   []string
		}
	}
	if err = yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if values.Scanner.Namespace != ScanningNamespace || values.Scanner.OperatorUsername != "system:serviceaccount:aep-system:aep-operator" {
		t.Fatal(values.Scanner)
	}
	job, err := KubeBenchJob(organization(), Options{}, compliance.RunID("nonprod", time.Now()), "node-a", DefaultCISBenchmark, false)
	if err != nil {
		t.Fatal(err)
	}
	var j batchv1.Job
	b, _ := json.Marshal(job.Object)
	if err = json.Unmarshal(b, &j); err != nil {
		t.Fatal(err)
	}
	pod := j.Spec.Template.Spec
	if pod.NodeName != "node-a" || !pod.HostPID || pod.HostNetwork || pod.HostIPC || len(pod.InitContainers) != 0 || j.Spec.Template.Labels[scannerLabel] != "kube-bench" {
		t.Fatal(pod)
	}
	for _, v := range pod.Volumes {
		if v.HostPath == nil || !slices.Contains(values.Scanner.HostPaths, v.HostPath.Path) {
			t.Fatalf("host path %v not allowed by the guard", v)
		}
	}
	c := pod.Containers[0]
	for _, m := range c.VolumeMounts {
		if !m.ReadOnly {
			t.Fatal(m)
		}
	}
	if *c.SecurityContext.Privileged || *c.SecurityContext.AllowPrivilegeEscalation || !strings.HasPrefix(c.Image, "index.docker.io/aquasec/kube-bench:"+KubeBenchVersion+"@sha256:") || c.Resources.Limits.Cpu().IsZero() {
		t.Fatal(c)
	}
	if !slices.Contains(c.Command, DefaultCISBenchmark) {
		t.Fatal(c.Command)
	}
}

// applyAsUpdate emulates server-side apply, which the fake does not implement.
func TestRegistryLogin(t *testing.T) {
	cfg := []byte(`{"auths":{"https://mirror.local":{"username":"puller","password":"p,a=s:s"},"other.example":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("u2:p2:x")) + `"}}}`)
	if u, p, err := RegistryLogin(cfg, "mirror.local"); err != nil || u != "puller" || p != "p,a=s:s" {
		t.Fatal(u, p, err)
	}
	if u, p, err := RegistryLogin(cfg, "other.example"); err != nil || u != "u2" || p != "p2:x" {
		t.Fatal(u, p, err)
	}
	if _, _, err := RegistryLogin(cfg, "unknown.example"); err == nil {
		t.Fatal("a registry without a login must be an error")
	}
	if _, _, err := RegistryLogin([]byte("{"), "mirror.local"); err == nil {
		t.Fatal("an unreadable dockerconfigjson must be an error")
	}
}

// Scan jobs download the vulnerability database from the authenticated
// mirror; without its login every scan job fails and no image is assessed.
func TestComplianceScanningPassesMirrorLoginToTrivy(t *testing.T) {
	ctx := context.Background()
	login := `{"auths":{"mirror.local":{"username":"puller","password":"s3cret-value"}}}`
	for _, tc := range []struct {
		name       string
		repository string
		want       bool
	}{{"mirror database", "", true}, {"explicit database elsewhere", "registry.example.com/aep/trivy-db", false}} {
		t.Run(tc.name, func(t *testing.T) {
			o := compliantOrganization()
			o.Spec.Compliance.Tiers[0].Trivy.DBRepository = tc.repository
			mgmtDynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			applyAsUpdate(mgmtDynamic)
			kube := kubefake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "mirror-auth", Namespace: "aep-system"}, Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(login)}})
			s := &session{r: &Reconciler{Management: &Cluster{Dynamic: mgmtDynamic, Kube: kube}, Options: Options{Namespace: "aep-system", ImageRegistryMirror: "mirror.local/aep", RegistrySecret: "mirror-auth"}}, o: o}
			if err := s.complianceScanning(ctx); err == nil || !strings.Contains(err.Error(), "waiting for Flux") {
				t.Fatalf("expected to wait for the release, got %v", err)
			}
			hr, err := mgmtDynamic.Resource(gvr(helmAPI, "helmreleases")).Namespace("tenant-acme-nonprod").Get(ctx, trivyReleaseName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(hr.Object)
			if strings.Contains(string(raw), "s3cret-value") {
				t.Fatal("the mirror password must never be inline in the HelmRelease")
			}
			from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
			secret, err := mgmtDynamic.Resource(gvr("v1", "secrets")).Namespace("tenant-acme-nonprod").Get(ctx, TrivyDBCredentialsSecret, metav1.GetOptions{})
			if !tc.want {
				if len(from) != 0 || err == nil {
					t.Fatalf("no mirror login for a foreign database: valuesFrom=%v secret=%v", from, err)
				}
				return
			}
			if len(from) != 1 || from[0].(M)["kind"] != "Secret" || from[0].(M)["name"] != TrivyDBCredentialsSecret || from[0].(M)["valuesKey"] != trivyDBValuesKey {
				t.Fatalf("valuesFrom must reference the credentials Secret: %v", from)
			}
			if err != nil || secret.GetLabels()[OwnerLabel] != "org-uid" {
				t.Fatalf("credentials Secret missing or unowned: %v", err)
			}
			encoded, _, _ := unstructured.NestedString(secret.Object, "data", trivyDBValuesKey)
			doc, _ := base64.StdEncoding.DecodeString(encoded)
			var values M
			if err := yaml.Unmarshal(doc, &values); err != nil {
				t.Fatal(err)
			}
			trivy := values["trivy"].(M)
			if trivy["dbRepositoryUsername"] != "puller" || trivy["dbRepositoryPassword"] != "s3cret-value" {
				t.Fatal("the values document must carry the mirror login for trivy.dbRepositoryUsername and trivy.dbRepositoryPassword")
			}
			dbRegistry, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "trivy", "dbRegistry")
			if registryHost(dbRegistry) != "mirror.local" {
				t.Fatal(dbRegistry)
			}
		})
	}
}

func applyAsUpdate(d *dynamicfake.FakeDynamicClient) {
	d.PrependReactor("patch", "*", func(a ktesting.Action) (bool, runtime.Object, error) {
		p := a.(ktesting.PatchAction)
		u := &unstructured.Unstructured{}
		if err := json.Unmarshal(p.GetPatch(), &u.Object); err != nil {
			return true, nil, err
		}
		u.SetResourceVersion("")
		return true, u, d.Tracker().Update(p.GetResource(), u, p.GetNamespace())
	})
}

func TestMaintainScanningRunsCIS(t *testing.T) {
	ctx := context.Background()
	o := compliantOrganization()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	mgmtDynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	applyAsUpdate(mgmtDynamic)
	mgmt := &Cluster{Dynamic: mgmtDynamic}
	kube := kubefake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-a"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cp", Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""}}})
	vuln := obj(trivyAPI, "VulnerabilityReport", "shop", "replicaset-web", nil)
	vuln.SetLabels(map[string]string{"trivy-operator.resource.kind": "ReplicaSet", "trivy-operator.resource.name": "web"})
	vuln.Object["report"] = M{"scanner": M{"version": "0.69.3"}, "artifact": M{"repository": "library/alpine", "tag": "3.14.0", "digest": "sha256:abc"},
		"vulnerabilities": []any{M{"vulnerabilityID": "CVE-2021-36159", "severity": "CRITICAL", "resource": "apk-tools", "fixedVersion": "2.12.6-r0"}}}
	tierDynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gvr(trivyAPI, "vulnerabilityreports"): "VulnerabilityReportList", gvr(trivyAPI, "configauditreports"): "ConfigAuditReportList",
		gvr(exceptionAPI, "policyexceptions"): "PolicyExceptionList", gvr("batch/v1", "jobs"): "JobList"}, vuln)
	applyAsUpdate(tierDynamic)
	tier := &Cluster{Dynamic: tierDynamic, Kube: kube}
	s := &session{r: &Reconciler{Management: mgmt, Options: Options{Namespace: "aep-system"}}, o: o}
	summary := func() compliance.ScanSummary {
		var out compliance.ScanSummary
		if _, err := s.managementJSON(ctx, compliance.ScanName("acme", "nonprod"), "summary.json", &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if err := s.maintainScanning(ctx, tier, "nonprod", now); err != nil {
		t.Fatal(err)
	}
	got := summary()
	if got.Trivy.State != compliance.StateCompleted || got.Trivy.Vulnerabilities.Critical != 1 || got.FindingPages != 1 || got.CIS.Active == nil || got.CIS.State != compliance.StateRunning {
		t.Fatalf("%+v", got)
	}
	if got.Trivy.DBRepository != "registry.example.com/aep/trivy-db" {
		t.Fatal(got.Trivy.DBRepository)
	}
	jobs, _ := tierDynamic.Resource(gvr("batch/v1", "jobs")).Namespace(ScanningNamespace).List(ctx, metav1.ListOptions{})
	if len(jobs.Items) != 1 {
		t.Fatal("one job per worker node, none for control-plane nodes", len(jobs.Items))
	}
	// The fake clientset serves Jobs separately: mirror the job as finished.
	var job batchv1.Job
	b, _ := json.Marshal(jobs.Items[0].Object)
	_ = json.Unmarshal(b, &job)
	job.Status.Succeeded = 1
	if _, err := kube.BatchV1().Jobs(ScanningNamespace).Create(ctx, &job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.CoreV1().Pods(ScanningNamespace).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-x", Labels: map[string]string{"job-name": job.Name}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.maintainScanning(ctx, tier, "nonprod", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got = summary()
	if got.CIS.Active != nil || len(got.CIS.Runs) != 1 || got.CIS.Coverage.Expected != 1 {
		t.Fatalf("%+v", got.CIS)
	}
	var run compliance.CISRun
	if found, err := s.managementJSON(ctx, compliance.RunName("acme", got.CIS.Runs[0].ID), "run.json", &run); err != nil || !found {
		t.Fatal(found, err)
	}
	// The fake log stream is not benchmark output: the node counts as failed,
	// and hosted control-plane sections are not assessed.
	if run.State != compliance.StateFailed || run.Totals.NotAssessed != 4 || run.Nodes[0].Name != "worker-a" {
		t.Fatalf("%+v", run)
	}
	if left, _ := kube.BatchV1().Jobs(ScanningNamespace).List(ctx, metav1.ListOptions{}); len(left.Items) != 0 {
		t.Fatal("finished run jobs must be deleted")
	}
	// Disabling everything removes the stored findings and keeps runs listed.
	o.Spec.Compliance = nil
	if err := s.maintainScanning(ctx, tier, "nonprod", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got = summary()
	if got.Trivy.State != compliance.StateNotConfigured || got.CIS.State != compliance.StateNotConfigured || got.FindingPages != 0 {
		t.Fatalf("%+v", got)
	}
	if _, err := mgmt.get(ctx, "v1", "configmaps", "aep-system", compliance.FindingsName("acme", "nonprod", 0)); err == nil {
		t.Fatal("stale findings page must be deleted")
	}
}

func TestExceptionCandidateAndRendering(t *testing.T) {
	now := time.Now().UTC()
	o := organization()
	d, _ := json.Marshal(M{"tier": "nonprod", "policy": "aep-restricted", "rules": []any{"restricted"}, "namespace": "shop", "kinds": []any{"Deployment", "Pod"}, "names": []any{"legacy", "legacy-*"}, "owner": "bob", "expires": now.Add(time.Hour).Format(time.RFC3339)})
	cr := &api.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "chg-1", Namespace: "tenant-acme", CreationTimestamp: metav1.NewTime(now)},
		Spec:   api.ChangeRequestSpec{Organization: "acme", Operation: api.OperationPolicyException, Model: api.ModelNormal, Desired: &apiextensionsv1.JSON{Raw: d}},
		Status: api.ChangeRequestStatus{Phase: api.PhaseApplying, Conditions: []metav1.Condition{{Type: "Validated", Status: "True"}, {Type: "Approved", Status: "True"}}}}
	r, ok := exceptionCandidate(cr, "acme", "nonprod", now)
	if !ok {
		t.Fatal("approved applying change must be executed")
	}
	for name, mutate := range map[string]func(*api.ChangeRequest){
		"other tier":   func(c *api.ChangeRequest) {},
		"not applying": func(c *api.ChangeRequest) { c.Status.Phase = api.PhaseApproved },
		"not approved": func(c *api.ChangeRequest) { c.Status.Conditions[1].Status = "False" },
		"standard":     func(c *api.ChangeRequest) { c.Spec.Model = api.ModelStandard },
		"other org":    func(c *api.ChangeRequest) { c.Spec.Organization = "globex" },
		"receipt": func(c *api.ChangeRequest) {
			c.Annotations = map[string]string{change.PolicyExceptionReceipt: change.PolicyExceptionName(c)}
		},
	} {
		c := cr.DeepCopy()
		mutate(c)
		tierName := "nonprod"
		if name == "other tier" {
			tierName = "prod"
		}
		if _, ok := exceptionCandidate(c, "acme", tierName, now); ok {
			t.Fatalf("%s must not be executed", name)
		}
	}
	if _, ok := exceptionCandidate(cr, "acme", "nonprod", now.Add(2*time.Hour)); ok {
		t.Fatal("an expired exception must not be created")
	}
	u := PolicyException(o, cr, r)
	if u.GetNamespace() != "aep-system" || u.GetAnnotations()["aep.aenix.io/change-request"] != "acme/chg-1" || u.GetAnnotations()["aep.aenix.io/expires"] != r.Expires.Format(time.RFC3339) {
		t.Fatal(u.Object)
	}
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "exceptions")
	names, _, _ := unstructured.NestedStringSlice(rules[0].(M), "ruleNames")
	if strings.Join(names, ",") != "restricted,autogen-restricted,autogen-cronjob-restricted" {
		t.Fatal(names)
	}
	match, _, _ := unstructured.NestedSlice(u.Object, "spec", "match", "any")
	resources := match[0].(M)["resources"].(M)
	if len(resources["namespaces"].([]any)) != 1 || resources["namespaces"].([]any)[0] != "shop" {
		t.Fatal(resources)
	}
}

func TestCISDueRetriesFailedRunSooner(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	spec := &api.CISScanSpec{}
	prev := func(state string, age time.Duration) compliance.CISSummary {
		return compliance.CISSummary{Runs: []compliance.RunRef{{ID: "r", State: state, StartedAt: now.Add(-age)}}}
	}
	if cisDue(prev(compliance.StateCompleted, 2*time.Hour), spec, now) {
		t.Fatal("a completed run waits for the schedule")
	}
	if !cisDue(prev(compliance.StateFailed, 2*time.Hour), spec, now) {
		t.Fatal("a failed run is retried after an hour")
	}
	if cisDue(prev(compliance.StateFailed, 30*time.Minute), spec, now) {
		t.Fatal("a failed run is not retried before an hour")
	}
}

func TestKubeBenchJobSkipsSystemdPathsOnTalos(t *testing.T) {
	paths := func(talos bool) []string {
		job, err := KubeBenchJob(organization(), Options{}, compliance.RunID("nonprod", time.Now()), "node-a", DefaultCISBenchmark, talos)
		if err != nil {
			t.Fatal(err)
		}
		vols, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "volumes")
		out := []string{}
		for _, v := range vols {
			p, _, _ := unstructured.NestedString(v.(map[string]any), "hostPath", "path")
			out = append(out, p)
		}
		return out
	}
	if got := paths(false); !slices.Contains(got, "/etc/systemd") || len(got) != len(kubeBenchHostPaths) {
		t.Fatal(got)
	}
	got := paths(true)
	for _, p := range []string{"/etc/systemd", "/lib/systemd", "/usr/bin"} {
		if slices.Contains(got, p) {
			t.Fatalf("talos job mounts %s: %v", p, got)
		}
	}
	if !slices.Contains(got, "/var/lib/kubelet") || !slices.Contains(got, "/etc/kubernetes") {
		t.Fatal(got)
	}
	if !talosNode(corev1.Node{Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OSImage: "Talos (v1.13.6)"}}}) || talosNode(corev1.Node{Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OSImage: "Ubuntu 24.04 LTS"}}}) {
		t.Fatal("talos detection")
	}
}
