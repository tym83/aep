//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// complianceConfig enables the compliance journey. The Organization must have
// spec.compliance with Trivy and CIS enabled for the nonprod tier.
type complianceConfig struct {
	Organization string
	// TierKubeconfig is optional: by default the tier admin kubeconfig is read
	// in-process from tenant-<org>-nonprod/kubernetes-apps-admin-kubeconfig
	// on the management cluster and never written or printed.
	TierKubeconfig string
	// VulnerableImage must contain ExpectedVulnerability with a fixed version.
	VulnerableImage       string
	ExpectedVulnerability string
	// Requester creates the policy-exception change, Approver approves it.
	Requester, Approver string
	// ExceptionSeconds is the exception lifetime; ScanTimeoutSeconds bounds
	// waits for scans and the exception expiry.
	ExceptionSeconds, ScanTimeoutSeconds int
}

var policyExceptionGVR = schema.GroupVersionResource{Group: "kyverno.io", Version: "v2", Resource: "policyexceptions"}

const complianceE2ELabel = "aep.aenix.io/e2e-run"

func (c *complianceConfig) defaults() {
	if c.VulnerableImage == "" {
		c.VulnerableImage = "docker.io/library/alpine:3.14.0"
		if c.ExpectedVulnerability == "" {
			c.ExpectedVulnerability = "CVE-2021-36159"
		}
	}
	if c.Requester == "" {
		c.Requester = "developer"
	}
	if c.Approver == "" {
		c.Approver = "approver"
	}
	if c.ExceptionSeconds == 0 {
		c.ExceptionSeconds = 300
	}
	if c.ScanTimeoutSeconds == 0 {
		c.ScanTimeoutSeconds = 1800
	}
}

func TestCompliance(t *testing.T) {
	if *configPath == "" {
		t.Skip("no config supplied; compliance journey disabled")
	}
	c, err := loadConfig(*configPath)
	if err != nil {
		t.Fatal("cannot load acceptance config (details redacted)")
	}
	if c.Compliance == nil || c.Compliance.Organization == "" {
		t.Skip("compliance.organization not configured; compliance journey disabled")
	}
	cc := *c.Compliance
	cc.defaults()
	org := -1
	for i, o := range c.Organizations {
		if o.Name == cc.Organization {
			org = i
		}
	}
	if org < 0 {
		t.Fatal("compliance.organization must reference a configured organization")
	}
	if c.ManagementKubeconfig == "" && cc.TierKubeconfig == "" {
		t.Fatal("managementKubeconfig or compliance.tierKubeconfig required for the compliance journey")
	}
	s := newSuite(t, c)
	j := &complianceJourney{s: s, c: cc, org: org, name: cc.Organization}
	j.connect()
	j.waitReady()
	ns := j.fixtureNamespace()
	t.Run("vulnerability-findings", func(t *testing.T) { j.sub(t).vulnerabilities(ns) })
	t.Run("cis-run", func(t *testing.T) { j.sub(t).cis() })
	t.Run("policy-exception", func(t *testing.T) { j.sub(t).exception(ns) })
}

type complianceJourney struct {
	s       *suite
	c       complianceConfig
	org     int
	name    string
	tier    kubernetes.Interface
	tierDyn dynamic.Interface
}

func (j *complianceJourney) sub(t *testing.T) *complianceJourney {
	x := *j
	s := *j.s
	s.t = t
	x.s = &s
	return &x
}

// waitFor polls like suite.wait with the scan timeout.
func (j *complianceJourney) waitFor(label string, check func() bool) {
	j.s.t.Helper()
	deadline := time.Now().Add(time.Duration(j.c.ScanTimeoutSeconds) * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			j.scannerDiagnostics()
			j.s.t.Fatalf("timeout: %s", label)
		}
		time.Sleep(10 * time.Second)
	}
}

// scannerDiagnostics logs why scans do not finish: the scan summary reasons
// and the state of scanner jobs, pods and warning events in the tier's
// scanning namespace. It logs reasons and states only, never pod logs.
func (j *complianceJourney) scannerDiagnostics() {
	t := j.s.t
	t.Helper()
	if scan, stale := j.overview(); scan != nil {
		t.Logf("scan summary: stale=%t trivy=%s (%s) cis=%s (%s)", stale, str(scan, "trivy.state"), str(scan, "trivy.reason"), str(scan, "cis.state"), str(scan, "cis.reason"))
	}
	if j.tier == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const ns = "aep-scanning"
	clip := func(s string) string {
		if len(s) > 300 {
			return s[:300] + "..."
		}
		return s
	}
	if jobs, err := j.tier.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{}); err == nil {
		t.Logf("%s: %d jobs", ns, len(jobs.Items))
		for i, job := range jobs.Items {
			if i == 20 {
				break
			}
			conds := []string{}
			for _, c := range job.Status.Conditions {
				conds = append(conds, string(c.Type)+"="+string(c.Status)+"/"+c.Reason)
			}
			t.Logf("job %s: active=%d succeeded=%d failed=%d %s", job.Name, job.Status.Active, job.Status.Succeeded, job.Status.Failed, strings.Join(conds, ","))
		}
	} else {
		t.Logf("%s jobs: %s", ns, apierrors.ReasonForError(err))
	}
	if pods, err := j.tier.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for i, pod := range pods.Items {
			if i == 20 {
				break
			}
			states := []string{}
			for _, c := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
				switch {
				case c.State.Waiting != nil:
					states = append(states, c.Name+": waiting "+c.State.Waiting.Reason+" "+clip(c.State.Waiting.Message))
				case c.State.Terminated != nil:
					states = append(states, fmt.Sprintf("%s: terminated %s exit=%d %s", c.Name, c.State.Terminated.Reason, c.State.Terminated.ExitCode, clip(c.State.Terminated.Message)))
				}
			}
			t.Logf("pod %s: %s %s", pod.Name, pod.Status.Phase, strings.Join(states, "; "))
		}
	} else {
		t.Logf("%s pods: %s", ns, apierrors.ReasonForError(err))
	}
	if events, err := j.tier.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"}); err == nil {
		seen := map[string]bool{}
		for _, e := range events.Items {
			key := e.InvolvedObject.Kind + " " + e.Reason + ": " + clip(e.Message)
			if !seen[key] && len(seen) < 20 {
				seen[key] = true
				t.Logf("warning event: %s (x%d)", key, e.Count)
			}
		}
	} else {
		t.Logf("%s events: %s", ns, apierrors.ReasonForError(err))
	}
}

func (j *complianceJourney) connect() {
	t := j.s.t
	var cfg *rest.Config
	var err error
	if j.c.TierKubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", j.c.TierKubeconfig)
	} else {
		secret, gerr := (&repoJourneys{}).management(j.s).Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).
			Namespace("tenant-"+j.name+"-nonprod").Get(context.Background(), "kubernetes-apps-admin-kubeconfig", metav1.GetOptions{})
		if gerr != nil {
			t.Fatal("tier admin kubeconfig secret cannot be read (details redacted)")
		}
		data, _ := field(secret.Object, "data").(map[string]any)
		encoded, _ := data["super-admin.svc"].(string)
		raw, derr := base64.StdEncoding.DecodeString(encoded)
		if derr != nil || len(raw) == 0 {
			t.Fatal("tier admin kubeconfig secret has no super-admin.svc key")
		}
		cfg, err = clientcmd.RESTConfigFromKubeConfig(raw)
	}
	if err != nil {
		t.Fatal("tier kubeconfig cannot be loaded (details redacted)")
	}
	cfg.Timeout = 30 * time.Second
	if j.tier, err = kubernetes.NewForConfig(cfg); err != nil {
		t.Fatal("tier client cannot be configured")
	}
	if j.tierDyn, err = dynamic.NewForConfig(cfg); err != nil {
		t.Fatal("tier client cannot be configured")
	}
}

// overview returns the nonprod scan summary from the read API.
func (j *complianceJourney) overview() (scan map[string]any, stale bool) {
	v := j.s.require(j.org, "developer", "read", "GET", "/v1/organizations/"+j.name+"/compliance", nil, nil, 200)
	items, _ := v["items"].([]any)
	for _, item := range items {
		m, _ := item.(map[string]any)
		if str(m, "tier") == "nonprod" {
			scan, _ = m["scan"].(map[string]any)
			stale, _ = m["scanStale"].(bool)
		}
	}
	return scan, stale
}

func (j *complianceJourney) waitReady() {
	j.waitFor("Trivy and CIS scanning configured for nonprod", func() bool {
		scan, stale := j.overview()
		if scan == nil || stale {
			return false
		}
		trivy, cis := str(scan, "trivy.state"), str(scan, "cis.state")
		if trivy == "NotConfigured" || cis == "NotConfigured" {
			j.s.t.Fatal("the compliance Organization needs spec.compliance with trivy and cis enabled for nonprod")
		}
		return trivy == "Completed" || trivy == "Partial"
	})
}

func (j *complianceJourney) fixtureNamespace() string {
	t := j.s.t
	ns := j.s.name("compliance")
	_, err := j.tier.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{complianceE2ELabel: j.s.run}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal("fixture namespace cannot be created (details redacted)")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := j.tier.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("fixture namespace %s not deleted", ns)
		}
	})
	return ns
}

func restrictedContainer(name, image string) corev1.Container {
	no, yes := false, true
	user := int64(65534)
	return corev1.Container{
		Name: name, Image: image, Command: []string{"sleep", "86400"},
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("32Mi")}},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot: &yes, RunAsUser: &user, AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
			Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// vulnerabilities deploys an old image that satisfies every admission rule
// and expects its CVE in the findings with severity and fixed version.
func (j *complianceJourney) vulnerabilities(ns string) {
	t := j.s.t
	replicas := int32(1)
	labels := map[string]string{"app": "vulnerable", complianceE2ELabel: j.s.run}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vulnerable", Namespace: ns, Labels: labels}, Spec: appsv1.DeploymentSpec{
		Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "vulnerable"}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{restrictedContainer("app", j.c.VulnerableImage)}}},
	}}
	if _, err := j.tier.AppsV1().Deployments(ns).Create(context.Background(), d, metav1.CreateOptions{}); err != nil {
		t.Fatalf("vulnerable fixture rejected: %s", apierrors.ReasonForError(err))
	}
	query := url.Values{"tier": {"nonprod"}, "kind": {"vulnerability"}, "namespace": {ns}, "limit": {"200"}}
	j.waitFor("vulnerability findings for the fixture image", func() bool {
		v := j.s.require(j.org, "developer", "read", "GET", "/v1/organizations/"+j.name+"/compliance/findings?"+query.Encode(), nil, nil, 200)
		items, _ := v["items"].([]any)
		for _, item := range items {
			f, _ := item.(map[string]any)
			if j.c.ExpectedVulnerability != "" && str(f, "id") != j.c.ExpectedVulnerability {
				continue
			}
			if str(f, "severity") == "" || str(f, "fixedVersion") == "" || str(f, "package") == "" || !strings.HasPrefix(str(f, "digest"), "sha256:") {
				t.Fatalf("finding %s lacks severity, package, fixed version or digest", str(f, "id"))
			}
			return true
		}
		return false
	})
}

// cis waits for a completed CIS run and checks that worker controls are
// assessed while the hosted control plane is reported as not assessed.
func (j *complianceJourney) cis() {
	t := j.s.t
	var id string
	j.waitFor("a finished CIS run", func() bool {
		scan, _ := j.overview()
		runs, _ := field(scan, "cis.runs").([]any)
		for _, r := range runs {
			m, _ := r.(map[string]any)
			if s := str(m, "state"); s == "Completed" || s == "Partial" {
				id = str(m, "id")
				return true
			}
		}
		return false
	})
	v := j.s.require(j.org, "developer", "read", "GET", "/v1/organizations/"+j.name+"/compliance/runs/"+url.PathEscape(id), nil, nil, 200)
	run, _ := v["run"].(map[string]any)
	totals, _ := run["totals"].(map[string]any)
	number := func(k string) float64 { n, _ := totals[k].(float64); return n }
	if number("pass")+number("fail")+number("warn") == 0 || number("notAssessed") == 0 {
		t.Fatalf("CIS run %s: want assessed and not-assessed controls, got %v", id, totals)
	}
	sections, _ := run["sections"].([]any)
	hosted := false
	for _, s := range sections {
		m, _ := s.(map[string]any)
		if str(m, "id") == "1" {
			hosted = str(m, "state") == "not-assessed" && strings.Contains(str(m, "reason"), "control plane")
		}
	}
	if !hosted {
		t.Fatal("control plane section must be not-assessed with a reason")
	}
	j.s.require(j.org, "developer", "read", "GET", "/v1/organizations/"+j.name+"/compliance/runs/nonprod-cis-19990101t000000", nil, nil, 404)
}

// blockedPod violates restricted Pod Security (no runAsNonRoot, no seccomp)
// but satisfies the baseline rules.
func blockedPod(ns, name, image, run string) *corev1.Pod {
	c := restrictedContainer("app", image)
	c.SecurityContext = &corev1.SecurityContext{}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{complianceE2ELabel: run}}, Spec: corev1.PodSpec{Containers: []corev1.Container{c}}}
}

func (j *complianceJourney) admitted(ns, name string) (bool, error) {
	_, err := j.tier.CoreV1().Pods(ns).Create(context.Background(), blockedPod(ns, name, j.c.VulnerableImage, j.s.run), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "aep-restricted") {
		return false, nil
	}
	return false, fmt.Errorf("unexpected admission result: %s", apierrors.ReasonForError(err))
}

// exception requests, approves and observes a policy-exception change: the
// blocked pod is admitted while the exception lives, and blocked again after
// the operator deletes it at expiry.
func (j *complianceJourney) exception(ns string) {
	t := j.s.t
	ctx := context.Background()
	pod := "blocked"
	if ok, err := j.admitted(ns, pod); err != nil || ok {
		t.Fatalf("the blocked fixture must be denied by aep-restricted before the exception (err %v)", err)
	}
	expires := time.Now().Add(time.Duration(j.c.ExceptionSeconds) * time.Second).UTC().Truncate(time.Second)
	body := map[string]any{
		"organization": j.name, "operation": "policy-exception", "model": "normal",
		"target":        map[string]any{"kind": "Organization", "name": j.name},
		"justification": "Acceptance " + j.s.name("exception"),
		"desired": map[string]any{"tier": "nonprod", "policy": "aep-restricted", "rules": []any{"restricted"}, "namespace": ns,
			"kinds": []any{"Pod"}, "names": []any{pod}, "owner": "e2e-" + j.s.run, "expires": expires.Format(time.RFC3339)},
	}
	// A namespace-wide exception is rejected at submission.
	broad := map[string]any{}
	for k, v := range body {
		broad[k] = v
	}
	broad["desired"] = map[string]any{"tier": "nonprod", "policy": "aep-restricted", "rules": []any{"restricted"}, "namespace": ns, "names": []any{"*"}, "owner": "e2e", "expires": expires.Format(time.RFC3339)}
	j.s.require(j.org, j.c.Requester, "change", "POST", "/v1/changes", broad, map[string]string{"Idempotency-Key": j.s.name("broad")}, 400, 422)

	v := j.s.require(j.org, j.c.Requester, "change", "POST", "/v1/changes", body, map[string]string{"Idempotency-Key": j.s.name("intent")}, 200, 201)
	id := str(v, "request.metadata.name")
	if id == "" {
		t.Fatal("change response missing name")
	}
	j.s.decide(j.org, j.c.Approver, "change", id, "approve", 200)
	j.s.phase(j.org, "developer", "change", id, "Applied")

	exceptions := j.tierDyn.Resource(policyExceptionGVR).Namespace("aep-system")
	var name string
	list, err := exceptions.List(ctx, metav1.ListOptions{LabelSelector: "aep.aenix.io/change-request-name=" + id})
	if err != nil || len(list.Items) != 1 {
		t.Fatal("exactly one PolicyException must exist for the applied change")
	}
	name = list.Items[0].GetName()
	t.Cleanup(func() {
		if err := exceptions.Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("PolicyException %s not deleted", name)
		}
	})
	a := list.Items[0].GetAnnotations()
	if a["aep.aenix.io/change-request"] != j.name+"/"+id || a["aep.aenix.io/expires"] != expires.Format(time.RFC3339) {
		t.Fatal("PolicyException must reference the change and its deadline")
	}
	j.s.wait("blocked pod admitted under the exception", func() bool {
		ok, err := j.admitted(ns, pod)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	})
	if _, err := j.tier.CoreV1().Pods(ns).Create(ctx, blockedPod(ns, pod, j.c.VulnerableImage, j.s.run), metav1.CreateOptions{}); err != nil {
		t.Fatalf("pod not admitted under the exception: %s", apierrors.ReasonForError(err))
	}
	if err := j.tier.CoreV1().Pods(ns).Delete(ctx, pod, metav1.DeleteOptions{}); err != nil {
		t.Fatal("fixture pod cannot be deleted")
	}

	j.waitFor("PolicyException deleted after expiry", func() bool {
		_, err := exceptions.Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal("tier API read failed (details redacted)")
		}
		return apierrors.IsNotFound(err) && time.Now().After(expires)
	})
	j.s.wait("blocked pod denied again after expiry", func() bool {
		ok, err := j.admitted(ns, pod)
		if err != nil {
			t.Fatal(err)
		}
		return !ok
	})
}
