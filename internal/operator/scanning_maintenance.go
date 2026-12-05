package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/compliance"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// scanCollectInterval rate-limits report collection per tier.
	scanCollectInterval = 5 * time.Minute
	// cisRunDeadline bounds one benchmark run; unfinished nodes time out.
	cisRunDeadline = 15 * time.Minute
	// cisFailedRetry is the wait before a failed run is repeated.
	cisFailedRetry = time.Hour
	// kubeBenchLogLimit bounds one node's benchmark output.
	kubeBenchLogLimit = int64(4 << 20)
	runLabel          = "aep.aenix.io/compliance-run"
	scannerLabel      = "aep.aenix.io/scanner"
	trivyAPI          = "aquasecurity.github.io/v1alpha1"
	scanBudget        = 900000
)

// kubeBenchHostPaths are the read-only host mounts of a benchmark pod; the
// baseline bundle's admission guard allows exactly these. Paths marked
// systemd exist only on systemd-based nodes: Talos has neither systemd nor
// a writable root, so the runtime cannot create a missing mount source and
// the container never starts.
var kubeBenchHostPaths = []struct {
	name, host, mount string
	systemd           bool
}{
	{"var-lib-kubelet", "/var/lib/kubelet", "/var/lib/kubelet", false},
	{"etc-kubernetes", "/etc/kubernetes", "/etc/kubernetes", false},
	{"etc-systemd", "/etc/systemd", "/etc/systemd", true},
	{"lib-systemd", "/lib/systemd", "/lib/systemd", true},
	{"usr-bin", "/usr/bin", "/usr/local/mount-from-host/bin", true},
	{"etc-cni-netd", "/etc/cni/net.d", "/etc/cni/net.d", false},
	{"opt-cni-bin", "/opt/cni/bin", "/opt/cni/bin", false},
}

// talosNode reports whether a node runs Talos Linux.
func talosNode(n corev1.Node) bool {
	return strings.HasPrefix(n.Status.NodeInfo.OSImage, "Talos")
}

// KubeBenchJob renders the benchmark Job of one node. It runs as root to
// read root-owned node files, with the host PID namespace to inspect the
// kubelet process, read-only host mounts and no privileges.
func KubeBenchJob(o *api.Organization, opt Options, runID, node, benchmark string, talos bool) (*unstructured.Unstructured, error) {
	image, err := opt.pinnedImage(KubeBenchImage + ":" + KubeBenchVersion)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256([]byte(runID + "/" + node))
	name := "aep-kube-bench-" + hex.EncodeToString(h[:])[:16]
	labels := M{scannerLabel: "kube-bench", runLabel: runID}
	volumes, mounts := []any{}, []any{}
	for _, p := range kubeBenchHostPaths {
		if talos && p.systemd {
			continue
		}
		volumes = append(volumes, M{"name": p.name, "hostPath": M{"path": p.host}})
		mounts = append(mounts, M{"name": p.name, "mountPath": p.mount, "readOnly": true})
	}
	pod := M{
		"nodeName": node, "hostPID": true, "restartPolicy": "Never", "automountServiceAccountToken": false,
		"tolerations":     []any{M{"operator": "Exists"}},
		"securityContext": M{"seccompProfile": M{"type": "RuntimeDefault"}},
		"containers": []any{M{
			"name": "kube-bench", "image": image,
			"command": []any{"kube-bench", "run", "--targets", "node", "--benchmark", benchmark, "--json"},
			"securityContext": M{"privileged": false, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsUser": int64(0),
				"capabilities": M{"drop": []any{"ALL"}, "add": []any{"DAC_READ_SEARCH"}}},
			"resources":    M{"requests": M{"cpu": "50m", "memory": "64Mi"}, "limits": M{"cpu": "250m", "memory": "256Mi"}},
			"volumeMounts": mounts,
		}},
		"volumes": volumes,
	}
	if opt.mirrorPull() {
		pod["imagePullSecrets"] = []any{M{"name": MirrorPullSecret}}
	}
	job := obj("batch/v1", "Job", ScanningNamespace, name, M{
		"backoffLimit": int64(0), "activeDeadlineSeconds": int64(cisRunDeadline / time.Second), "ttlSecondsAfterFinished": int64(86400),
		"template": M{"metadata": M{"labels": labels}, "spec": pod},
	})
	job.SetLabels(map[string]string{OwnerLabel: string(o.UID), scannerLabel: "kube-bench", runLabel: runID})
	return job, nil
}

func (s *session) managementJSON(ctx context.Context, name, key string, into any) (bool, error) {
	cm, err := s.r.Management.get(ctx, "v1", "configmaps", s.r.Options.Namespace, name)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cm.GetLabels()[OwnerLabel] != string(s.o.UID) {
		return false, fmt.Errorf("compliance object %s ownership mismatch", name)
	}
	data, _, _ := unstructured.NestedString(cm.Object, "data", key)
	return true, json.Unmarshal([]byte(data), into)
}

func (s *session) storeJSON(ctx context.Context, name, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > scanBudget {
		return fmt.Errorf("%s exceeds the ConfigMap budget", name)
	}
	cm := obj("v1", "ConfigMap", s.r.Options.Namespace, name, nil)
	cm.Object["data"] = M{key: string(data)}
	return s.r.Management.apply(ctx, s.o, "configmaps", cm)
}

func (s *session) deleteManaged(ctx context.Context, name string) error {
	cm, err := s.r.Management.get(ctx, "v1", "configmaps", s.r.Options.Namespace, name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.deleteObject(ctx, s.r.Management, "configmaps", cm)
}

// maintainScanning collects Trivy reports, drives CIS runs and records the
// tier's exceptions into the versioned scan snapshot. A failed collection
// keeps the previous snapshot, so the read API reports it as stale.
func (s *session) maintainScanning(ctx context.Context, c *Cluster, tier string, now time.Time) error {
	trivy, trivyOn := trivyEnabled(s.o, tier)
	cis, cisOn := cisEnabled(s.o, tier)
	var previous compliance.ScanSummary
	found, err := s.managementJSON(ctx, compliance.ScanName(s.o.Name, tier), "summary.json", &previous)
	if err != nil {
		return err
	}
	if !found && !trivyOn && !cisOn {
		return nil
	}
	unchanged := trivyOn == (previous.Trivy.State != compliance.StateNotConfigured) && cisOn == (previous.CIS.State != compliance.StateNotConfigured)
	if found && unchanged && previous.CIS.Active == nil && now.Sub(previous.CollectedAt) < scanCollectInterval && !(cisOn && cisDue(previous.CIS, cis, now)) {
		return nil
	}
	sum := compliance.ScanSummary{SchemaVersion: compliance.ScanSchemaVersion, Tier: tier, CollectedAt: now, Exceptions: []compliance.Exception{}}
	findings := []compliance.Finding{}
	if trivyOn {
		vulns, verr := c.list(ctx, trivyAPI, "vulnerabilityreports", "")
		configs, cerr := c.list(ctx, trivyAPI, "configauditreports", "")
		switch {
		case apierrors.IsNotFound(verr) || apierrors.IsNotFound(cerr):
			sum.Trivy = compliance.TrivySummary{State: compliance.StatePending, Reason: "trivy-operator report APIs are not installed yet"}
		case verr != nil:
			return verr
		case cerr != nil:
			return cerr
		default:
			sum.Trivy, findings = compliance.TrivyResults(vulns, configs, TrivySeverities(trivy))
			if sum.Trivy.Coverage.Assessed > 0 {
				sum.Trivy.State = compliance.StateCompleted
				if sum.Trivy.Coverage.Assessed < sum.Trivy.Coverage.Expected {
					sum.Trivy.State, sum.Trivy.Reason = compliance.StatePartial, "some workloads have no vulnerability report yet"
				}
			} else {
				sum.Trivy.Reason = "no completed vulnerability scan yet"
			}
		}
		sum.Trivy.DBRepository = TrivyDBRepository(trivy, s.r.Options)
	} else {
		sum.Trivy = compliance.TrivySummary{State: compliance.StateNotConfigured}
	}
	if sum.CIS, err = s.driveCIS(ctx, c, tier, cis, cisOn, previous.CIS, now); err != nil {
		return err
	}
	exceptions, err := c.list(ctx, exceptionAPI, "policyexceptions", "aep-system")
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	for _, u := range exceptions {
		expiry, perr := parseExpiry(u.GetAnnotations()["aep.aenix.io/expires"])
		e := compliance.Exception{Name: u.GetName(), ChangeRequest: u.GetAnnotations()["aep.aenix.io/change-request"], Expires: expiry, Expired: perr != nil || !expiry.After(now)}
		rows, _, _ := unstructured.NestedSlice(u.Object, "spec", "exceptions")
		if len(rows) > 0 {
			row, _ := rows[0].(map[string]any)
			e.Policy, _ = row["policyName"].(string)
			rules, _, _ := unstructured.NestedStringSlice(row, "ruleNames")
			for _, r := range rules {
				if len(r) < 8 || r[:8] != "autogen-" {
					e.Rules = append(e.Rules, r)
				}
			}
		}
		sum.Exceptions = append(sum.Exceptions, e)
	}
	pages, truncated := compliance.Paginate(tier, now, findings)
	for _, p := range pages {
		if err = s.storeJSON(ctx, compliance.FindingsName(s.o.Name, tier, p.Page), "findings.json", p); err != nil {
			return err
		}
	}
	for i := len(pages); i < max(previous.FindingPages, len(pages)); i++ {
		if err = s.deleteManaged(ctx, compliance.FindingsName(s.o.Name, tier, i)); err != nil {
			return err
		}
	}
	sum.FindingsTotal, sum.FindingPages, sum.FindingsTruncated = int64(len(findings)), len(pages), truncated
	return s.storeJSON(ctx, compliance.ScanName(s.o.Name, tier), "summary.json", sum)
}

func cisDue(prev compliance.CISSummary, spec *api.CISScanSpec, now time.Time) bool {
	if prev.Active != nil {
		return true
	}
	if len(prev.Runs) == 0 {
		return true
	}
	every := CISSchedule(spec)
	if prev.Runs[0].State == compliance.StateFailed {
		// A run that assessed no node is retried soon instead of leaving the
		// tier without benchmark results for a whole schedule period.
		every = min(every, cisFailedRetry)
	}
	return now.Sub(prev.Runs[0].StartedAt) >= every
}

// workerNodes lists the tier's worker nodes. Kamaji hosts the control plane
// outside the tenant, so normally every node is a worker.
// The returned set holds the workers that run Talos.
func workerNodes(ctx context.Context, c *Cluster) ([]string, map[string]bool, error) {
	nodes, err := c.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, err
	}
	out, talos := []string{}, map[string]bool{}
	for _, n := range nodes.Items {
		if _, cp := n.Labels["node-role.kubernetes.io/control-plane"]; cp {
			continue
		}
		out = append(out, n.Name)
		if talosNode(n) {
			talos[n.Name] = true
		}
	}
	slices.Sort(out)
	return out, talos, nil
}

// driveCIS starts a due run, collects a running one and keeps the run list.
func (s *session) driveCIS(ctx context.Context, c *Cluster, tier string, spec *api.CISScanSpec, on bool, prev compliance.CISSummary, now time.Time) (compliance.CISSummary, error) {
	out := prev
	if out.Runs == nil {
		out.Runs = []compliance.RunRef{}
	}
	if !on {
		if prev.Active != nil {
			if err := s.deleteRunJobs(ctx, c, prev.Active.ID); err != nil {
				return out, err
			}
		}
		return compliance.CISSummary{State: compliance.StateNotConfigured, Runs: out.Runs}, nil
	}
	out.Benchmark = CISBenchmark(spec)
	if out.Active == nil {
		if !cisDue(prev, spec, now) {
			return out, nil
		}
		nodes, talos, err := workerNodes(ctx, c)
		if err != nil {
			return out, err
		}
		if len(nodes) == 0 {
			out.State, out.Reason = compliance.StateFailed, "the tier has no worker nodes to assess"
			return out, nil
		}
		id := compliance.RunID(tier, now)
		for _, node := range nodes {
			job, err := KubeBenchJob(s.o, s.r.Options, id, node, out.Benchmark, talos[node])
			if err != nil {
				return out, err
			}
			if err = c.apply(ctx, s.o, "jobs", job); err != nil {
				return out, err
			}
		}
		out.Active = &compliance.ActiveRun{ID: id, StartedAt: now, Nodes: nodes, Benchmark: out.Benchmark}
		out.State, out.Reason = compliance.StateRunning, ""
		out.Coverage = compliance.Coverage{Expected: int64(len(nodes))}
		return out, nil
	}
	run, done, err := s.collectRun(ctx, c, tier, *prev.Active, now)
	if err != nil || !done {
		out.State = compliance.StateRunning
		return out, err
	}
	if err = s.storeJSON(ctx, compliance.RunName(s.o.Name, run.ID), "run.json", run); err != nil {
		return out, err
	}
	if err = s.deleteRunJobs(ctx, c, run.ID); err != nil {
		return out, err
	}
	out.Active = nil
	out.Runs = append([]compliance.RunRef{run.Ref()}, out.Runs...)
	for len(out.Runs) > compliance.MaxRuns {
		if err = s.deleteManaged(ctx, compliance.RunName(s.o.Name, out.Runs[len(out.Runs)-1].ID)); err != nil {
			return out, err
		}
		out.Runs = out.Runs[:len(out.Runs)-1]
	}
	out.State, out.Totals = run.State, run.Totals
	out.Reason = ""
	assessed := int64(0)
	for _, n := range run.Nodes {
		if n.State == "completed" {
			assessed++
		}
	}
	out.Coverage = compliance.Coverage{Expected: int64(len(run.Nodes)), Assessed: assessed}
	if run.State != compliance.StateCompleted {
		out.Reason = fmt.Sprintf("%d of %d nodes assessed", assessed, len(run.Nodes))
	}
	return out, nil
}

// collectRun gathers finished node jobs; it is done when every node finished
// or the run deadline passed.
func (s *session) collectRun(ctx context.Context, c *Cluster, tier string, active compliance.ActiveRun, now time.Time) (compliance.CISRun, bool, error) {
	jobs, err := c.Kube.BatchV1().Jobs(ScanningNamespace).List(ctx, metav1.ListOptions{LabelSelector: runLabel + "=" + active.ID})
	if err != nil {
		return compliance.CISRun{}, false, err
	}
	byNode := map[string]int{}
	for i, j := range jobs.Items {
		if j.Labels[OwnerLabel] == string(s.o.UID) {
			byNode[j.Spec.Template.Spec.NodeName] = i
		}
	}
	expired := now.Sub(active.StartedAt) > cisRunDeadline
	outputs := []compliance.NodeOutput{}
	for _, node := range active.Nodes {
		i, ok := byNode[node]
		if !ok {
			outputs = append(outputs, compliance.NodeOutput{Node: node, State: "failed"})
			continue
		}
		j := jobs.Items[i]
		switch {
		case j.Status.Succeeded > 0:
			out, err := s.jobOutput(ctx, c, j.Name)
			if err != nil {
				return compliance.CISRun{}, false, err
			}
			outputs = append(outputs, compliance.NodeOutput{Node: node, State: "completed", Output: out})
		case j.Status.Failed > 0:
			outputs = append(outputs, compliance.NodeOutput{Node: node, State: "failed", Message: s.jobDiagnosis(ctx, c, j)})
		case expired:
			outputs = append(outputs, compliance.NodeOutput{Node: node, State: "timeout", Message: s.jobDiagnosis(ctx, c, j)})
		default:
			return compliance.CISRun{}, false, nil
		}
	}
	return compliance.NormalizeCIS(active.ID, tier, active.Benchmark, KubeBenchVersion, active.StartedAt, now, outputs), true, nil
}

// jobDiagnosis describes why a benchmark job did not complete: the job
// failure condition, the pod phase and container state, and the last lines
// of its output. It is best effort and never fails the run.
func (s *session) jobDiagnosis(ctx context.Context, c *Cluster, j batchv1.Job) string {
	parts := []string{}
	for _, cond := range j.Status.Conditions {
		if cond.Status == corev1.ConditionTrue && (cond.Type == batchv1.JobFailed || cond.Type == batchv1.JobFailureTarget) && cond.Reason != "" {
			parts = append(parts, "job "+cond.Reason)
			break
		}
	}
	pods, err := c.Kube.CoreV1().Pods(ScanningNamespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + j.Name})
	switch {
	case err != nil:
		parts = append(parts, "pods unavailable: "+err.Error())
	case len(pods.Items) == 0:
		// The Job controller deletes the pod when the deadline passes, so
		// the pod's last warning event is the remaining evidence.
		if msg := s.lastPodWarning(ctx, c, j.Name); msg != "" {
			parts = append(parts, "pod "+msg)
		} else {
			parts = append(parts, "no benchmark pod was found")
		}
	default:
		p := pods.Items[0]
		parts = append(parts, "pod "+string(p.Status.Phase))
		for _, cond := range p.Status.Conditions {
			if cond.Type == corev1.PodScheduled && cond.Status != corev1.ConditionTrue && cond.Message != "" {
				parts = append(parts, "unscheduled: "+cond.Message)
			}
		}
		for _, cs := range p.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil {
				parts = append(parts, strings.TrimSpace("waiting "+w.Reason+": "+w.Message))
			}
			if t := cs.State.Terminated; t != nil {
				parts = append(parts, fmt.Sprintf("exited %d %s", t.ExitCode, t.Reason))
			}
		}
		if p.Status.Phase == corev1.PodRunning || p.Status.Phase == corev1.PodFailed {
			lines := int64(3)
			if b, err := c.Kube.CoreV1().Pods(ScanningNamespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: "kube-bench", TailLines: &lines}).DoRaw(ctx); err == nil && len(strings.TrimSpace(string(b))) > 0 {
				parts = append(parts, "output: "+strings.Join(strings.Fields(string(b)), " "))
			}
		}
	}
	return strings.Join(parts, "; ")
}

// lastPodWarning returns the newest warning event of the job's pods.
func (s *session) lastPodWarning(ctx context.Context, c *Cluster, job string) string {
	events, err := c.Kube.CoreV1().Events(ScanningNamespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Pod,type=Warning"})
	if err != nil {
		return ""
	}
	var last *corev1.Event
	for i := range events.Items {
		e := &events.Items[i]
		if !strings.HasPrefix(e.InvolvedObject.Name, job+"-") {
			continue
		}
		if last == nil || eventTime(e).After(eventTime(last)) {
			last = e
		}
	}
	if last == nil {
		return ""
	}
	return strings.TrimSpace(last.Reason + ": " + last.Message)
}

func eventTime(e *corev1.Event) time.Time {
	if !e.LastTimestamp.IsZero() {
		return e.LastTimestamp.Time
	}
	if !e.EventTime.IsZero() {
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}

func (s *session) jobOutput(ctx context.Context, c *Cluster, job string) ([]byte, error) {
	pods, err := c.Kube.CoreV1().Pods(ScanningNamespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil || len(pods.Items) == 0 {
		return nil, err
	}
	limit := kubeBenchLogLimit
	stream, err := c.Kube.CoreV1().Pods(ScanningNamespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{Container: "kube-bench", LimitBytes: &limit}).Stream(ctx)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return io.ReadAll(io.LimitReader(stream, limit))
}

func (s *session) deleteRunJobs(ctx context.Context, c *Cluster, id string) error {
	jobs, err := c.Kube.BatchV1().Jobs(ScanningNamespace).List(ctx, metav1.ListOptions{LabelSelector: runLabel + "=" + id})
	if err != nil {
		return err
	}
	policy := metav1.DeletePropagationBackground
	for _, j := range jobs.Items {
		if j.Labels[OwnerLabel] != string(s.o.UID) {
			continue
		}
		uid := j.UID
		if err = c.Kube.BatchV1().Jobs(ScanningNamespace).Delete(ctx, j.Name, metav1.DeleteOptions{PropagationPolicy: &policy, Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
