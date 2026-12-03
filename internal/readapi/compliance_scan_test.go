package readapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/compliance"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func storeCompliance(t *testing.T, c client.Client, name, key string, v any, owner string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "aep-system", Labels: map[string]string{"aep.aenix.io/organization": owner}}, Data: map[string]string{key: string(raw)}}
	if err := c.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
}

func TestComplianceScanFindingsAndRuns(t *testing.T) {
	s, d, c, sign := fixture(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	o := &api.Organization{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "acme"}, o); err != nil {
		t.Fatal(err)
	}
	o.Spec.Profile = "small"
	if err := c.Update(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	findings := []compliance.Finding{}
	for i := 0; i < 5; i++ {
		findings = append(findings, compliance.Finding{Kind: compliance.KindVulnerability, Severity: "CRITICAL", ID: fmt.Sprintf("CVE-%d", i), Namespace: "shop", Workload: "ReplicaSet/web", Digest: "sha256:abc", Package: "apk-tools", FixedVersion: "2.12.6-r0"})
	}
	findings = append(findings, compliance.Finding{Kind: compliance.KindConfiguration, Severity: "MEDIUM", ID: "KSV001", Namespace: "other", Workload: "ReplicaSet/api"})
	pages, _ := compliance.Paginate("nonprod", now, findings)
	run := compliance.NormalizeCIS(compliance.RunID("nonprod", now), "nonprod", "cis-2.0", "v0.17.0", now, now, nil)
	summary := compliance.ScanSummary{SchemaVersion: compliance.ScanSchemaVersion, Tier: "nonprod", CollectedAt: now,
		Trivy: compliance.TrivySummary{State: compliance.StateCompleted}, CIS: compliance.CISSummary{State: run.State, Runs: []compliance.RunRef{run.Ref()}},
		FindingsTotal: int64(len(findings)), FindingPages: len(pages)}
	storeCompliance(t, c, compliance.ScanName("acme", "nonprod"), "summary.json", summary, "org-uid")
	storeCompliance(t, c, compliance.FindingsName("acme", "nonprod", 0), "findings.json", pages[0], "org-uid")
	storeCompliance(t, c, compliance.RunName("acme", run.ID), "run.json", run, "org-uid")
	storeCompliance(t, c, compliance.RunName("acme", "nonprod-cis-20260101t000000"), "run.json", run, "other-uid")
	admin := sign([]string{"aep-acme-admin"}, nil)

	w := call(s, "/v1/organizations/acme/compliance", admin)
	var overview struct{ Items []TierView }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &overview) != nil || len(overview.Items) != 1 || overview.Items[0].Scan == nil || overview.Items[0].ScanStale || !overview.Items[0].Stale {
		t.Fatalf("%d %s", w.Code, w.Body)
	}

	var page struct {
		Items      []FindingView
		Total      int
		NextCursor string
	}
	w = call(s, "/v1/organizations/acme/compliance/findings?kind=vulnerability&severity=critical&limit=2", admin)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Total != 5 || len(page.Items) != 2 || page.NextCursor != "2" || page.Items[0].Tier != "nonprod" || page.Items[0].FixedVersion == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = call(s, "/v1/organizations/acme/compliance/findings?kind=vulnerability&limit=2&cursor=4", admin)
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.NextCursor != "" {
		t.Fatalf("%s", w.Body)
	}
	w = call(s, "/v1/organizations/acme/compliance/findings?namespace=other", admin)
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Total != 1 || page.Items[0].ID != "KSV001" {
		t.Fatalf("%s", w.Body)
	}
	for _, bad := range []string{"tier=prod", "kind=secret", "severity=x", "limit=500", "cursor=-1"} {
		if w = call(s, "/v1/organizations/acme/compliance/findings?"+bad, admin); w.Code != 400 {
			t.Fatalf("%s: %d", bad, w.Code)
		}
	}

	var got struct{ Run compliance.CISRun }
	w = call(s, "/v1/organizations/acme/compliance/runs/"+run.ID, admin)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Run.Totals.NotAssessed != 4 || got.Run.Sections[0].Reason == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for path, code := range map[string]int{
		"/v1/organizations/acme/compliance/runs/prod-cis-20260101t000000":    404, // tier outside the profile
		"/v1/organizations/acme/compliance/runs/nonprod-cis-20250101t000000": 404,
		"/v1/organizations/acme/compliance/runs/x..y":                        404,
		"/v1/organizations/acme/compliance/runs/nonprod-cis-20260101t000000": 503, // foreign owner
	} {
		if w = call(s, path, admin); w.Code != code || strings.Contains(w.Body.String(), "other-uid") {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/compliance/findings", "/compliance/runs/" + run.ID} {
		if w = call(s, "/v1/organizations/acme"+path, sign([]string{"aep-acme-approver"}, nil)); w.Code != 403 {
			t.Fatalf("approver %s: %d", path, w.Code)
		}
		if w = call(s, "/v1/organizations/acme"+path, sign([]string{"aep-other-admin"}, nil)); w.Code != 403 {
			t.Fatalf("other org %s: %d", path, w.Code)
		}
	}
	if len(d.Actions()) != 0 {
		t.Fatal("compliance reads only management snapshots")
	}
	// A page from another collection is never mixed with the summary.
	summary.CollectedAt = now.Add(time.Minute)
	raw, _ := json.Marshal(summary)
	cm := &corev1.ConfigMap{}
	_ = c.Get(context.Background(), client.ObjectKey{Namespace: "aep-system", Name: compliance.ScanName("acme", "nonprod")}, cm)
	cm.Data["summary.json"] = string(raw)
	_ = c.Update(context.Background(), cm)
	if w = call(s, "/v1/organizations/acme/compliance/findings", admin); w.Code != 503 {
		t.Fatalf("%d", w.Code)
	}
}
