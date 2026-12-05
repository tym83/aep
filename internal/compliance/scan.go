package compliance

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ScanSchemaVersion versions ScanSummary, Finding pages and CISRun records.
const ScanSchemaVersion = 1

// Bounds keep every management ConfigMap well below the 1 MiB object limit.
const (
	// MaxFindings bounds the stored findings of one tier (both kinds).
	MaxFindings = 2000
	// FindingsPerPage bounds one findings ConfigMap.
	FindingsPerPage = 400
	// MaxControls bounds the controls stored in one CIS run.
	MaxControls = 400
	// MaxRuns is how many CIS runs per tier are retained.
	MaxRuns = 5
	maxText = 300
)

// Scan states. Unknown and stale are never reported as healthy.
const (
	StateNotConfigured = "NotConfigured"
	StatePending       = "Pending"
	StateRunning       = "Running"
	StateCompleted     = "Completed"
	StatePartial       = "Partial"
	StateFailed        = "Failed"
)

// Finding kinds.
const (
	KindVulnerability = "vulnerability"
	KindConfiguration = "configuration"
)

// Severities in descending order.
var Severities = []string{"CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN"}

func severityRank(s string) int {
	for i, v := range Severities {
		if v == s {
			return i
		}
	}
	return len(Severities)
}

// SeverityCounts counts findings by severity.
type SeverityCounts struct {
	Critical int64 `json:"critical"`
	High     int64 `json:"high"`
	Medium   int64 `json:"medium"`
	Low      int64 `json:"low"`
	Unknown  int64 `json:"unknown"`
}

func (c *SeverityCounts) add(severity string, n int64) {
	switch strings.ToUpper(severity) {
	case "CRITICAL":
		c.Critical += n
	case "HIGH":
		c.High += n
	case "MEDIUM":
		c.Medium += n
	case "LOW":
		c.Low += n
	default:
		c.Unknown += n
	}
}

// Coverage compares what a scanner was expected to assess with what it did.
type Coverage struct {
	Expected int64 `json:"expected"`
	Assessed int64 `json:"assessed"`
}

// Finding is one bounded, sanitized scanner result. It never carries report
// messages, manifests or secret material.
type Finding struct {
	Kind      string `json:"kind"`
	Severity  string `json:"severity"`
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	Namespace string `json:"namespace"`
	Workload  string `json:"workload"`
	Container string `json:"container,omitempty"`
	// Image fields identify the scanned artifact of vulnerability findings.
	Image          string `json:"image,omitempty"`
	Digest         string `json:"digest,omitempty"`
	Package        string `json:"package,omitempty"`
	Installed      string `json:"installedVersion,omitempty"`
	FixedVersion   string `json:"fixedVersion,omitempty"`
	PrimaryLink    string `json:"primaryLink,omitempty"`
	Category       string `json:"category,omitempty"`
	ReportedAt     string `json:"reportedAt,omitempty"`
	ScannerVersion string `json:"scannerVersion,omitempty"`
}

// TrivySummary describes the tier's trivy-operator results.
type TrivySummary struct {
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	ScannerVersion string `json:"scannerVersion,omitempty"`
	// DBRepository is the configured database source. trivy-operator reports
	// carry no database version, so freshness is shown by report times.
	DBRepository string     `json:"dbRepository,omitempty"`
	OldestReport *time.Time `json:"oldestReport,omitempty"`
	NewestReport *time.Time `json:"newestReport,omitempty"`
	// Coverage: workloads with a configuration audit report versus those
	// that also have a vulnerability report.
	Coverage        Coverage       `json:"coverage"`
	Vulnerabilities SeverityCounts `json:"vulnerabilities"`
	// Configuration counts failed configuration checks by severity.
	Configuration SeverityCounts `json:"configuration"`
	Images        int64          `json:"images"`
}

// CISCounts counts control outcomes.
type CISCounts struct {
	Pass        int64 `json:"pass"`
	Fail        int64 `json:"fail"`
	Warn        int64 `json:"warn"`
	Info        int64 `json:"info"`
	NotAssessed int64 `json:"notAssessed"`
}

// RunRef lists a stored CIS run.
type RunRef struct {
	ID          string    `json:"id"`
	State       string    `json:"state"`
	StartedAt   time.Time `json:"startedAt"`
	CompletedAt time.Time `json:"completedAt"`
	Totals      CISCounts `json:"totals"`
}

// ActiveRun is a CIS run whose node jobs are still executing.
type ActiveRun struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"startedAt"`
	Nodes     []string  `json:"nodes"`
	Benchmark string    `json:"benchmark"`
}

// CISSummary describes benchmark runs of the tier.
type CISSummary struct {
	State     string     `json:"state"`
	Reason    string     `json:"reason,omitempty"`
	Benchmark string     `json:"benchmark,omitempty"`
	Coverage  Coverage   `json:"coverage"`
	Totals    CISCounts  `json:"totals"`
	Active    *ActiveRun `json:"active,omitempty"`
	Runs      []RunRef   `json:"runs"`
}

// Exception is a Kyverno PolicyException observed in the tier.
type Exception struct {
	Name          string    `json:"name"`
	ChangeRequest string    `json:"changeRequest"`
	Expires       time.Time `json:"expires"`
	// Expired exceptions are still effective until the cleanup removes them.
	Expired bool     `json:"expired"`
	Policy  string   `json:"policy,omitempty"`
	Rules   []string `json:"rules,omitempty"`
}

// ScanSummary is the versioned per-tier scan snapshot stored beside the
// policy snapshot. Findings and runs live in separate ConfigMaps.
type ScanSummary struct {
	SchemaVersion     int          `json:"schemaVersion"`
	Tier              string       `json:"tier"`
	CollectedAt       time.Time    `json:"collectedAt"`
	Trivy             TrivySummary `json:"trivy"`
	CIS               CISSummary   `json:"cis"`
	Exceptions        []Exception  `json:"exceptions"`
	FindingsTotal     int64        `json:"findingsTotal"`
	FindingPages      int          `json:"findingPages"`
	FindingsTruncated bool         `json:"findingsTruncated"`
}

// FindingPage is one stored page of findings.
type FindingPage struct {
	SchemaVersion int       `json:"schemaVersion"`
	Tier          string    `json:"tier"`
	CollectedAt   time.Time `json:"collectedAt"`
	Page          int       `json:"page"`
	Findings      []Finding `json:"findings"`
}

// SectionResult is one CIS benchmark section.
type SectionResult struct {
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	State  string    `json:"state"` // assessed or not-assessed
	Reason string    `json:"reason,omitempty"`
	Counts CISCounts `json:"counts"`
}

// ControlResult aggregates one control across nodes.
type ControlResult struct {
	ID          string `json:"id"`
	Section     string `json:"section"`
	Text        string `json:"text"`
	Status      string `json:"status"` // worst of fail, warn, info, pass
	Scored      bool   `json:"scored"`
	PassNodes   int64  `json:"passNodes"`
	FailNodes   int64  `json:"failNodes"`
	WarnNodes   int64  `json:"warnNodes"`
	Remediation string `json:"remediation,omitempty"`
}

// NodeResult is the outcome of one node's benchmark job.
type NodeResult struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

// CISRun is one stored benchmark run.
type CISRun struct {
	SchemaVersion     int             `json:"schemaVersion"`
	ID                string          `json:"id"`
	Tier              string          `json:"tier"`
	Benchmark         string          `json:"benchmark"`
	Scanner           string          `json:"scanner"`
	ScannerVersion    string          `json:"scannerVersion"`
	State             string          `json:"state"`
	StartedAt         time.Time       `json:"startedAt"`
	CompletedAt       time.Time       `json:"completedAt"`
	Nodes             []NodeResult    `json:"nodes"`
	Sections          []SectionResult `json:"sections"`
	Controls          []ControlResult `json:"controls"`
	ControlsTruncated bool            `json:"controlsTruncated"`
	Totals            CISCounts       `json:"totals"`
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxText {
		return s[:maxText]
	}
	return s
}

// TrivyResults aggregates trivy-operator VulnerabilityReports and
// ConfigAuditReports into summary counts and severity-ordered findings.
func TrivyResults(vulnerability, config []unstructured.Unstructured, severities []string) (TrivySummary, []Finding) {
	sum := TrivySummary{State: StatePending}
	allowed := map[string]bool{}
	for _, s := range severities {
		allowed[strings.ToUpper(s)] = true
	}
	findings := []Finding{}
	workload := func(u unstructured.Unstructured) (string, string) {
		l := u.GetLabels()
		kind, name := l["trivy-operator.resource.kind"], l["trivy-operator.resource.name"]
		if kind == "" {
			return u.GetName(), ""
		}
		return kind + "/" + name, l["trivy-operator.container.name"]
	}
	stamp := func(u unstructured.Unstructured) string {
		ts, _, _ := unstructured.NestedString(u.Object, "report", "updateTimestamp")
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			if sum.OldestReport == nil || t.Before(*sum.OldestReport) {
				v := t
				sum.OldestReport = &v
			}
			if sum.NewestReport == nil || t.After(*sum.NewestReport) {
				v := t
				sum.NewestReport = &v
			}
		}
		return ts
	}
	expected, assessed, images := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, u := range config {
		w, _ := workload(u)
		expected[u.GetNamespace()+"/"+w] = true
		ts := stamp(u)
		checks, _, _ := unstructured.NestedSlice(u.Object, "report", "checks")
		for _, raw := range checks {
			c, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if success, _ := c["success"].(bool); success {
				continue
			}
			sev, _ := c["severity"].(string)
			sev = strings.ToUpper(sev)
			sum.Configuration.add(sev, 1)
			id, _ := c["checkID"].(string)
			title, _ := c["title"].(string)
			category, _ := c["category"].(string)
			findings = append(findings, Finding{Kind: KindConfiguration, Severity: sev, ID: clip(id), Title: clip(title), Namespace: u.GetNamespace(), Workload: w, Category: clip(category), ReportedAt: ts})
		}
	}
	for _, u := range vulnerability {
		w, container := workload(u)
		key := u.GetNamespace() + "/" + w
		assessed[key] = true
		expected[key] = true
		ts := stamp(u)
		version, _, _ := unstructured.NestedString(u.Object, "report", "scanner", "version")
		if version != "" {
			sum.ScannerVersion = version
		}
		server, _, _ := unstructured.NestedString(u.Object, "report", "registry", "server")
		repo, _, _ := unstructured.NestedString(u.Object, "report", "artifact", "repository")
		tag, _, _ := unstructured.NestedString(u.Object, "report", "artifact", "tag")
		digest, _, _ := unstructured.NestedString(u.Object, "report", "artifact", "digest")
		image := repo
		if server != "" {
			image = server + "/" + repo
		}
		if tag != "" {
			image += ":" + tag
		}
		images[image+"@"+digest] = true
		vulns, _, _ := unstructured.NestedSlice(u.Object, "report", "vulnerabilities")
		for _, raw := range vulns {
			v, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			sev, _ := v["severity"].(string)
			sev = strings.ToUpper(sev)
			if len(allowed) > 0 && !allowed[sev] {
				continue
			}
			sum.Vulnerabilities.add(sev, 1)
			str := func(k string) string { s, _ := v[k].(string); return clip(s) }
			findings = append(findings, Finding{Kind: KindVulnerability, Severity: sev, ID: str("vulnerabilityID"), Title: str("title"), Namespace: u.GetNamespace(), Workload: w, Container: container,
				Image: clip(image), Digest: clip(digest), Package: str("resource"), Installed: str("installedVersion"), FixedVersion: str("fixedVersion"), PrimaryLink: str("primaryLink"), ReportedAt: ts, ScannerVersion: version})
		}
	}
	sum.Coverage = Coverage{Expected: int64(len(expected)), Assessed: int64(len(assessed))}
	sum.Images = int64(len(images))
	SortFindings(findings)
	return sum, findings
}

// SortFindings orders findings by severity, then fix availability, then identity.
func SortFindings(f []Finding) {
	sort.SliceStable(f, func(i, j int) bool {
		a, b := f[i], f[j]
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra < rb
		}
		if (a.FixedVersion != "") != (b.FixedVersion != "") {
			return a.FixedVersion != ""
		}
		return a.Kind+a.Namespace+a.Workload+a.Container+a.ID+a.Package < b.Kind+b.Namespace+b.Workload+b.Container+b.ID+b.Package
	})
}

// Paginate bounds and splits findings into stored pages.
func Paginate(tier string, now time.Time, findings []Finding) (pages []FindingPage, truncated bool) {
	if len(findings) > MaxFindings {
		findings, truncated = findings[:MaxFindings], true
	}
	for i := 0; i < len(findings); i += FindingsPerPage {
		end := min(i+FindingsPerPage, len(findings))
		pages = append(pages, FindingPage{SchemaVersion: ScanSchemaVersion, Tier: tier, CollectedAt: now, Page: len(pages), Findings: findings[i:end]})
	}
	return pages, truncated
}

// kube-bench JSON output (kube-bench run --json).
type benchOutput struct {
	Controls []struct {
		ID       string `json:"id"`
		Version  string `json:"version"`
		Text     string `json:"text"`
		NodeType string `json:"node_type"`
		Tests    []struct {
			Section string `json:"section"`
			Desc    string `json:"desc"`
			Results []struct {
				TestNumber  string `json:"test_number"`
				TestDesc    string `json:"test_desc"`
				Status      string `json:"status"`
				Scored      bool   `json:"scored"`
				Remediation string `json:"remediation"`
			} `json:"results"`
		} `json:"tests"`
	} `json:"Controls"`
}

// HostedControlPlaneReason explains the control-plane sections of a tenant
// cluster whose control plane Kamaji hosts in the management cluster.
const HostedControlPlaneReason = "control plane hosted by Kamaji in the management cluster: its processes and files are outside the tenant node boundary, so tenant scans cannot assess them"

// PoliciesReason explains the CIS policies section.
const PoliciesReason = "policy controls are manual in the benchmark; Kyverno admission results and the Trivy configuration audit report them"

// NodeOutput is the raw benchmark output of one node.
type NodeOutput struct {
	Node   string
	State  string // completed, failed, timeout
	Output []byte
	// Message explains a node that did not complete, e.g. the benchmark
	// pod's waiting reason; empty falls back to a generic message.
	Message string
}

// NormalizeCIS turns per-node kube-bench outputs into one run. Sections 1-3
// (control plane, etcd, control-plane configuration) and 5 (policies) are
// reported as not assessed with their reason.
func NormalizeCIS(id, tier, benchmark, scannerVersion string, started, completed time.Time, nodes []NodeOutput) CISRun {
	run := CISRun{SchemaVersion: ScanSchemaVersion, ID: id, Tier: tier, Benchmark: benchmark, Scanner: "kube-bench", ScannerVersion: scannerVersion, StartedAt: started, CompletedAt: completed, Nodes: []NodeResult{}, Sections: []SectionResult{}, Controls: []ControlResult{}}
	sections := map[string]*SectionResult{}
	controls := map[string]*ControlResult{}
	order := []string{}
	ok := 0
	for _, n := range nodes {
		res := NodeResult{Name: n.Node, State: n.State}
		if n.State != "completed" {
			res.Message = "benchmark job did not complete"
			if n.Message != "" {
				res.Message = clip(n.Message)
			}
			run.Nodes = append(run.Nodes, res)
			continue
		}
		var out benchOutput
		if err := json.Unmarshal(lastJSON(n.Output), &out); err != nil || len(out.Controls) == 0 {
			res.State, res.Message = "failed", "benchmark output could not be parsed"
			run.Nodes = append(run.Nodes, res)
			continue
		}
		ok++
		run.Nodes = append(run.Nodes, res)
		for _, c := range out.Controls {
			for _, t := range c.Tests {
				sec := sections[t.Section]
				if sec == nil {
					sec = &SectionResult{ID: t.Section, Text: clip(t.Desc), State: "assessed"}
					sections[t.Section] = sec
				}
				for _, r := range t.Results {
					ctl := controls[r.TestNumber]
					if ctl == nil {
						ctl = &ControlResult{ID: r.TestNumber, Section: t.Section, Text: clip(r.TestDesc), Scored: r.Scored, Remediation: clip(r.Remediation)}
						controls[r.TestNumber] = ctl
						order = append(order, r.TestNumber)
					}
					switch strings.ToUpper(r.Status) {
					case "PASS":
						ctl.PassNodes++
						sec.Counts.Pass++
					case "FAIL":
						ctl.FailNodes++
						sec.Counts.Fail++
					case "WARN":
						ctl.WarnNodes++
						sec.Counts.Warn++
					default:
						sec.Counts.Info++
						if ctl.Status == "" {
							ctl.Status = "info"
						}
					}
				}
			}
		}
	}
	for _, id := range order {
		c := controls[id]
		switch {
		case c.FailNodes > 0:
			c.Status = "fail"
		case c.WarnNodes > 0:
			c.Status = "warn"
		case c.PassNodes > 0:
			c.Status = "pass"
		default:
			c.Status = "info"
		}
		run.Controls = append(run.Controls, *c)
	}
	sort.SliceStable(run.Controls, func(i, j int) bool { return controlLess(run.Controls[i].ID, run.Controls[j].ID) })
	if len(run.Controls) > MaxControls {
		run.Controls, run.ControlsTruncated = run.Controls[:MaxControls], true
	}
	for _, s := range sections {
		run.Sections = append(run.Sections, *s)
	}
	for _, na := range []SectionResult{
		{ID: "1", Text: "Control Plane Components", Reason: HostedControlPlaneReason},
		{ID: "2", Text: "Etcd Node Configuration", Reason: HostedControlPlaneReason},
		{ID: "3", Text: "Control Plane Configuration", Reason: HostedControlPlaneReason},
		{ID: "5", Text: "Kubernetes Policies", Reason: PoliciesReason},
	} {
		na.State, na.Counts.NotAssessed = "not-assessed", 1
		run.Sections = append(run.Sections, na)
	}
	sort.SliceStable(run.Sections, func(i, j int) bool { return controlLess(run.Sections[i].ID, run.Sections[j].ID) })
	for _, s := range run.Sections {
		run.Totals.Pass += s.Counts.Pass
		run.Totals.Fail += s.Counts.Fail
		run.Totals.Warn += s.Counts.Warn
		run.Totals.Info += s.Counts.Info
		run.Totals.NotAssessed += s.Counts.NotAssessed
	}
	switch {
	case ok == 0:
		run.State = StateFailed
	case ok < len(nodes):
		run.State = StatePartial
	default:
		run.State = StateCompleted
	}
	return run
}

// lastJSON returns the last line of b that looks like a JSON object: kube-bench
// may log warnings before its result.
func lastJSON(b []byte) []byte {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); strings.HasPrefix(l, "{") {
			return []byte(l)
		}
	}
	return b
}

func controlLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		var x, y int
		_, ex := fmt.Sscanf(pa[i], "%d", &x)
		_, ey := fmt.Sscanf(pb[i], "%d", &y)
		if ex != nil || ey != nil {
			if pa[i] != pb[i] {
				return pa[i] < pb[i]
			}
			continue
		}
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

// Ref summarizes a run for the summary list.
func (r CISRun) Ref() RunRef {
	return RunRef{ID: r.ID, State: r.State, StartedAt: r.StartedAt, CompletedAt: r.CompletedAt, Totals: r.Totals}
}

// Names of the management ConfigMaps. Readers use them with get only.
func ScanName(org, tier string) string { return "compliance-scan-" + org + "-" + tier }
func FindingsName(org, tier string, page int) string {
	return fmt.Sprintf("compliance-findings-%s-%s-%d", org, tier, page)
}
func RunName(org, id string) string { return "compliance-run-" + org + "-" + id }

// RunID is <tier>-cis-<UTC timestamp>.
func RunID(tier string, t time.Time) string {
	return tier + "-cis-" + t.UTC().Format("20060102t150405")
}

// RunTier extracts the tier of a run id, or "" when it is malformed.
func RunTier(id string) string {
	tier, rest, ok := strings.Cut(id, "-cis-")
	if !ok || (tier != "nonprod" && tier != "prod") || len(rest) != 15 {
		return ""
	}
	if _, err := time.Parse("20060102t150405", rest); err != nil {
		return ""
	}
	return tier
}
