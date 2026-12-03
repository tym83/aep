//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tym83/aep/internal/alertnotifier"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// alertingConfig opts into the on-call delivery journey. Without the section
// the journey still runs when -run names TestAlerting, with the defaults:
// the first configured organization and python:3.13-alpine for the mocks.
type alertingConfig struct {
	// Organization whose spec.alerting the journey sets and restores.
	Organization string
	// MockImage runs the recording PagerDuty and JSM mocks (python3 required).
	MockImage string
}

// alertMock records every request and answers like PagerDuty Events v2 and
// JSM Ops alerts. The first trigger gets 429 with Retry-After, the second a
// 500; the first JSM create gets a 503. GET /requests returns the record.
const alertMock = `import json, sys, threading, uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
lock = threading.Lock()
log = []
faults = {"pd": [429, 500], "jsm": [503]}
requests = {}
class H(BaseHTTPRequestHandler):
    def reply(self, code, body, headers=None):
        raw = json.dumps(body).encode()
        self.send_response(code)
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)
    def record(self, body, code):
        with lock:
            log.append({"method": self.command, "path": self.path, "body": body, "status": code, "auth": bool(self.headers.get("Authorization") or (body or {}).get("routing_key"))})
    def do_GET(self):
        if self.path == "/requests":
            with lock:
                return self.reply(200, log)
        if self.path.startswith("/jsm/v2/alerts/requests/"):
            rid = self.path.rsplit("/", 1)[1]
            alert = requests.get(rid)
            self.record(None, 200 if alert else 404)
            if not alert:
                return self.reply(404, {"message": "unknown request"})
            return self.reply(200, {"data": {"success": True, "isSuccess": True, "status": "Created alert", "alertId": alert}})
        self.reply(404, {})
    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        try:
            body = json.loads(self.rfile.read(n) or b"{}")
        except ValueError:
            body = {}
        if self.path == "/pd/v2/enqueue":
            with lock:
                code = faults["pd"].pop(0) if body.get("event_action") == "trigger" and faults["pd"] else 202
            self.record(body, code)
            if code == 429:
                return self.reply(429, {"status": "throttled"}, {"Retry-After": "1"})
            if code != 202:
                return self.reply(code, {"status": "error"})
            return self.reply(202, {"status": "success", "message": "Event processed", "dedup_key": body.get("dedup_key")})
        if self.path.startswith("/jsm/v2/alerts"):
            with lock:
                code = faults["jsm"].pop(0) if self.path == "/jsm/v2/alerts" and faults["jsm"] else 202
            self.record(body, code)
            if code != 202:
                return self.reply(code, {"message": "unavailable"})
            rid = uuid.uuid4().hex
            if self.path == "/jsm/v2/alerts":
                requests[rid] = "alert-" + (body.get("alias") or "")[-12:]
            else:
                requests[rid] = self.path.split("/")[4]
            return self.reply(202, {"result": "Request will be processed", "requestId": rid})
        self.reply(404, {})
    def log_message(self, *args):
        pass
ThreadingHTTPServer(("", 8080), H).serve_forever()
`

type mockRequest struct {
	Method, Path string
	Body         map[string]any
	Status       int
}

func alertingSelected() bool {
	f := flag.Lookup("test.run")
	return f != nil && strings.Contains(f.Value.String(), "TestAlerting")
}

func TestAlerting(t *testing.T) {
	if *configPath == "" {
		t.Skip("no config supplied; alerting journey disabled")
	}
	t.Setenv("AEP_E2E_SHOW_ERRORS", "")
	c, err := loadConfig(*configPath)
	if err != nil {
		t.Fatal("cannot load acceptance config (details redacted)")
	}
	if c.Alerting == nil {
		if !alertingSelected() {
			t.Skip("alerting not configured and not selected with -run; alerting journey disabled")
		}
		c.Alerting = &alertingConfig{}
	}
	if c.ManagementKubeconfig == "" || len(c.Organizations) == 0 {
		t.Fatal("managementKubeconfig and organizations required for the alerting journey")
	}
	org := c.Alerting.Organization
	if org == "" {
		org = c.Organizations[0].Name
	}
	image := c.Alerting.MockImage
	if image == "" {
		image = "python:3.13-alpine"
	}
	s := newSuite(t, c)
	d := (&repoJourneys{}).management(s)
	ctx := context.Background()
	gvr := func(group, version, resource string) schema.GroupVersionResource {
		return schema.GroupVersionResource{Group: group, Version: version, Resource: resource}
	}
	nsGVR, secretGVR, cmGVR := gvr("", "v1", "namespaces"), gvr("", "v1", "secrets"), gvr("", "v1", "configmaps")
	get := func(r schema.GroupVersionResource, ns, name string) map[string]any {
		o, err := d.Resource(r).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			t.Logf("management API read failed: %s", cleanupErrorClass(err))
			return nil
		}
		return o.Object
	}
	create := func(r schema.GroupVersionResource, ns string, obj map[string]any) {
		t.Helper()
		if _, err := d.Resource(r).Namespace(ns).Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create %s: %s", r.Resource, cleanupErrorClass(err))
		}
	}

	o := get(organizationGVR, "", org)
	if o == nil {
		t.Fatal("organization not found")
	}
	original, hadAlerting := field(o, "spec").(map[string]any)["alerting"]
	labels := map[string]any{"aep.aenix.io/e2e-run": s.run}
	mockNS := "aep-e2e-alerts-" + s.run
	notifierNS := "aep-" + org
	pdSecret, jsmSecret := "e2e-pagerduty-"+s.run, "e2e-jsm-"+s.run

	// Cleanup restores the organization first so the notifier stops before
	// its destinations and mocks disappear.
	t.Cleanup(func() {
		var patch map[string]any
		if hadAlerting {
			patch = map[string]any{"spec": map[string]any{"alerting": original}}
		} else {
			patch = map[string]any{"spec": map[string]any{"alerting": nil}}
		}
		raw, _ := json.Marshal(patch)
		if _, err := d.Resource(organizationGVR).Patch(ctx, org, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
			t.Errorf("restore organization: %s", cleanupErrorClass(err))
		}
		for _, name := range []string{pdSecret, jsmSecret} {
			if err := d.Resource(secretGVR).Namespace(notifierNS).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete secret: %s", cleanupErrorClass(err))
			}
		}
		if err := d.Resource(nsGVR).Delete(ctx, mockNS, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete mock namespace: %s", cleanupErrorClass(err))
		}
	})

	// Recording vendor mocks in the journey's own namespace.
	create(nsGVR, "", map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": mockNS, "labels": labels}})
	create(cmGVR, mockNS, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "vendor-mock", "labels": labels}, "data": map[string]any{"mock.py": alertMock}})
	podLabels := map[string]any{"app": "vendor-mock"}
	create(gvr("apps", "v1", "deployments"), mockNS, map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "vendor-mock", "labels": labels},
		"spec": map[string]any{"replicas": int64(1), "selector": map[string]any{"matchLabels": podLabels}, "template": map[string]any{"metadata": map[string]any{"labels": podLabels},
			"spec": map[string]any{"automountServiceAccountToken": false, "securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": int64(65534), "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
				"containers": []any{map[string]any{"name": "mock", "image": image, "command": []any{"python3", "-u", "/mock/mock.py"}, "ports": []any{map[string]any{"containerPort": int64(8080)}},
					"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []any{"ALL"}}},
					"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "32Mi"}, "limits": map[string]any{"memory": "128Mi"}},
					"readinessProbe":  map[string]any{"tcpSocket": map[string]any{"port": int64(8080)}},
					"volumeMounts":    []any{map[string]any{"name": "mock", "mountPath": "/mock"}}}},
				"volumes": []any{map[string]any{"name": "mock", "configMap": map[string]any{"name": "vendor-mock"}}}}}}})
	create(gvr("", "v1", "services"), mockNS, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "vendor-mock", "labels": labels},
		"spec": map[string]any{"selector": podLabels, "ports": []any{map[string]any{"port": int64(8080), "targetPort": int64(8080)}}}})
	mockURL := "http://vendor-mock." + mockNS + ".svc:8080"
	s.wait("vendor mock ready", func() bool {
		dep := get(gvr("apps", "v1", "deployments"), mockNS, "vendor-mock")
		n, _ := field(dep, "status.readyReplicas").(int64)
		return n == 1
	})

	// Configure on-call delivery: both vendors and RCA. No SRE agent needs to
	// run; vendor delivery must not depend on RCA.
	alerting := map[string]any{
		"destinations": []any{
			map[string]any{"name": "pagerduty", "type": "pagerduty", "endpoint": mockURL + "/pd", "credentialsSecretRef": map[string]any{"name": pdSecret}},
			map[string]any{"name": "jsm", "type": "jsm", "endpoint": mockURL + "/jsm", "credentialsSecretRef": map[string]any{"name": jsmSecret}},
		},
		"rca": map[string]any{"enabled": true},
	}
	raw, _ := json.Marshal(map[string]any{"spec": map[string]any{"alerting": alerting}})
	if _, err = d.Resource(organizationGVR).Patch(ctx, org, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
		t.Fatalf("set spec.alerting: %s", cleanupErrorClass(err))
	}
	s.wait("notifier namespace", func() bool { return get(nsGVR, "", notifierNS) != nil })
	secret := func(name, key string) map[string]any {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		return map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": name, "labels": labels}, "stringData": map[string]any{key: hex.EncodeToString(b)}}
	}
	create(secretGVR, notifierNS, secret(pdSecret, alertnotifier.PagerDutyKey))
	create(secretGVR, notifierNS, secret(jsmSecret, alertnotifier.JSMKey))
	condition := func(kind string) (string, string) {
		rows, _ := field(get(organizationGVR, "", org), "status.conditions").([]any)
		for _, row := range rows {
			r, _ := row.(map[string]any)
			if str(r, "type") == kind {
				return str(r, "status"), str(r, "reason")
			}
		}
		return "", ""
	}
	s.wait("Organization AlertingReady=True", func() bool { status, _ := condition("AlertingReady"); return status == "True" })
	s.wait("alert notifier HelmRelease Ready", func() bool {
		return ready(get(gvr("helm.toolkit.fluxcd.io", "v2", "helmreleases"), notifierNS, "alert-notifier"))
	})

	// The generated ingest token; never logged.
	ingest := get(secretGVR, notifierNS, "alert-notifier-ingest")
	encoded := str(ingest, "data."+alertnotifier.IngestTokenKey)
	tokenBytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(tokenBytes) < 32 {
		t.Fatal("ingest token missing (details redacted)")
	}
	ingestToken := string(tokenBytes)
	notifierURL := "http://alert-notifier." + notifierNS + ".svc:8080"
	client := &http.Client{Timeout: 15 * time.Second}
	post := func(status, occurrence string) map[string]any {
		t.Helper()
		event := map[string]any{"apiVersion": alertnotifier.EventAPIVersion, "organization": org, "status": status, "fingerprint": "e2e-" + s.run, "occurrenceId": occurrence,
			"tier": "nonprod", "project": "e2e", "component": "checkout", "environment": "development", "rule": "error-rate", "severity": "critical",
			"summary": "e2e alert " + s.run, "startsAt": time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)}
		if status == alertnotifier.StatusResolved {
			event["endsAt"] = time.Now().UTC().Format(time.RFC3339)
		}
		body, _ := json.Marshal(event)
		var out map[string]any
		s.wait("ingest "+status, func() bool {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, notifierURL+alertnotifier.ObserverPath, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+ingestToken)
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			if resp.StatusCode/100 != 2 {
				t.Logf("ingest %s: HTTP %d", status, resp.StatusCode)
				return false
			}
			out = map[string]any{}
			return json.Unmarshal(b, &out) == nil
		})
		return out
	}
	recorded := func() []mockRequest {
		resp, err := client.Get(mockURL + "/requests")
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		var out []mockRequest
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	count := func(reqs []mockRequest, match func(mockRequest) bool) int {
		n := 0
		for _, r := range reqs {
			if match(r) {
				n++
			}
		}
		return n
	}
	pd := func(action string, status int) func(mockRequest) bool {
		return func(r mockRequest) bool {
			return r.Path == "/pd/v2/enqueue" && r.Body["event_action"] == action && (status == 0 || r.Status == status)
		}
	}
	jsmCreate := func(status int) func(mockRequest) bool {
		return func(r mockRequest) bool {
			return r.Method == "POST" && r.Path == "/jsm/v2/alerts" && (status == 0 || r.Status == status)
		}
	}
	jsmClose := func(r mockRequest) bool {
		return r.Method == "POST" && strings.Contains(r.Path, "/close") && r.Status == 202
	}

	// Firing, then the same occurrence again: one receipt, one incident.
	first := post(alertnotifier.StatusFiring, "firing-"+s.run)
	again := post(alertnotifier.StatusFiring, "firing-"+s.run)
	if first["receipt"] == nil || first["receipt"] != again["receipt"] || again["duplicate"] != true {
		t.Fatalf("duplicate receipt not recognized: first=%v duplicate=%v", first["receipt"] != nil, again["duplicate"])
	}
	s.wait("PagerDuty trigger delivered after 429 and 500", func() bool { return count(recorded(), pd("trigger", 202)) >= 1 })
	s.wait("JSM alert created after 503", func() bool { return count(recorded(), jsmCreate(202)) >= 1 })
	post(alertnotifier.StatusResolved, "resolved-"+s.run)
	s.wait("PagerDuty resolve delivered", func() bool { return count(recorded(), pd("resolve", 202)) >= 1 })
	s.wait("JSM alert closed", func() bool { return count(recorded(), jsmClose) >= 1 })

	reqs := recorded()
	if n := count(reqs, pd("trigger", 202)); n != 1 {
		t.Errorf("PagerDuty accepted %d triggers, want 1 (duplicate not suppressed)", n)
	}
	if count(reqs, pd("trigger", 429)) != 1 || count(reqs, pd("trigger", 500)) != 1 {
		t.Error("PagerDuty 429 and 500 were not retried")
	}
	if n := count(reqs, pd("resolve", 202)); n != 1 {
		t.Errorf("PagerDuty accepted %d resolves, want 1", n)
	}
	keys := map[string]bool{}
	for _, r := range reqs {
		if r.Path == "/pd/v2/enqueue" {
			key, _ := r.Body["dedup_key"].(string)
			keys[key] = true
		}
	}
	if len(keys) != 1 {
		t.Errorf("PagerDuty saw %d dedup keys, want one for trigger and resolve", len(keys))
	}
	var dedup string
	for k := range keys {
		dedup = k
	}
	if count(reqs, jsmCreate(503)) != 1 || count(reqs, jsmCreate(202)) != 1 {
		t.Error("JSM create was not retried exactly once after 503 or was sent twice")
	}
	for _, r := range reqs {
		if r.Path == "/jsm/v2/alerts" && r.Status == 202 && r.Body["alias"] != dedup {
			t.Error("JSM alias differs from the PagerDuty dedup key")
		}
	}
	if n := count(reqs, jsmClose); n != 1 {
		t.Errorf("JSM closed %d times, want 1", n)
	}

	// The read model reports the incident as resolved and both vendors healthy.
	s.wait("read model shows the resolved incident", func() bool {
		cm := get(cmGVR, notifierNS, alertnotifier.DefaultViewConfigMap)
		var view alertnotifier.View
		if json.Unmarshal([]byte(str(cm, "data."+alertnotifier.ViewKey)), &view) != nil {
			return false
		}
		resolved, healthy := false, 0
		for _, a := range view.Alerts {
			resolved = resolved || (a.DedupKey == dedup && a.Status == alertnotifier.StatusResolved)
		}
		for _, d := range view.Destinations {
			if (d.Name == "pagerduty" || d.Name == "jsm") && d.Healthy {
				healthy++
			}
		}
		return resolved && healthy == 2
	})
	t.Logf("incident %s opened and closed once in PagerDuty and JSM", dedup)
}
