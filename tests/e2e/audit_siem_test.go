//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/tym83/aep/internal/audit"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// auditConfig tunes the per-organization SIEM delivery journey. The journey
// runs whenever a management kubeconfig is configured; disabled turns it off.
type auditConfig struct {
	Disabled bool
	// Organization receives the destinations; default the first configured one.
	Organization string
	// Namespace of the shared forwarder; default aep-system.
	ForwarderNamespace string
	// Image of the test receivers; it needs python3 with the ssl module.
	ReceiverImage string
	// Namespace created for the receivers; default aep-e2e-siem-<run>.
	Namespace string
}

var (
	secretsGVR     = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	configMapsGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	namespacesGVR  = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	servicesGVR    = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
)

// auditArrival is the delivery target of the audit design: an event reaches
// every healthy SIEM destination within five minutes.
const auditArrival = 5 * time.Minute

// The receivers keep what they receive in memory and serve it on a plain
// HTTP query port inside the cluster; they never answer with an error.
const siemReceiver = `
import json, ssl, socket, threading, sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
mode = sys.argv[1]
lock = threading.Lock()
records = []
def tls():
    c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    c.load_cert_chain('/tls/tls.crt', '/tls/tls.key')
    return c
def syslog_conn(conn):
    buf = b''
    try:
        while True:
            chunk = conn.recv(65536)
            if not chunk:
                return
            buf += chunk
            while b' ' in buf:
                size, rest = buf.split(b' ', 1)
                n = int(size)
                if len(rest) < n:
                    break
                with lock:
                    records.append(rest[:n].decode('utf-8', 'replace'))
                buf = rest[n:]
    except Exception:
        pass
    finally:
        conn.close()
def syslog_server():
    ctx = tls()
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(('0.0.0.0', 6514))
    s.listen(16)
    while True:
        c, _ = s.accept()
        try:
            c = ctx.wrap_socket(c, server_side=True)
        except Exception:
            c.close()
            continue
        threading.Thread(target=syslog_conn, args=(c,), daemon=True).start()
class Bulk(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get('Content-Length', 0))).decode()
        lines = [l for l in body.split('\n') if l.strip()]
        items = []
        with lock:
            for i in range(0, len(lines) - 1, 2):
                action = json.loads(lines[i])
                op = next(iter(action))
                records.append({'id': action[op].get('_id'), 'index': action[op].get('_index'), 'doc': json.loads(lines[i + 1])})
                items.append({op: {'status': 201}})
        out = json.dumps({'errors': False, 'items': items}).encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(out)))
        self.end_headers()
        self.wfile.write(out)
class Query(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass
    def do_GET(self):
        with lock:
            out = json.dumps(records).encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(out)))
        self.end_headers()
        self.wfile.write(out)
if mode == 'syslog':
    threading.Thread(target=syslog_server, daemon=True).start()
else:
    srv = ThreadingHTTPServer(('0.0.0.0', 9200), Bulk)
    srv.socket = tls().wrap_socket(srv.socket, server_side=True)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
ThreadingHTTPServer(('0.0.0.0', 8080), Query).serve_forever()
`

type siemJourney struct {
	s            *suite
	d            dynamic.Interface
	org, fwd, ns string
	run          string
	kube         kubernetes.Interface
}

func TestAuditSIEM(t *testing.T) {
	if *configPath == "" {
		t.Skip("no config supplied; audit SIEM journey disabled")
	}
	t.Setenv("AEP_E2E_SHOW_ERRORS", "")
	c, err := loadConfig(*configPath)
	if err != nil {
		t.Fatal("cannot load acceptance config (details redacted)")
	}
	ac := auditConfig{}
	if c.Audit != nil {
		ac = *c.Audit
	}
	if ac.Disabled {
		t.Skip("audit.disabled; audit SIEM journey disabled")
	}
	if c.ManagementKubeconfig == "" {
		t.Skip("managementKubeconfig not configured; audit SIEM journey disabled")
	}
	s := newSuite(t, c)
	j := &siemJourney{s: s, d: (&repoJourneys{}).management(s), org: ac.Organization, fwd: ac.ForwarderNamespace, ns: ac.Namespace, run: s.name("siem")}
	if j.org == "" {
		j.org = c.Organizations[0].Name
	}
	if j.fwd == "" {
		j.fwd = "aep-system"
	}
	if j.ns == "" {
		j.ns = "aep-e2e-" + j.run
	}
	image := ac.ReceiverImage
	if image == "" {
		image = "docker.io/library/python:3.12-alpine"
	}
	ctx := context.Background()
	org, err := j.d.Resource(organizationGVR).Get(ctx, j.org, metav1.GetOptions{})
	if err != nil {
		t.Fatal("audit organization cannot be read (details redacted)")
	}
	original, hadAudit, _ := unstructured.NestedFieldCopy(org.Object, "spec", "audit")

	// Receivers in their own namespace, removed on cleanup.
	ca, caKey, caPEM := siemCA(t)
	j.create(namespacesGVR, "", map[string]any{"metadata": map[string]any{"name": j.ns, "labels": map[string]any{"aep.aenix.io/e2e": "audit-siem", "pod-security.kubernetes.io/enforce": "restricted"}}})
	t.Cleanup(func() { j.remove(namespacesGVR, "", j.ns) })
	syslogHost := "siem-syslog." + j.ns + ".svc"
	bulkHost := "siem-bulk." + j.ns + ".svc"
	j.create(configMapsGVR, j.ns, map[string]any{"metadata": map[string]any{"name": "siem-receiver"}, "data": map[string]any{"receiver.py": siemReceiver}})
	for _, r := range []struct{ name, mode, host string }{{"siem-syslog", "syslog", syslogHost}, {"siem-bulk", "bulk", bulkHost}} {
		cert, key := siemServerCert(t, ca, caKey, r.host)
		j.create(secretsGVR, j.ns, map[string]any{"metadata": map[string]any{"name": r.name + "-tls"}, "type": "kubernetes.io/tls", "stringData": map[string]any{"tls.crt": cert, "tls.key": key}})
		j.receiver(r.name, r.mode, image)
	}

	// Destination Secrets in the forwarder namespace, bound to the organization.
	label := map[string]any{audit.OrganizationLabel: j.org, "aep.aenix.io/e2e": j.run}
	caSecret, credSecret := "aep-e2e-"+j.run+"-ca", "aep-e2e-"+j.run+"-bulk"
	j.create(secretsGVR, j.fwd, map[string]any{"metadata": map[string]any{"name": caSecret, "labels": label}, "stringData": map[string]any{"ca.crt": caPEM}})
	t.Cleanup(func() { j.remove(secretsGVR, j.fwd, caSecret) })
	j.create(secretsGVR, j.fwd, map[string]any{"metadata": map[string]any{"name": credSecret, "labels": label}, "stringData": map[string]any{"username": "aep-e2e", "password": j.run}})
	t.Cleanup(func() { j.remove(secretsGVR, j.fwd, credSecret) })

	j.waitReady("siem-syslog")
	j.waitReady("siem-bulk")

	spec := map[string]any{
		"sources": []any{"management"},
		"destinations": []any{
			map[string]any{"name": "cef", "type": "syslog", "format": "cef", "endpoint": syslogHost + ":6514", "caBundleSecretRef": map[string]any{"name": caSecret}},
			map[string]any{"name": "ecs", "type": "elastic", "endpoint": "https://" + bulkHost + ":9200", "credentialsSecretRef": map[string]any{"name": credSecret}, "caBundleSecretRef": map[string]any{"name": caSecret}, "elastic": map[string]any{"dataStream": "logs-aep.audit-e2e"}},
		},
	}
	j.patchOrganization(map[string]any{"spec": map[string]any{"audit": spec}})
	t.Cleanup(func() {
		restore := any(nil)
		if hadAudit {
			restore = original
		}
		j.patchOrganization(map[string]any{"metadata": map[string]any{"annotations": map[string]any{"aep.aenix.io/e2e-audit-probe": nil}}, "spec": map[string]any{"audit": restore}})
	})
	j.waitCondition("AuditDestinationsReady")

	// Audited actions: each annotation change is a new Organization revision
	// that the management watch seals as organization.changed.
	first := j.probes(3)
	deadline := time.Now().Add(auditArrival)
	j.until(deadline, "CEF records arrive over syslog", func() bool { return j.allCEF(first) })
	j.until(deadline, "ECS documents arrive in the bulk receiver", func() bool { return j.allECS(first) })
	j.checkShapes(first)

	// Stop the syslog receiver: the bulk destination must keep advancing
	// without duplicates, and the syslog backlog must survive. The forwarder
	// only notices the outage when it has records to send, so the audited
	// actions come first.
	j.scale("siem-syslog", 0)
	second := j.probes(3)
	j.until(time.Now().Add(auditArrival), "forwarder reports the stopped destination failing", func() bool {
		st := j.status()
		for _, d := range st.Destinations {
			if d.Name == "cef" {
				return d.ConsecutiveFailures > 0 || d.Backlog > 0
			}
		}
		return false
	})
	j.until(time.Now().Add(auditArrival), "ECS documents keep arriving while syslog is down", func() bool { return j.allECS(second) })
	j.noDuplicates()
	if st := j.status(); st.Queue.Events == 0 {
		t.Fatal("syslog backlog not retained in the organization queue")
	}

	// The durable cursor delivers the backlog once syslog is back.
	j.scale("siem-syslog", 1)
	j.waitReady("siem-syslog")
	j.until(time.Now().Add(auditArrival), "syslog backlog delivered after restart", func() bool { return j.allCEF(second) })
	j.noDuplicates()
}

func (j *siemJourney) create(gvr schema.GroupVersionResource, ns string, obj map[string]any) {
	j.s.t.Helper()
	u := &unstructured.Unstructured{Object: obj}
	kind := map[string]string{"secrets": "Secret", "configmaps": "ConfigMap", "namespaces": "Namespace", "services": "Service", "deployments": "Deployment"}[gvr.Resource]
	u.SetKind(kind)
	if gvr.Group == "" {
		u.SetAPIVersion(gvr.Version)
	} else {
		u.SetAPIVersion(gvr.Group + "/" + gvr.Version)
	}
	var ri dynamic.ResourceInterface = j.d.Resource(gvr)
	if ns != "" {
		ri = j.d.Resource(gvr).Namespace(ns)
	}
	if _, err := ri.Create(context.Background(), u, metav1.CreateOptions{}); err != nil {
		j.s.t.Fatalf("create %s %s: %s", kind, u.GetName(), cleanupErrorClass(err))
	}
}

func (j *siemJourney) remove(gvr schema.GroupVersionResource, ns, name string) {
	var ri dynamic.ResourceInterface = j.d.Resource(gvr)
	if ns != "" {
		ri = j.d.Resource(gvr).Namespace(ns)
	}
	if err := ri.Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		j.s.t.Errorf("cleanup %s %s: %s", gvr.Resource, name, cleanupErrorClass(err))
	}
}

func (j *siemJourney) receiver(name, mode, image string) {
	labels := map[string]any{"app.kubernetes.io/name": name}
	ports := []any{map[string]any{"name": "query", "port": 8080}}
	if mode == "syslog" {
		ports = append(ports, map[string]any{"name": "syslog", "port": 6514})
	} else {
		ports = append(ports, map[string]any{"name": "bulk", "port": 9200})
	}
	j.create(servicesGVR, j.ns, map[string]any{"metadata": map[string]any{"name": name}, "spec": map[string]any{"selector": labels, "ports": ports}})
	j.create(deploymentsGVR, j.ns, map[string]any{
		"metadata": map[string]any{"name": name},
		"spec": map[string]any{
			"replicas": 1,
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"securityContext":    map[string]any{"runAsNonRoot": true, "runAsUser": 65534, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
					"enableServiceLinks": false,
					"containers": []any{map[string]any{
						"name":            "receiver",
						"image":           image,
						"command":         []any{"python3", "-B", "-u", "/app/receiver.py", mode},
						"readinessProbe":  map[string]any{"tcpSocket": map[string]any{"port": 8080}, "periodSeconds": 2},
						"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []any{"ALL"}}},
						"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]any{"memory": "128Mi"}},
						"volumeMounts":    []any{map[string]any{"name": "app", "mountPath": "/app"}, map[string]any{"name": "tls", "mountPath": "/tls"}},
					}},
					"volumes": []any{
						map[string]any{"name": "app", "configMap": map[string]any{"name": "siem-receiver"}},
						map[string]any{"name": "tls", "secret": map[string]any{"secretName": name + "-tls"}},
					},
				},
			},
		},
	})
}

func (j *siemJourney) waitReady(name string) {
	j.until(time.Now().Add(auditArrival), name+" receiver ready", func() bool {
		u, err := j.d.Resource(deploymentsGVR).Namespace(j.ns).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		want, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
		got, _, _ := unstructured.NestedInt64(u.Object, "status", "readyReplicas")
		return got == want && want > 0
	})
}

func (j *siemJourney) scale(name string, replicas int) {
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"replicas": replicas}})
	if _, err := j.d.Resource(deploymentsGVR).Namespace(j.ns).Patch(context.Background(), name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		j.s.t.Fatalf("scale %s: %s", name, cleanupErrorClass(err))
	}
	if replicas == 0 {
		j.until(time.Now().Add(auditArrival), name+" stopped", func() bool {
			pods, err := j.d.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(j.ns).List(context.Background(), metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=" + name})
			return err == nil && len(pods.Items) == 0
		})
	}
}

func (j *siemJourney) patchOrganization(patch map[string]any) {
	b, _ := json.Marshal(patch)
	if _, err := j.d.Resource(organizationGVR).Patch(context.Background(), j.org, types.MergePatchType, b, metav1.PatchOptions{}); err != nil {
		j.s.t.Fatalf("patch organization: %s", cleanupErrorClass(err))
	}
}

func (j *siemJourney) waitCondition(typ string) {
	j.until(time.Now().Add(auditArrival), "Organization "+typ+"=True", func() bool {
		o, err := j.d.Resource(organizationGVR).Get(context.Background(), j.org, metav1.GetOptions{})
		if err != nil {
			return false
		}
		rows, _ := field(o.Object, "status.conditions").([]any)
		for _, row := range rows {
			r, _ := row.(map[string]any)
			if str(r, "type") == typ {
				g, _ := r["observedGeneration"].(int64)
				return str(r, "status") == "True" && g == o.GetGeneration()
			}
		}
		return false
	})
}

// probes changes the Organization n times and returns the revisions the
// management watch seals.
func (j *siemJourney) probes(n int) []string {
	var revisions []string
	for i := 0; i < n; i++ {
		b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{"aep.aenix.io/e2e-audit-probe": fmt.Sprintf("%s-%d-%d", j.run, time.Now().UnixNano(), i)}}})
		u, err := j.d.Resource(organizationGVR).Patch(context.Background(), j.org, types.MergePatchType, b, metav1.PatchOptions{})
		if err != nil {
			j.s.t.Fatalf("probe: %s", cleanupErrorClass(err))
		}
		revisions = append(revisions, u.GetResourceVersion())
		time.Sleep(2 * time.Second)
	}
	return revisions
}

func (j *siemJourney) until(deadline time.Time, label string, check func() bool) {
	j.s.t.Helper()
	for !check() {
		if time.Now().After(deadline) {
			j.s.t.Fatalf("timeout: %s", label)
		}
		time.Sleep(3 * time.Second)
	}
}

// query reads a receiver through the API server's service proxy, so the
// runner needs no route to the receiver namespace.
func (j *siemJourney) query(service string, out any) bool {
	if j.kube == nil {
		cfg, err := clientcmd.BuildConfigFromFlags("", j.s.c.ManagementKubeconfig)
		if err != nil {
			j.s.t.Fatal("management kubeconfig cannot be loaded (details redacted)")
		}
		cfg.Timeout = 30 * time.Second
		if j.kube, err = kubernetes.NewForConfig(cfg); err != nil {
			j.s.t.Fatal("management API client cannot be configured")
		}
	}
	b, err := j.kube.CoreV1().Services(j.ns).ProxyGet("http", service, "8080", "/", nil).DoRaw(context.Background())
	return err == nil && json.Unmarshal(b, out) == nil
}

type bulkRecord struct {
	ID, Index string
	Doc       map[string]any
}

func (j *siemJourney) bulk() []bulkRecord {
	var out []bulkRecord
	j.query("siem-bulk", &out)
	return out
}

func (j *siemJourney) syslog() []string {
	var out []string
	j.query("siem-syslog", &out)
	return out
}

// sealed returns the record preserved in event.original.
func sealed(doc map[string]any) (audit.Event, bool) {
	var e audit.Event
	raw := str(doc, "event.original")
	return e, raw != "" && json.Unmarshal([]byte(raw), &e) == nil
}

func (j *siemJourney) ecsFor(rev string) (bulkRecord, audit.Event, bool) {
	for _, r := range j.bulk() {
		if e, ok := sealed(r.Doc); ok && e.Organization == j.org && e.Action == "organization.changed" && fmt.Sprint(e.Details["resourceVersion"]) == rev {
			return r, e, true
		}
	}
	return bulkRecord{}, audit.Event{}, false
}

func (j *siemJourney) allECS(revs []string) bool {
	for _, rev := range revs {
		if _, _, ok := j.ecsFor(rev); !ok {
			return false
		}
	}
	return true
}

func cefFor(records []string, rev string) string {
	for _, r := range records {
		if i := strings.Index(r, "CEF:0|"); i >= 0 && strings.Contains(r, `"resourceVersion":"`+rev+`"`) {
			return r
		}
	}
	return ""
}

func (j *siemJourney) allCEF(revs []string) bool {
	records := j.syslog()
	for _, rev := range revs {
		if cefFor(records, rev) == "" {
			return false
		}
	}
	return true
}

func (j *siemJourney) checkShapes(revs []string) {
	t := j.s.t
	records := j.syslog()
	for _, rev := range revs {
		r, e, _ := j.ecsFor(rev)
		if err := checkECS(r.Doc, j.org); err != nil {
			t.Fatalf("ECS shape: %v", err)
		}
		if r.ID != e.Hash || r.Index != "logs-aep.audit-e2e" {
			t.Fatal("bulk document ID is not the event hash or data stream differs")
		}
		if err := checkCEF(cefFor(records, rev), e, j.org); err != nil {
			t.Fatalf("CEF shape: %v", err)
		}
	}
}

// checkECS verifies the ECS fields and that event.original is the sealed
// record: its hash recomputes.
func checkECS(doc map[string]any, org string) error {
	e, ok := sealed(doc)
	if !ok {
		return fmt.Errorf("event.original missing")
	}
	h := e.Hash
	e.Hash = ""
	if audit.Digest(e) != h {
		return fmt.Errorf("event.original does not recompute to its hash")
	}
	for path, want := range map[string]string{"ecs.version": audit.ECSVersion, "event.id": e.ID, "event.action": e.Action, "event.dataset": "aep.audit", "event.kind": "event", "event.hash": h, "organization.name": org, "@timestamp": e.Time, "aep.prev_hash": e.PrevHash, "observer.vendor": audit.CEFVendor} {
		if got := str(doc, path); got != want {
			return fmt.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	switch str(doc, "event.outcome") {
	case "success", "failure", "unknown":
	default:
		return fmt.Errorf("event.outcome invalid")
	}
	return nil
}

// checkCEF verifies the RFC 5424 envelope and the CEF header and extension.
func checkCEF(record string, e audit.Event, org string) error {
	if !strings.HasPrefix(record, "<") || !strings.Contains(record, ">1 ") || !strings.Contains(record, " - aep-audit - cef - CEF:0|") {
		return fmt.Errorf("not an RFC 5424 CEF record")
	}
	msg := record[strings.Index(record, "CEF:0|"):]
	parts := strings.SplitN(msg, "|", 8)
	if len(parts) != 8 || parts[1] != audit.CEFVendor || parts[2] != audit.CEFProduct || parts[4] != e.Action || parts[6] != fmt.Sprint(audit.CEFSeverity(e)) {
		return fmt.Errorf("CEF header differs")
	}
	for _, kv := range []string{"externalId=" + e.ID, "act=" + e.Action, "cs1Label=organization", "cs1=" + org, "cs4Label=hash", "cs4=" + e.Hash, "cn1=" + fmt.Sprint(e.Sequence)} {
		if !strings.Contains(parts[7], kv) {
			return fmt.Errorf("CEF extension lacks %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	return nil
}

func (j *siemJourney) noDuplicates() {
	seen := map[string]bool{}
	for _, r := range j.bulk() {
		if seen[r.ID] {
			j.s.t.Fatal("bulk receiver got an event twice")
		}
		seen[r.ID] = true
	}
	seen = map[string]bool{}
	for _, r := range j.syslog() {
		i := strings.Index(r, "externalId=")
		if i < 0 {
			continue
		}
		id := strings.SplitN(r[i:], " ", 2)[0]
		if seen[id] {
			j.s.t.Fatal("syslog receiver got an event twice")
		}
		seen[id] = true
	}
}

func (j *siemJourney) status() audit.OrgStatus {
	var st audit.OrgStatus
	cm, err := j.d.Resource(configMapsGVR).Namespace(j.fwd).Get(context.Background(), audit.OrgStatusName(j.org), metav1.GetOptions{})
	if err == nil {
		_ = json.Unmarshal([]byte(str(cm.Object, "data."+audit.StatusKey)), &st)
	}
	return st
}

func siemCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "aep-e2e-siem-ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return cert, key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func siemServerCert(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, host string) (string, string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalECPrivateKey(key)
	var cert, keyPEM bytes.Buffer
	_ = pem.Encode(&cert, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = pem.Encode(&keyPEM, &pem.Block{Type: "EC PRIVATE KEY", Bytes: k})
	return cert.String(), keyPEM.String()
}
