package alertnotifier

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

const (
	testToken = "0123456789abcdef0123456789abcdef-token"
	testHMAC  = "0123456789abcdef0123456789abcdef-hmac"
)

// vendor is a recording mock of PagerDuty and JSM.
type vendor struct {
	mu       sync.Mutex
	requests []recorded
	// faults are answered, in order, before normal responses.
	faults []int
}

type recorded struct {
	Method, Path, Auth string
	Body               map[string]any
	Status             int
}

func (v *vendor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	body := map[string]any{}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	rec := recorded{Method: r.Method, Path: r.URL.RequestURI(), Auth: r.Header.Get("Authorization"), Body: body}
	if len(v.faults) > 0 {
		rec.Status = v.faults[0]
		v.faults = v.faults[1:]
		v.requests = append(v.requests, rec)
		if rec.Status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(rec.Status)
		return
	}
	rec.Status = http.StatusAccepted
	switch {
	case strings.HasPrefix(r.URL.Path, "/v2/alerts/requests/"):
		rec.Status = http.StatusOK
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"data":{"isSuccess":true,"status":"done","alertId":"alert-%s"}}`, strings.TrimPrefix(r.URL.Path, "/v2/alerts/requests/"))
	case strings.HasPrefix(r.URL.Path, "/v2/alerts"):
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"result":"Request will be processed","requestId":"req%d"}`, len(v.requests))
	default:
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"status":"success","dedup_key":%q}`, body["dedup_key"])
	}
	v.requests = append(v.requests, rec)
}

func (v *vendor) accepted(path string) []recorded {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []recorded
	for _, r := range v.requests {
		if strings.HasPrefix(r.Path, path) && r.Status < 300 {
			out = append(out, r)
		}
	}
	return out
}

func (v *vendor) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.requests)
}

type harness struct {
	t       *testing.T
	n       *Notifier
	h       *Handler
	now     time.Time
	client  *fake.Clientset
	pd, jsm *vendor
}

func secret(name string, data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "aep-acme", ResourceVersion: "1"}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

func newHarness(t *testing.T, edit func(*Config), objects ...runtime.Object) *harness {
	t.Helper()
	x := &harness{t: t, now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), pd: &vendor{}, jsm: &vendor{}}
	pd, jsm := httptest.NewServer(x.pd), httptest.NewServer(x.jsm)
	t.Cleanup(pd.Close)
	t.Cleanup(jsm.Close)
	cfg := &Config{
		Organization: "acme", IngestSecret: "alert-notifier-ingest",
		Destinations: []DestinationConfig{{Name: "pd", Type: TypePagerDuty, Secret: "pd-key", Endpoint: pd.URL}, {Name: "jsm", Type: TypeJSM, Secret: "jsm-key", Endpoint: jsm.URL}},
	}
	if edit != nil {
		edit(cfg)
	}
	objects = append([]runtime.Object{
		secret("alert-notifier-ingest", map[string]string{IngestTokenKey: testToken, IngestHMACKey: testHMAC}),
		secret("pd-key", map[string]string{PagerDutyKey: "pd-routing-key"}),
		secret("jsm-key", map[string]string{JSMKey: "jsm-api-key"}),
	}, objects...)
	x.client = fake.NewClientset(objects...)
	optimisticConcurrency(x.client)
	n, err := New(cfg, x.client, "aep-acme")
	if err != nil {
		t.Fatal(err)
	}
	n.Now = func() time.Time { return x.now }
	x.n, x.h = n, &Handler{N: n}
	return x
}

// optimisticConcurrency makes the fake API server reject ConfigMap updates
// with a stale resourceVersion, as the real one does.
func optimisticConcurrency(c *fake.Clientset) {
	var mu sync.Mutex
	version := 100
	c.PrependReactor("*", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		switch a.GetVerb() {
		case "create":
			a := a.(ktesting.CreateAction)
			cm := a.GetObject().(*corev1.ConfigMap).DeepCopy()
			version++
			cm.ResourceVersion = strconv.Itoa(version)
			if err := c.Tracker().Create(a.GetResource(), cm, a.GetNamespace()); err != nil {
				return true, nil, err
			}
			return true, cm, nil
		case "update":
			a := a.(ktesting.UpdateAction)
			cm := a.GetObject().(*corev1.ConfigMap).DeepCopy()
			old, err := c.Tracker().Get(a.GetResource(), a.GetNamespace(), cm.Name)
			if err != nil {
				return true, nil, err
			}
			if old.(*corev1.ConfigMap).ResourceVersion != cm.ResourceVersion {
				return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), cm.Name, fmt.Errorf("stale"))
			}
			version++
			cm.ResourceVersion = strconv.Itoa(version)
			return true, cm, c.Tracker().Update(a.GetResource(), cm, a.GetNamespace())
		}
		return false, nil, nil
	})
}

func (x *harness) post(path string, body any, header map[string]string) (int, map[string]any) {
	x.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	x.h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (x *harness) signed(body any) map[string]string {
	raw, _ := json.Marshal(body)
	ts := strconv.FormatInt(x.now.Unix(), 10)
	return map[string]string{TimestampHeader: ts, SignatureHeader: Signature([]byte(testHMAC), ts, raw)}
}

func (x *harness) dispatch(rounds int) {
	x.t.Helper()
	for i := 0; i < rounds; i++ {
		if err := x.n.Dispatch(context.Background()); err != nil {
			x.t.Fatal(err)
		}
		// One dispatcher tick passes between rounds.
		x.now = x.now.Add(tick)
	}
}

func (x *harness) advance(d time.Duration) { x.now = x.now.Add(d) }

func event(status, fp, project string, at time.Time) map[string]any {
	return map[string]any{"apiVersion": EventAPIVersion, "organization": "acme", "status": status, "fingerprint": fp, "tier": "prod", "project": project, "component": "api", "environment": "production", "rule": "HighErrorRate", "severity": "critical", "summary": "Errors above 5%", "startsAt": at.Format(time.RFC3339), "endsAt": at.Add(time.Minute).Format(time.RFC3339)}
}

func TestLifecycleDeliversOneIncidentPerDedupKey(t *testing.T) {
	x := newHarness(t, nil)
	firing := event("firing", "fp1", "shop", x.now)
	code, first := x.post(ObserverPath, firing, x.signed(firing))
	if code != http.StatusAccepted || first["duplicate"] != false || first["routed"] != true {
		t.Fatalf("firing: %d %v", code, first)
	}
	// Persist before 2xx: the group exists before any delivery.
	if groups, _ := x.n.Store.List(context.Background()); len(groups) != 1 || x.pd.count() != 0 {
		t.Fatalf("groups %d, vendor calls %d", len(groups), x.pd.count())
	}
	// A legitimate retry signs again and receives the same receipt.
	x.advance(time.Second)
	code, again := x.post(ObserverPath, firing, x.signed(firing))
	if code != http.StatusAccepted || again["receipt"] != first["receipt"] || again["duplicate"] != true {
		t.Fatalf("retry: %d %v", code, again)
	}
	// Replaying the identical signed request is refused.
	x.advance(time.Second)
	headers := x.signed(firing)
	if code, _ = x.post(ObserverPath, firing, headers); code != http.StatusAccepted {
		t.Fatal(code)
	}
	if code, _ = x.post(ObserverPath, firing, headers); code != http.StatusUnauthorized {
		t.Fatalf("replay answered %d", code)
	}
	x.dispatch(3)
	triggers := x.pd.accepted("/v2/enqueue")
	if len(triggers) != 1 || triggers[0].Body["event_action"] != "trigger" || triggers[0].Body["routing_key"] != "pd-routing-key" {
		t.Fatalf("PagerDuty triggers %+v", triggers)
	}
	key := triggers[0].Body["dedup_key"].(string)
	if !strings.HasPrefix(key, "aep-acme-") || triggers[0].Body["payload"].(map[string]any)["severity"] != "critical" {
		t.Fatalf("trigger %v", triggers[0].Body)
	}
	creates := x.jsm.accepted("/v2/alerts")
	if len(creates) != 2 || creates[0].Body["alias"] != key || creates[0].Auth != "GenieKey jsm-api-key" || creates[0].Body["priority"] != "P1" || !strings.HasPrefix(creates[1].Path, "/v2/alerts/requests/") {
		t.Fatalf("JSM create and confirmation %+v", creates)
	}
	x.advance(time.Minute)
	resolved := event("resolved", "fp1", "shop", x.now.Add(-time.Minute))
	if code, _ = x.post(ObserverPath, resolved, map[string]string{"Authorization": "Bearer " + testToken}); code != http.StatusAccepted {
		t.Fatal(code)
	}
	x.dispatch(3)
	all := x.pd.accepted("/v2/enqueue")
	if len(all) != 2 || all[1].Body["event_action"] != "resolve" || all[1].Body["dedup_key"] != key {
		t.Fatalf("PagerDuty lifecycle %+v", all)
	}
	closes := x.jsm.accepted("/v2/alerts/alert-")
	if len(closes) != 1 || !strings.Contains(closes[0].Path, "/close?identifierType=id") {
		t.Fatalf("JSM close %+v", x.jsm.requests)
	}
	view := BuildView(x.n.Config, mustList(t, x.n), x.now)
	if len(view.Alerts) != 1 || view.Alerts[0].Status != StatusResolved || view.Alerts[0].Deliveries["pd"].State != "delivered" || view.Alerts[0].Deliveries["jsm"].VendorRef == "" {
		t.Fatalf("view %+v", view.Alerts)
	}
	for _, d := range view.Destinations {
		if !d.Healthy || d.LastSuccessAt.IsZero() {
			t.Fatalf("destination %+v", d)
		}
	}
}

func mustList(t *testing.T, n *Notifier) []*Group {
	groups, err := n.Store.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

func TestRetriesHonourRetryAfterAndBackoff(t *testing.T) {
	x := newHarness(t, func(c *Config) { c.Destinations = c.Destinations[:1] })
	x.pd.faults = []int{http.StatusTooManyRequests, http.StatusBadGateway}
	firing := event("firing", "fp1", "shop", x.now)
	x.post(ObserverPath, firing, map[string]string{"Authorization": "Bearer " + testToken})
	x.dispatch(1)
	g := mustList(t, x.n)[0]
	d := g.Deliveries["pd"]
	if d.Attempts != 1 || d.NextAttempt.Sub(x.now.Add(-tick)) < 7*time.Second || d.LastStatus != 429 {
		t.Fatalf("after 429: %+v", d)
	}
	x.dispatch(1)
	if x.pd.count() != 1 {
		t.Fatal("retried before Retry-After")
	}
	x.advance(8 * time.Second)
	x.dispatch(1)
	if d = mustList(t, x.n)[0].Deliveries["pd"]; d.Attempts != 2 || d.LastStatus != 502 {
		t.Fatalf("after 502: %+v", d)
	}
	x.advance(maxBackoff)
	x.dispatch(1)
	if got := x.pd.accepted("/v2/enqueue"); len(got) != 1 || mustList(t, x.n)[0].Deliveries["pd"].State(x.now) != "delivered" {
		t.Fatalf("not delivered after retries: %+v", x.pd.requests)
	}
}

func TestPermanentFailureIsDeadLetteredAndRedrivenAfterRotation(t *testing.T) {
	x := newHarness(t, func(c *Config) { c.Destinations = c.Destinations[:1] })
	x.pd.faults = []int{http.StatusBadRequest}
	firing := event("firing", "fp1", "shop", x.now)
	x.post(ObserverPath, firing, map[string]string{"Authorization": "Bearer " + testToken})
	x.dispatch(2)
	d := mustList(t, x.n)[0].Deliveries["pd"]
	if !d.Dead || d.State(x.now) != "dead" {
		t.Fatalf("400 not dead lettered: %+v", d)
	}
	view := BuildView(x.n.Config, mustList(t, x.n), x.now)
	if view.Destinations[0].Healthy || view.Destinations[0].DeadLetters != 1 {
		t.Fatalf("health %+v", view.Destinations)
	}
	// Rotating the credential redrives the dead letter.
	s := secret("pd-key", map[string]string{PagerDutyKey: "rotated"})
	s.ResourceVersion = "2"
	if _, err := x.client.CoreV1().Secrets("aep-acme").Update(context.Background(), s, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	x.advance(time.Minute)
	x.dispatch(2)
	got := x.pd.accepted("/v2/enqueue")
	if len(got) != 1 || got[0].Body["routing_key"] != "rotated" {
		t.Fatalf("redrive %+v", x.pd.requests)
	}
}

func TestMissingCredentialsAreDeadLettered(t *testing.T) {
	x := newHarness(t, func(c *Config) { c.Destinations = c.Destinations[:1]; c.Destinations[0].Secret = "absent" })
	firing := event("firing", "fp1", "shop", x.now)
	x.post(ObserverPath, firing, map[string]string{"Authorization": "Bearer " + testToken})
	x.dispatch(1)
	d := mustList(t, x.n)[0].Deliveries["pd"]
	if !d.Dead || !strings.Contains(d.LastError, "absent") || x.pd.count() != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestDeliveryDoesNotDependOnRCA(t *testing.T) {
	x := newHarness(t, func(c *Config) {
		c.Destinations = c.Destinations[:1]
		c.RCA = RCAConfig{Enabled: true, URL: "http://127.0.0.1:1"}
	})
	analyze := map[string]any{"namespace": "acme", "project": "shop", "component": "api", "environment": "production", "alert": map[string]any{"id": "a1", "value": 7, "timestamp": x.now.Format(time.RFC3339), "rule": map[string]any{"name": "HighErrorRate"}}}
	if code, _ := x.post(LegacyAnalyzePath, analyze, x.signed(analyze)); code != http.StatusAccepted {
		t.Fatal(code)
	}
	for i := 0; i < RCAMaxAttempts+1; i++ {
		x.dispatch(1)
		x.advance(maxBackoff)
	}
	g := mustList(t, x.n)[0]
	if len(x.pd.accepted("/v2/enqueue")) != 1 || g.Deliveries["pd"].State(x.now) != "delivered" {
		t.Fatal("paging waited for RCA")
	}
	if rca := g.Deliveries[RCADestination]; !rca.Dead || rca.Attempts != RCAMaxAttempts {
		t.Fatalf("RCA %+v", rca)
	}
}

func TestRCAReceivesObserverPayload(t *testing.T) {
	var got map[string]any
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == RCAPath {
			_ = json.NewDecoder(r.Body).Decode(&got)
		}
		w.WriteHeader(200)
	}))
	defer agent.Close()
	x := newHarness(t, func(c *Config) { c.Destinations = c.Destinations[:1]; c.RCA = RCAConfig{Enabled: true, URL: agent.URL} })
	firing := event("firing", "fp1", "shop", x.now)
	x.post(ObserverPath, firing, map[string]string{"Authorization": "Bearer " + testToken})
	x.dispatch(1)
	if got["namespace"] != "acme" || got["project"] != "shop" {
		t.Fatalf("RCA payload %v", got)
	}
}

func TestGroupingSuppressionAndRepeat(t *testing.T) {
	x := newHarness(t, func(c *Config) {
		c.Destinations = c.Destinations[:1]
		c.Routes = []api.AlertRoute{{Name: "by-project", Destinations: []string{"pd"}, GroupBy: []string{"project"}, RepeatInterval: "1h",
			Suppressions: []api.AlertSuppression{{Start: "12:00", End: "12:30"}}}}
	})
	auth := map[string]string{"Authorization": "Bearer " + testToken}
	x.post(ObserverPath, event("firing", "fp1", "shop", x.now), auth)
	e2 := event("firing", "fp2", "shop", x.now)
	e2["rule"] = "Latency"
	x.post(ObserverPath, e2, auth)
	if groups := mustList(t, x.n); len(groups) != 1 || firingCount(groups[0]) != 2 {
		t.Fatalf("grouping: %d groups", len(groups))
	}
	x.dispatch(1)
	if x.pd.count() != 0 || mustList(t, x.n)[0].Deliveries["pd"].State(x.now) != "suppressed" {
		t.Fatal("trigger sent inside the suppression window")
	}
	x.advance(31 * time.Minute)
	x.dispatch(1)
	if len(x.pd.accepted("/v2/enqueue")) != 1 {
		t.Fatal("trigger not delivered after the window")
	}
	// One resolved member keeps the incident open.
	x.post(ObserverPath, event("resolved", "fp1", "shop", x.now), auth)
	x.dispatch(1)
	if len(x.pd.accepted("/v2/enqueue")) != 1 {
		t.Fatal("resolved while a member still fires")
	}
	x.advance(time.Hour)
	x.dispatch(2)
	got := x.pd.accepted("/v2/enqueue")
	if len(got) != 2 || got[1].Body["event_action"] != "trigger" {
		t.Fatalf("repeat %+v", got)
	}
	e2["status"] = "resolved"
	x.post(ObserverPath, e2, auth)
	x.dispatch(1)
	if got = x.pd.accepted("/v2/enqueue"); len(got) != 3 || got[2].Body["event_action"] != "resolve" || got[2].Body["dedup_key"] != got[0].Body["dedup_key"] {
		t.Fatalf("resolve %+v", got)
	}
}

func TestResolveBeforeDeliveryCancelsTrigger(t *testing.T) {
	x := newHarness(t, func(c *Config) { c.Destinations = c.Destinations[:1] })
	auth := map[string]string{"Authorization": "Bearer " + testToken}
	x.post(ObserverPath, event("firing", "fp1", "shop", x.now), auth)
	x.post(ObserverPath, event("resolved", "fp1", "shop", x.now), auth)
	x.dispatch(2)
	if x.pd.count() != 0 {
		t.Fatalf("vendor called for an incident resolved before delivery: %+v", x.pd.requests)
	}
	// A reordered firing older than the resolution changes nothing.
	old := event("firing", "fp1", "shop", x.now.Add(-time.Hour))
	old["occurrenceId"] = "late"
	x.post(ObserverPath, old, auth)
	x.dispatch(1)
	if x.pd.count() != 0 || mustList(t, x.n)[0].Status != StatusResolved {
		t.Fatal("reordered event reopened the incident")
	}
}

func TestIngestAuthenticationAndOrganization(t *testing.T) {
	x := newHarness(t, func(c *Config) {
		c.TrustedServiceAccounts = []string{"system:serviceaccount:aep-system:aep-mcp-alert-router"}
		c.TokenAudience = "aep-alert-notifier"
	})
	x.client.PrependReactor("create", "tokenreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		review := a.(ktesting.CreateAction).GetObject().(*authv1.TokenReview)
		out := review.DeepCopy()
		if review.Spec.Token == "a.b.router" {
			out.Status = authv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"aep-alert-notifier"}, User: authv1.UserInfo{Username: "system:serviceaccount:aep-system:aep-mcp-alert-router"}}
		} else {
			out.Status = authv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"aep-alert-notifier"}, User: authv1.UserInfo{Username: "system:serviceaccount:other:intruder"}}
		}
		return true, out, nil
	})
	firing := event("firing", "fp1", "shop", x.now)
	for name, tc := range map[string]struct {
		header map[string]string
		code   int
	}{
		"none":            {nil, 401},
		"wrong token":     {map[string]string{"Authorization": "Bearer nope"}, 401},
		"router":          {map[string]string{"Authorization": "Bearer a.b.router"}, 202},
		"other account":   {map[string]string{"Authorization": "Bearer a.b.other"}, 401},
		"stale signature": {map[string]string{TimestampHeader: strconv.FormatInt(x.now.Add(-time.Hour).Unix(), 10), SignatureHeader: "00"}, 401},
	} {
		if code, _ := x.post(ObserverPath, firing, tc.header); code != tc.code {
			t.Errorf("%s: %d, want %d", name, code, tc.code)
		}
	}
	other := event("firing", "fp1", "shop", x.now)
	other["organization"] = "globex"
	if code, _ := x.post(ObserverPath, other, map[string]string{"Authorization": "Bearer " + testToken}); code != http.StatusForbidden {
		t.Errorf("another organization's event: %d", code)
	}
	// A failed request releases its signature for an identical retry.
	bad := map[string]any{"apiVersion": EventAPIVersion, "organization": "acme"}
	h := x.signed(bad)
	if code, _ := x.post(ObserverPath, bad, h); code != http.StatusBadRequest {
		t.Fatal(code)
	}
	if code, _ := x.post(ObserverPath, bad, h); code != http.StatusBadRequest {
		t.Fatalf("signature of a rejected request stayed reserved: %d", code)
	}
}

func TestAlertmanagerWebhook(t *testing.T) {
	x := newHarness(t, func(c *Config) {
		c.Destinations = c.Destinations[:1]
		c.Routes = []api.AlertRoute{{Name: "prod", Match: api.AlertMatch{Tiers: []string{"prod"}}, Destinations: []string{"pd"}}}
	})
	msg := func(status string) map[string]any {
		return map[string]any{"version": "4", "status": status, "alerts": []any{
			map[string]any{"status": status, "fingerprint": "f1", "labels": map[string]string{"alertname": "KubePodCrashLooping", "severity": "warning", "tier": "prod", "project": "shop"}, "annotations": map[string]string{"summary": "Pod restarts"}, "startsAt": x.now.Format(time.RFC3339), "endsAt": x.now.Add(time.Minute).Format(time.RFC3339)},
			map[string]any{"status": status, "fingerprint": "f2", "labels": map[string]string{"alertname": "Noise", "tier": "nonprod"}, "startsAt": x.now.Format(time.RFC3339)},
		}}
	}
	auth := map[string]string{"Authorization": "Bearer " + testToken}
	code, out := x.post(AlertmanagerPath, msg("firing"), auth)
	receipts, _ := out["receipts"].([]any)
	if code != 202 || len(receipts) != 2 || receipts[1].(map[string]any)["routed"] != false {
		t.Fatalf("%d %v", code, out)
	}
	// Alertmanager repeats firing notifications: they are duplicates.
	if _, out = x.post(AlertmanagerPath, msg("firing"), auth); out["receipts"].([]any)[0].(map[string]any)["duplicate"] != true {
		t.Fatalf("repeat %v", out)
	}
	x.dispatch(1)
	x.post(AlertmanagerPath, msg("resolved"), auth)
	x.dispatch(1)
	got := x.pd.accepted("/v2/enqueue")
	if len(got) != 2 || got[0].Body["payload"].(map[string]any)["severity"] != "warning" || got[1].Body["event_action"] != "resolve" {
		t.Fatalf("%+v", got)
	}
	labelled := msg("firing")
	labelled["alerts"].([]any)[0].(map[string]any)["labels"].(map[string]string)["aep_organization"] = "globex"
	if code, _ = x.post(AlertmanagerPath, labelled, auth); code != http.StatusForbidden {
		t.Fatalf("foreign organization label: %d", code)
	}
}

func TestSuppressionWindows(t *testing.T) {
	berlin := api.AlertSuppression{Weekdays: []string{"fri"}, Start: "22:00", End: "06:00", TimeZone: "Europe/Berlin"}
	w, err := parseWindow(berlin)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Europe/Berlin")
	for at, want := range map[time.Time]bool{
		time.Date(2026, 12, 4, 23, 0, 0, 0, loc): true,  // Friday night
		time.Date(2026, 12, 5, 5, 59, 0, 0, loc): true,  // crossing midnight into Saturday
		time.Date(2026, 12, 5, 6, 0, 0, 0, loc):  false, // ended
		time.Date(2026, 12, 3, 23, 0, 0, 0, loc): false, // Thursday
	} {
		if _, got := w.activeUntil(at); got != want {
			t.Errorf("%s: %v", at, got)
		}
	}
	abs, err := parseWindow(api.AlertSuppression{From: "2026-12-02T10:00:00Z", Until: "2026-12-02T11:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if end, ok := abs.activeUntil(time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC)); !ok || end.Hour() != 11 {
		t.Error(end, ok)
	}
	for _, bad := range []api.AlertSuppression{{Start: "10:00", End: "10:00"}, {From: "x", Until: "y"}, {Start: "25:00", End: "01:00"}, {Start: "10:00", End: "11:00", TimeZone: "Mars/Olympus"}} {
		if _, err := parseWindow(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestConfigValidation(t *testing.T) {
	base := func() *Config {
		return &Config{Organization: "acme", IngestSecret: "in", Destinations: []DestinationConfig{{Name: "pd", Type: TypePagerDuty, Secret: "s"}}}
	}
	if err := base().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*Config){
		"type":     func(c *Config) { c.Destinations[0].Type = "opsgenie" },
		"reserved": func(c *Config) { c.Destinations[0].Name = RCADestination },
		"route":    func(c *Config) { c.Routes = []api.AlertRoute{{Name: "r", Destinations: []string{"absent"}}} },
		"repeat":   func(c *Config) { c.Routes = []api.AlertRoute{{Name: "r", Destinations: []string{"pd"}, RepeatInterval: "1m"}} },
		"endpoint": func(c *Config) { c.Destinations[0].Endpoint = "https://user:pw@x" },
		"rca":      func(c *Config) { c.RCA = RCAConfig{Enabled: true} },
	} {
		c := base()
		edit(c)
		if c.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	for region, want := range map[string]string{"": "https://events.pagerduty.com", "eu": "https://events.eu.pagerduty.com"} {
		if got, _ := (DestinationConfig{Type: TypePagerDuty, Region: region}).BaseURL(); got != want {
			t.Error(got)
		}
	}
	if got, _ := (DestinationConfig{Type: TypeJSM, Region: "eu"}).BaseURL(); got != "https://api.eu.atlassian.com/jsm/ops/integration" {
		t.Error(got)
	}
}

func TestRetryAfterAndBackoffBounds(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if retryAfter("30", now) != 30*time.Second || retryAfter("99999", now) != time.Hour || retryAfter(now.Add(time.Minute).Format(http.TimeFormat), now) != time.Minute || retryAfter("junk", now) != 0 {
		t.Error("Retry-After parsing")
	}
	for attempts := 0; attempts < 40; attempts++ {
		if d := backoff(attempts); d <= 0 || d > maxBackoff {
			t.Fatalf("backoff(%d) = %s", attempts, d)
		}
	}
}

func TestViewIsWrittenAndMetricsServed(t *testing.T) {
	x := newHarness(t, nil)
	x.post(ObserverPath, event("firing", "fp1", "shop", x.now), map[string]string{"Authorization": "Bearer " + testToken})
	if err := x.n.WriteView(context.Background()); err != nil {
		t.Fatal(err)
	}
	cm, err := x.client.CoreV1().ConfigMaps("aep-acme").Get(context.Background(), DefaultViewConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var v View
	if err = json.Unmarshal([]byte(cm.Data[ViewKey]), &v); err != nil || v.Organization != "acme" || len(v.Alerts) != 1 || v.Destinations[0].Pending != 1 {
		t.Fatalf("%v %+v", err, v)
	}
	if strings.Contains(cm.Data[ViewKey], "pd-routing-key") || strings.Contains(cm.Data[ViewKey], testToken) {
		t.Fatal("credential in the read model")
	}
	rec := httptest.NewRecorder()
	x.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, want := range []string{`aep_alert_notifier_ingested_total{source="observer",result="accepted"} 1`, `aep_alert_notifier_backlog{destination="pd"} 1`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("metrics lack %s:\n%s", want, rec.Body.String())
		}
	}
}
