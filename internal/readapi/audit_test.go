package readapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/audit"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestAuditStatus(t *testing.T) {
	s, _, c, sign := fixture(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	get := func(group string) (int, AuditStatusView, string) {
		w := call(s, "/v1/organizations/acme/audit/status", sign([]string{group}, nil))
		var v AuditStatusView
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v, w.Body.String()
	}
	for group, code := range map[string]int{"aep-acme-developer": 403, "aep-acme-approver": 403, "aep-other-admin": 403, "aep-acme-auditor": 200, "aep-acme-platform": 200, "aep-acme-admin": 200} {
		if got, _, body := get(group); got != code {
			t.Fatalf("%s: %d %s", group, got, body)
		}
	}
	if _, v, _ := get("aep-acme-auditor"); v.State != AuditNotConfigured {
		t.Fatalf("%+v", v)
	}
	o := &api.Organization{}
	if err := c.Get(ctx, client.ObjectKey{Name: "acme"}, o); err != nil {
		t.Fatal(err)
	}
	o.Spec.Audit = &api.AuditSpec{Destinations: []api.AuditDestination{{Name: "siem", Type: "syslog", Endpoint: "siem.example:6514", Format: "cef"}}}
	if err := c.Update(ctx, o); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "acme"}, o); err != nil {
		t.Fatal(err)
	}
	if _, v, _ := get("aep-acme-auditor"); v.State != AuditUnknown || !v.Stale || len(v.Conditions) != 3 || v.Conditions[0].Reason != "NotReported" {
		t.Fatalf("missing status not unknown: %+v", v)
	}
	st := audit.OrgStatus{Organization: "acme", UID: string(o.UID), ConfigGeneration: o.Generation, UpdatedAt: now.Format(time.RFC3339), LastEventAt: now.Format(time.RFC3339),
		Sources:      []audit.SourceStatus{{Name: "management-watch", Category: "management", LastSeen: now.Format(time.RFC3339)}},
		Destinations: []audit.DestinationStatus{{Name: "siem", Type: "syslog", Format: "cef", Ready: true, Delivered: 4, LastAckAt: now.Format(time.RFC3339)}}}
	raw, _ := json.Marshal(st)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: audit.OrgStatusName("acme"), Namespace: "aep-system"}, Data: map[string]string{audit.StatusKey: string(raw)}}
	if err := c.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	// Fresh status but no conditions for this generation: not healthy.
	if _, v, _ := get("aep-acme-auditor"); v.State != AuditDegraded || v.Stale || len(v.Destinations) != 1 || v.Destinations[0].Delivered != 4 {
		t.Fatalf("%+v", v)
	}
	for _, typ := range []string{"AuditSourcesReady", "AuditDestinationsReady", "AuditDeliveryHealthy"} {
		meta.SetStatusCondition(&o.Status.Conditions, metav1.Condition{Type: typ, Status: metav1.ConditionTrue, Reason: "Reconciled", ObservedGeneration: o.Generation})
	}
	if err := c.Update(ctx, o); err != nil {
		t.Fatal(err)
	}
	_, v, body := get("aep-acme-admin")
	if v.State != AuditHealthy {
		t.Fatalf("%s", body)
	}
	if strings.Contains(body, "siem.example") {
		t.Fatal("endpoint exposed")
	}
	s.now = func() time.Time { return now.Add(10 * time.Minute) }
	if _, v, _ := get("aep-acme-admin"); v.State != AuditUnknown || !v.Stale {
		t.Fatalf("stale status shown healthy: %+v", v)
	}
}
