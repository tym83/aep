package compliance

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func report(kind, ns, workload string, report map[string]any) unstructured.Unstructured {
	u := unstructured.Unstructured{Object: map[string]any{"apiVersion": "aquasecurity.github.io/v1alpha1", "kind": kind, "report": report}}
	u.SetNamespace(ns)
	u.SetName(workload)
	u.SetLabels(map[string]string{"trivy-operator.resource.kind": "ReplicaSet", "trivy-operator.resource.name": workload, "trivy-operator.container.name": "app"})
	return u
}

func TestTrivyResults(t *testing.T) {
	vuln := report("VulnerabilityReport", "shop", "web", map[string]any{
		"updateTimestamp": "2026-12-01T10:00:00Z",
		"scanner":         map[string]any{"name": "Trivy", "version": "0.69.3"},
		"registry":        map[string]any{"server": "docker.io"},
		"artifact":        map[string]any{"repository": "library/alpine", "tag": "3.14.0", "digest": "sha256:abc"},
		"vulnerabilities": []any{
			map[string]any{"vulnerabilityID": "CVE-2021-36159", "severity": "CRITICAL", "resource": "apk-tools", "installedVersion": "2.12.5-r1", "fixedVersion": "2.12.6-r0", "title": strings.Repeat("x", 500)},
			map[string]any{"vulnerabilityID": "CVE-LOW", "severity": "LOW", "resource": "zlib"},
			map[string]any{"vulnerabilityID": "CVE-HIGH", "severity": "HIGH", "resource": "busybox"},
		}})
	config := report("ConfigAuditReport", "shop", "web", map[string]any{"updateTimestamp": "2026-12-01T09:00:00Z", "checks": []any{
		map[string]any{"checkID": "KSV001", "severity": "MEDIUM", "success": false, "title": "privilege escalation", "messages": []any{"secret=1"}},
		map[string]any{"checkID": "KSV002", "severity": "HIGH", "success": true},
	}})
	other := report("ConfigAuditReport", "shop", "worker", map[string]any{})
	sum, findings := TrivyResults([]unstructured.Unstructured{vuln}, []unstructured.Unstructured{config, other}, []string{"CRITICAL", "HIGH", "MEDIUM"})
	if sum.Vulnerabilities.Critical != 1 || sum.Vulnerabilities.High != 1 || sum.Vulnerabilities.Low != 0 || sum.Configuration.Medium != 1 {
		t.Fatalf("%+v", sum)
	}
	if sum.Coverage != (Coverage{Expected: 2, Assessed: 1}) || sum.ScannerVersion != "0.69.3" || sum.Images != 1 {
		t.Fatalf("%+v", sum)
	}
	if sum.OldestReport.Hour() != 9 || sum.NewestReport.Hour() != 10 {
		t.Fatalf("%+v", sum)
	}
	if len(findings) != 3 || findings[0].ID != "CVE-2021-36159" || findings[0].FixedVersion != "2.12.6-r0" || findings[0].Digest != "sha256:abc" || findings[0].Image != "docker.io/library/alpine:3.14.0" || len(findings[0].Title) != maxText {
		t.Fatalf("%+v", findings)
	}
	raw, _ := json.Marshal(findings)
	if strings.Contains(string(raw), "secret=1") {
		t.Fatal("report messages must not be stored")
	}
	pages, truncated := Paginate("nonprod", time.Now(), make([]Finding, MaxFindings+5))
	if !truncated || len(pages) != MaxFindings/FindingsPerPage || len(pages[len(pages)-1].Findings) != FindingsPerPage {
		t.Fatal(len(pages), truncated)
	}
}

const bench = `{"Controls":[{"id":"4","version":"cis-2.0","text":"Worker Node Security Configuration","node_type":"node","tests":[{"section":"4.1","desc":"Worker Node Configuration Files","results":[{"test_number":"4.1.1","test_desc":"service file permissions","status":"PASS","scored":true},{"test_number":"4.1.10","test_desc":"kubelet config ownership","status":"FAIL","scored":true,"remediation":"chown"}]},{"section":"4.2","desc":"Kubelet","results":[{"test_number":"4.2.1","test_desc":"anonymous auth","status":"WARN","scored":true}]}]}]}`

func TestNormalizeCIS(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	run := NormalizeCIS(RunID("nonprod", now), "nonprod", "cis-2.0", "v0.17.0", now, now.Add(time.Minute), []NodeOutput{
		{Node: "a", State: "completed", Output: []byte("warning: x\n" + bench)},
		{Node: "b", State: "completed", Output: []byte(strings.ReplaceAll(bench, `"FAIL"`, `"PASS"`))},
		{Node: "c", State: "timeout", Message: "pod Pending; waiting ErrImagePull: denied"},
	})
	if run.State != StatePartial || len(run.Nodes) != 3 || run.Nodes[2].State != "timeout" || run.Nodes[2].Message != "pod Pending; waiting ErrImagePull: denied" {
		t.Fatalf("%+v", run.Nodes)
	}
	if run.Totals.Pass != 3 || run.Totals.Fail != 1 || run.Totals.Warn != 2 || run.Totals.NotAssessed != 4 {
		t.Fatalf("%+v", run.Totals)
	}
	ids := []string{}
	for _, c := range run.Controls {
		ids = append(ids, c.ID+"="+c.Status)
	}
	if strings.Join(ids, ",") != "4.1.1=pass,4.1.10=fail,4.2.1=warn" {
		t.Fatal(ids)
	}
	if run.Sections[0].ID != "1" || run.Sections[0].State != "not-assessed" || run.Sections[0].Reason != HostedControlPlaneReason {
		t.Fatalf("%+v", run.Sections)
	}
	if RunTier(run.ID) != "nonprod" || RunTier("prod-cis-x") != "" || RunTier("../x") != "" {
		t.Fatal(run.ID)
	}
	if failed := NormalizeCIS("x", "nonprod", "cis-2.0", "", now, now, []NodeOutput{{Node: "a", State: "completed", Output: []byte("garbage")}}); failed.State != StateFailed {
		t.Fatal(failed.State)
	}
}
