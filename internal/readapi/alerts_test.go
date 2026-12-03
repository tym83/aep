package readapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/alertnotifier"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestAlertsReadModel(t *testing.T) {
	s, _, c, sign := fixture(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	get := func(group, query string) (int, AlertsView) {
		t.Helper()
		w := call(s, "/v1/organizations/acme/alerts"+query, sign([]string{group}, nil))
		var out AlertsView
		if w.Code == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code, out
	}
	// Without spec.alerting the view is empty, not an error.
	if code, out := get("aep-acme-developer", ""); code != 200 || out.Configured || len(out.Items) != 0 {
		t.Fatal(code, out)
	}
	if code, _ := get("aep-other-admin", ""); code != 403 {
		t.Fatal("other organization", code)
	}
	o := &api.Organization{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "acme"}, o); err != nil {
		t.Fatal(err)
	}
	o.Spec.Alerting = &api.AlertingSpec{Destinations: []api.AlertDestination{{Name: "oncall", Type: "pagerduty"}, {Name: "ops", Type: "jsm"}}, RCA: &api.AlertRCASpec{Enabled: true}}
	o.Status.Conditions = []metav1.Condition{{Type: "AlertingReady", Status: "True", Reason: "Reconciled", LastTransitionTime: metav1.Now()}}
	if err := c.Update(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	// Configured but never reported: stale and unknown, never healthy.
	code, out := get("aep-acme-auditor", "")
	if code != 200 || !out.Configured || !out.Stale || len(out.Destinations) != 3 || len(out.Conditions) != 1 {
		t.Fatal(code, out)
	}
	for _, d := range out.Destinations {
		if d.State != "unknown" {
			t.Fatalf("%+v", d)
		}
	}
	view := alertnotifier.View{Version: alertnotifier.ViewVersion, Organization: "acme", UpdatedAt: now.Add(-time.Minute),
		Destinations: []alertnotifier.DestinationView{{Name: "oncall", Type: "pagerduty", Healthy: true, LastSuccessAt: now}, {Name: "ops", Type: "jsm", DeadLetters: 1, LastError: "rejected (401)"}},
		Alerts: []alertnotifier.AlertView{{DedupKey: "aep-acme-1", Status: "firing", Severity: "critical"}, {DedupKey: "aep-acme-2", Status: "resolved"}}}
	raw, _ := json.Marshal(view)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: alertnotifier.DefaultViewConfigMap, Namespace: "aep-acme", Labels: map[string]string{alertnotifier.OrganizationLabel: "acme"}}, Data: map[string]string{alertnotifier.ViewKey: string(raw)}}
	if err := c.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	code, out = get("aep-acme-developer", "?status=firing")
	if code != 200 || out.Stale || len(out.Items) != 1 || out.Items[0].DedupKey != "aep-acme-1" {
		t.Fatal(code, out)
	}
	states := map[string]string{}
	for _, d := range out.Destinations {
		states[d.Name] = d.State
	}
	if states["oncall"] != "healthy" || states["ops"] != "degraded" || states["rca"] != "unknown" {
		t.Fatal(states)
	}
	if code, _ = get("aep-acme-developer", "?status=open"); code != 400 {
		t.Fatal(code)
	}
	// An old read model is stale and reports no health.
	s.now = func() time.Time { return now.Add(10 * time.Minute) }
	if _, out = get("aep-acme-developer", ""); !out.Stale || out.Destinations[0].State != "unknown" {
		t.Fatal(out)
	}
	// A read model of another organization is refused.
	cm.Labels[alertnotifier.OrganizationLabel] = "globex"
	if err := c.Update(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	w := call(s, "/v1/organizations/acme/alerts", sign([]string{"aep-acme-admin"}, nil))
	if w.Code != 503 || strings.Contains(w.Body.String(), "globex") {
		t.Fatal(w.Code, w.Body)
	}
}
