package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingSink records delivered event IDs and can fail on demand.
type recordingSink struct {
	mu   sync.Mutex
	fail bool
	ids  []string
}

func (s *recordingSink) Send(_ context.Context, events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return &DeliveryError{Class: ClassNetwork, Err: errors.New("down")}
	}
	for _, e := range events {
		s.ids = append(s.ids, e.ID)
	}
	return nil
}
func (s *recordingSink) delivered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ids...)
}
func (s *recordingSink) setFail(v bool) { s.mu.Lock(); s.fail = v; s.mu.Unlock() }

func sealed(t *testing.T, s *Spool, org string, n int) []Event {
	t.Helper()
	var in []Event
	for i := 0; i < n; i++ {
		e := event()
		e.Source = ManagementWatchSource
		e.Organization = org
		e.ID = org + "-" + time.Now().Format(time.RFC3339Nano) + "-" + string(rune('a'+i%26))
		in = append(in, e)
	}
	if err := s.Append(in); err != nil {
		t.Fatal(err)
	}
	p := s.Pending()
	return p[len(p)-n:]
}

func TestOrgQueueIndependentCursorsAndOverflow(t *testing.T) {
	dir := t.TempDir()
	q, err := OpenOrgQueue(dir, "acme", "uid-1", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Register([]string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	s := openTest(t)
	events := sealed(t, s, "acme", 3)
	if err = q.Append(events); err != nil {
		t.Fatal(err)
	}
	// A replay of the shared stream is not admitted twice.
	if err = q.Append(events); err != nil {
		t.Fatal(err)
	}
	if got := q.Batch("a", 10); len(got) != 3 {
		t.Fatalf("batch = %d", len(got))
	}
	if err = q.Ack("a", 3); err != nil {
		t.Fatal(err)
	}
	if len(q.Batch("a", 10)) != 0 || len(q.Batch("b", 10)) != 3 {
		t.Fatal("cursors are not independent")
	}
	q.Close()
	q, err = OpenOrgQueue(dir, "acme", "uid-1", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Batch("a", 10)) != 0 || len(q.Batch("b", 10)) != 3 {
		t.Fatal("cursors not durable")
	}
	// Overflow drops the oldest and counts it only for the lagging destination.
	q.max = 1500
	more := sealed(t, s, "acme", 4)
	if err = q.Append(more); err != nil {
		t.Fatal(err)
	}
	_, _, _, droppedA, _ := q.DestinationBacklog("a")
	_, _, _, droppedB, lastDrop := q.DestinationBacklog("b")
	if droppedB == 0 || lastDrop == "" || droppedA >= droppedB {
		t.Fatalf("dropped a=%d b=%d", droppedA, droppedB)
	}
	q.Close()
	if _, err = OpenOrgQueue(dir, "acme", "../x", 1<<20); err == nil {
		t.Fatal("unsafe UID accepted")
	}
}

func TestRouterFailingDestinationDoesNotDuplicateHealthy(t *testing.T) {
	registry := NewSourceRegistry(nil)
	r := NewRouter(t.TempDir(), 1<<20, registry, nil, nil)
	r.MaxBackoff = 50 * time.Millisecond
	healthy, failing, other := &recordingSink{}, &recordingSink{fail: true}, &recordingSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := OrgConfig{Organization: "acme", UID: "u1", Generation: 2, Sources: []string{CategoryManagement}, Destinations: []DestinationConfig{
		{Name: "healthy", Type: TypeOpenSearch, Endpoint: "https://healthy.example"},
		{Name: "failing", Type: TypeOpenSearch, Endpoint: "https://failing.example"},
	}}
	globex := OrgConfig{Organization: "globex", UID: "u2", Sources: []string{CategoryManagement}, Destinations: []DestinationConfig{{Name: "siem", Type: TypeOpenSearch, Endpoint: "https://globex.example"}}}
	r.Configure(ctx, []OrgConfig{cfg, globex}, map[string]OrgStatus{})
	// Replace the built sinks with recorders.
	r.mu.Lock()
	for name, sink := range map[string]*recordingSink{"healthy": healthy, "failing": failing} {
		d := r.orgs["acme"].dests[name]
		d.mu.Lock()
		d.sink = sink
		d.mu.Unlock()
	}
	d := r.orgs["globex"].dests["siem"]
	d.mu.Lock()
	d.sink = other
	d.mu.Unlock()
	r.mu.Unlock()

	s := openTest(t)
	acme := sealed(t, s, "acme", 3)
	globexEvents := sealed(t, s, "globex", 2)
	foreign := sealed(t, s, "initech", 1)
	all := append(append(append([]Event{}, acme...), globexEvents...), foreign...)
	if err := r.Send(ctx, all); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(healthy.delivered()) == 3 && len(other.delivered()) == 2 })
	// More events while the failing destination is down.
	more := sealed(t, s, "acme", 2)
	if err := r.Send(ctx, more); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(healthy.delivered()) == 5 })
	failing.setFail(false)
	waitFor(t, func() bool { return len(failing.delivered()) == 5 })
	time.Sleep(200 * time.Millisecond)
	if got := healthy.delivered(); len(got) != 5 {
		t.Fatalf("healthy destination received duplicates: %v", got)
	}
	seen := map[string]bool{}
	for _, id := range append(healthy.delivered(), failing.delivered()...) {
		if strings.HasPrefix(id, "initech") || strings.HasPrefix(id, "globex") {
			t.Fatalf("foreign event %s routed to acme", id)
		}
		seen[id] = true
	}
	for _, st := range r.Status() {
		if st.Organization != "acme" {
			continue
		}
		if st.ConfigGeneration != 2 {
			t.Fatalf("generation %d", st.ConfigGeneration)
		}
		for _, d := range st.Destinations {
			if d.Name == "failing" && (d.Delivered != 5 || d.LastAckAt == "" || d.LastError == nil || d.LastError.Class != ClassNetwork) {
				t.Fatalf("failing status %+v", d)
			}
			if d.Backlog != 0 {
				t.Fatalf("backlog %+v", d)
			}
		}
	}
	var metrics bytes.Buffer
	r.WriteMetrics(&metrics, time.Now())
	if !strings.Contains(metrics.String(), `aep_audit_destination_failures_total{organization="acme",destination="failing",class="network"}`) {
		t.Fatalf("metrics: %s", metrics.String())
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type fakeSecrets map[string]struct {
	data   map[string][]byte
	labels map[string]string
}

func (f fakeSecrets) Secret(_ context.Context, name string) (map[string][]byte, map[string]string, error) {
	s, ok := f[name]
	if !ok {
		return nil, nil, errors.New("not found")
	}
	return s.data, s.labels, nil
}

func TestRouterRefusesSecretOfAnotherOrganization(t *testing.T) {
	secrets := fakeSecrets{"hec": {data: map[string][]byte{"token": []byte("t")}, labels: map[string]string{OrganizationLabel: "globex"}}}
	r := NewRouter(t.TempDir(), 1<<20, NewSourceRegistry(nil), secrets, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Configure(ctx, []OrgConfig{{Organization: "acme", UID: "u", Sources: []string{CategoryManagement}, Destinations: []DestinationConfig{{Name: "s", Type: TypeSplunkHEC, Endpoint: "https://hec.example", CredentialsSecret: "hec"}}}}, map[string]OrgStatus{})
	st := r.Status()[0]
	if st.Destinations[0].Ready || st.Destinations[0].LastError == nil || st.Destinations[0].LastError.Class != ClassConfig {
		t.Fatalf("foreign Secret accepted: %+v", st.Destinations[0])
	}
	secrets["hec"] = struct {
		data   map[string][]byte
		labels map[string]string
	}{map[string][]byte{"token": []byte("t")}, map[string]string{OrganizationLabel: "acme"}}
	r.Refresh(ctx)
	if st = r.Status()[0]; !st.Destinations[0].Ready || st.Destinations[0].LastError != nil {
		t.Fatalf("rotation not applied: %+v", st.Destinations[0])
	}
	r.Configure(ctx, []OrgConfig{{Organization: "bad", UID: "u", Destinations: nil}}, map[string]OrgStatus{})
	if st = r.Status()[0]; st.Organization != "bad" || st.ConfigError == "" {
		t.Fatalf("invalid configuration not reported: %+v", st)
	}
}

func TestReceiverBindsOrganizationFromCredential(t *testing.T) {
	s := openTest(t)
	registry := NewSourceRegistry([]Credential{{Token: strings.Repeat("a", 32), Source: "acme-cluster", Path: "/kubernetes", Organization: "acme"}, {Token: strings.Repeat("b", 32), Source: "platform", Path: "/kubernetes"}})
	index := &OrganizationIndex{}
	index.Set("globex", true)
	r := Receiver{Spool: s, Registry: registry, Organizations: index.Resolve}
	body := func(ns string) string {
		return `{"apiVersion":"audit.k8s.io/v1","kind":"EventList","items":[{"auditID":"` + ns + `","stage":"ResponseComplete","verb":"create","user":{"username":"alice"},"objectRef":{"apiGroup":"aep.aenix.io","resource":"changerequests","namespace":"` + ns + `","name":"x"},"annotations":{"organization":"globex"}}]}`
	}
	for _, c := range []struct{ token, ns, want string }{{"a", "tenant-globex", "acme"}, {"b", "tenant-globex-prod", "globex"}, {"b", "kube-system", ""}} {
		req := httptest.NewRequest("POST", "/kubernetes", strings.NewReader(body(c.ns)))
		req.Header.Set("Authorization", "Bearer "+strings.Repeat(c.token, 32))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 204 {
			t.Fatalf("status %d", w.Code)
		}
		p := s.Pending()
		if got := p[len(p)-1].Organization; got != c.want {
			t.Fatalf("namespace %s with %s credential: organization %q, want %q", c.ns, c.token, got, c.want)
		}
	}
	for _, src := range registry.Status() {
		if src.Name != ManagementWatchSource && (src.LastSeen == "" || src.LastEvent == "") {
			t.Fatalf("no heartbeat for %+v", src)
		}
	}
	if got := registry.ForOrganization("acme", []string{CategoryKubernetes}); len(got) != 2 {
		t.Fatalf("acme sources %+v", got)
	}
	if got := registry.ForOrganization("globex", []string{CategoryKubernetes}); len(got) != 1 || got[0].Name != "platform" {
		t.Fatalf("globex sources %+v", got)
	}
}

func TestCEFEscapingAndMapping(t *testing.T) {
	e := Event{RecordedAt: "2026-12-02T10:00:00.5Z", Version: Version, Stream: "management", Sequence: 7, ID: "id-1", Time: "2026-12-02T10:00:00.123456789Z", Source: "aep-cp", Action: "delete|x", Actor: "bob=admin\\ops\nnext", Organization: "acme", Resource: "changerequests/tenant-acme/cr-1", Details: map[string]any{"auditID": "a1", "responseStatus": map[string]any{"code": float64(403)}, "note": "x\ny"}, PrevHash: "p", Hash: "h"}
	got := CEF(e)
	want := `CEF:0|Aenix|AEP|aep.audit/v1|delete\|x|aep-cp delete\|x|7|rt=1796205600123 art=1796205600500 externalId=id-1 act=delete|x cat=aep-cp suser=bob\=admin\\ops\nnext outcome=failure cs1Label=organization cs1=acme cs2Label=resource cs2=changerequests/tenant-acme/cr-1 cs3Label=stream cs3=management cn1Label=sequence cn1=7 cs4Label=hash cs4=h cs5Label=prevHash cs5=p cs6Label=correlationId cs6=a1 msg=`
	if !strings.HasPrefix(got, want) {
		t.Fatalf("CEF\n got %s\nwant %s", got, want)
	}
	if strings.Contains(got, "\n") {
		t.Fatal("raw line break in CEF")
	}
	e.Details = map[string]any{"big": strings.Repeat("é", 10000)}
	if big := CEF(e); len(big) > CEFMaxMessage || strings.Contains(big, " msg=") {
		t.Fatalf("oversized CEF %d", len(big))
	}
	e.Action, e.Details = "changerequest.applied", nil
	if CEFSeverity(e) != 5 || Outcome(e) != "success" {
		t.Fatal("applied severity/outcome")
	}
	e.Action = "get"
	if CEFSeverity(e) != 2 {
		t.Fatal("read severity")
	}
	m := syslogCEF(Event{Time: "2026-12-02T10:00:00Z", Action: "delete", Version: Version})
	if !strings.HasPrefix(m, "<132>1 2026-12-02T10:00:00.000000Z - aep-audit - cef - CEF:0|") {
		t.Fatalf("syslog CEF %s", m)
	}
}

func TestECSKeepsSealedEvent(t *testing.T) {
	s := openTest(t)
	e := event()
	e.Organization = "acme"
	e.Action = "changerequest.decided"
	if err := s.Append([]Event{e}); err != nil {
		t.Fatal(err)
	}
	sealedEvent := s.Pending()[0]
	doc := ECS(sealedEvent)
	ev := doc["event"].(map[string]any)
	if doc["@timestamp"] != sealedEvent.Time || ev["id"] != sealedEvent.ID || ev["action"] != "changerequest.decided" || doc["user"].(map[string]any)["name"] != "alice" || doc["organization"].(map[string]any)["name"] != "acme" {
		t.Fatalf("ECS %+v", doc)
	}
	if _, err := Verify(strings.NewReader(ev["original"].(string)+"\n"), "", sealedEvent.Hash); err != nil {
		t.Fatalf("event.original does not verify: %v", err)
	}
}

func TestElasticCreateConflictIsDelivered(t *testing.T) {
	var lines []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_bulk" || r.URL.Query().Get("pipeline") != "aep-audit-ecs" || r.Header.Get("Authorization") != "ApiKey k" {
			t.Errorf("request %s %s", r.URL, r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		lines = strings.Split(strings.TrimSpace(string(b)), "\n")
		w.Write([]byte(`{"errors":true,"items":[{"create":{"status":201}},{"create":{"status":409,"error":{"type":"version_conflict_engine_exception"}}}]}`))
	}))
	defer srv.Close()
	url := strings.Replace(srv.URL, "http://127.0.0.1", "http://127.0.0.1", 1)
	s := Elastic{URL: url, DataStream: "logs-aep.audit-acme", Pipeline: "aep-audit-ecs", APIKey: "k"}
	if err := s.Send(context.Background(), []Event{{ID: "1", Hash: "h1"}, {ID: "2", Hash: "h2"}}); err != nil {
		t.Fatal(err)
	}
	var action map[string]map[string]string
	_ = json.Unmarshal([]byte(lines[0]), &action)
	if action["create"]["_index"] != "logs-aep.audit-acme" || action["create"]["_id"] != "h1" {
		t.Fatalf("action %s", lines[0])
	}
}

func TestSplunkHECWithAck(t *testing.T) {
	polls := 0
	var envelope map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Splunk tok" || r.Header.Get("X-Splunk-Request-Channel") == "" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/services/collector/event":
			_ = json.NewDecoder(r.Body).Decode(&envelope)
			w.Write([]byte(`{"text":"Success","code":0,"ackId":4}`))
		case "/services/collector/ack":
			polls++
			w.Write([]byte(`{"acks":{"4":` + map[bool]string{true: "true", false: "false"}[polls > 1] + `}}`))
		}
	}))
	defer srv.Close()
	s := SplunkHEC{URL: srv.URL, Token: "tok", Index: "aep", Ack: true, Channel: "c"}
	if err := s.Send(context.Background(), []Event{{ID: "1", Stream: "management", Time: "2026-12-02T10:00:00Z", Organization: "acme"}}); err != nil {
		t.Fatal(err)
	}
	if polls != 2 || envelope["sourcetype"] != "aep:audit" || envelope["index"] != "aep" || envelope["time"].(float64) != 1796205600 || envelope["event"].(map[string]any)["id"] != "1" {
		t.Fatalf("polls %d envelope %v", polls, envelope)
	}
	s.Token = "bad"
	err := s.Send(context.Background(), []Event{{ID: "1"}})
	if class, status := Classify(err); class != ClassAuth || status != 401 {
		t.Fatalf("class %s %d", class, status)
	}
}

func TestDestinationValidation(t *testing.T) {
	for _, d := range []DestinationConfig{
		{Name: "a", Type: TypeSplunkHEC, Endpoint: "http://insecure"},
		{Name: "a", Type: TypeSplunkHEC, Endpoint: "https://x"},
		{Name: "a", Type: TypeSyslog, Endpoint: "x"},
		{Name: "a", Type: TypeOpenSearch, Endpoint: "https://x", Format: "cef"},
		{Name: "a", Type: TypeS3, Endpoint: "https://x", CredentialsSecret: "c"},
		{Name: "a", Type: "kafka", Endpoint: "https://x"},
		{Name: "a", Type: TypeOpenSearch, Endpoint: "https://user:pw@x"},
	} {
		if d.Validate() == nil {
			t.Fatalf("accepted %+v", d)
		}
	}
	ok := DestinationConfig{Name: "a", Type: TypeSyslog, Endpoint: "siem.example:6514", Format: "cef"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	el := DestinationConfig{Type: TypeElastic}
	if el.MissingKeys(map[string][]byte{"username": []byte("u"), "password": []byte("p")}) != nil || el.MissingKeys(map[string][]byte{}) == nil {
		t.Fatal("elastic alternatives")
	}
}

func TestOrganizationIndex(t *testing.T) {
	x := &OrganizationIndex{}
	x.Set("acme", true)
	x.Set("acme-nonprod", true)
	for ns, want := range map[string]string{"acme": "acme", "tenant-acme": "acme", "tenant-acme-prod": "acme", "tenant-acme-nonprod": "acme-nonprod", "tenant-other": "", "kube-system": ""} {
		if got := x.Resolve(ns); got != want {
			t.Fatalf("%s: %q want %q", ns, got, want)
		}
	}
}

func TestClassify(t *testing.T) {
	if c, _ := Classify(context.DeadlineExceeded); c != ClassTimeout {
		t.Fatal(c)
	}
	if c, s := Classify(httpError("x", 429)); c != ClassThrottled || s != 429 {
		t.Fatal(c)
	}
	if c, _ := Classify(httpError("x", 400)); c != ClassRejected {
		t.Fatal(c)
	}
}
