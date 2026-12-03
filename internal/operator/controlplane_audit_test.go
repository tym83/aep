package operator

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/audit"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestControlPlaneAuditWiring(t *testing.T) {
	f := newCPFixture(t)
	f.cp.Spec.Audit = &api.ControlPlaneAudit{ForwarderService: "aep-system/aep-audit"}
	s := f.r.session(f.cp)
	if st := s.prepareAudit(f.ctx); auditReason(st.err) != "ForwarderNotFound" || st.wired {
		t.Fatalf("missing forwarder: %+v", st)
	}
	if _, err := f.mgmtKube.CoreV1().Services("aep-system").Create(f.ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "aep-audit", Namespace: "aep-system"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "https", Port: 443, TargetPort: intstr.FromString("https")}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if st := s.prepareAudit(f.ctx); auditReason(st.err) != "ForwarderCAUnavailable" {
		t.Fatalf("missing CA: %+v", st)
	}
	f.secret(f.mgmtKube, "aep-system", "aep-audit-tls", corev1.SecretTypeTLS, map[string][]byte{"ca.crt": []byte("CA PEM")})
	st := s.prepareAudit(f.ctx)
	if !st.wired || st.err != nil {
		t.Fatalf("not wired: %+v", st)
	}
	source, err := f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "aep-audit-source-cp-default")
	if err != nil || source.GetLabels()[audit.SourceLabel] != "kubernetes" || source.GetLabels()[ControlPlaneLabel] != "cp-uid" || string(secretValue(source, "source")) != "controlplane-default" {
		t.Fatalf("source registration: %v %v", err, source)
	}
	token := string(secretValue(source, "token"))
	if len(token) < 32 {
		t.Fatal("short token")
	}
	apiserver, err := f.mgmt.get(f.ctx, "v1", "secrets", cpNS, AuditAPIServerSecret)
	if err != nil {
		t.Fatal(err)
	}
	webhook := string(secretValue(apiserver, "webhook.yaml"))
	if !strings.Contains(webhook, "https://aep-audit.aep-system.svc:443/kubernetes") || !strings.Contains(webhook, token) || string(secretValue(apiserver, "policy.yaml")) != AuditPolicy {
		t.Fatalf("webhook %s", webhook)
	}
	if _, err = f.mgmt.get(f.ctx, "cilium.io/v2", "ciliumnetworkpolicies", cpNS, "aep-audit-egress"); err != nil {
		t.Fatal(err)
	}
	// The token survives reconciles.
	s.prepareAudit(f.ctx)
	again, _ := f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "aep-audit-source-cp-default")
	if string(secretValue(again, "token")) != token {
		t.Fatal("token rotated on every reconcile")
	}

	now := time.Now().UTC()
	auditNow = func() time.Time { return now }
	defer func() { auditNow = time.Now }()
	s.audit = st
	if err = s.auditReady(f.ctx); auditReason(err) != "StatusUnknown" {
		t.Fatalf("no status: %v", err)
	}
	status := func(sources ...audit.SourceStatus) {
		b, _ := json.Marshal(audit.SourcesStatus{UpdatedAt: now.Format(time.RFC3339), Sources: sources})
		u := obj("v1", "ConfigMap", "aep-system", audit.SourcesStatusName, nil)
		u.Object["data"] = M{audit.StatusKey: string(b)}
		ri := f.mgmt.resource("v1", "configmaps", "aep-system")
		_ = ri.Delete(f.ctx, audit.SourcesStatusName, metav1.DeleteOptions{})
		if _, err := ri.Create(f.ctx, u, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	status(audit.SourceStatus{Name: "controlplane-default", Category: "kubernetes"})
	if err = s.auditReady(f.ctx); auditReason(err) != "AwaitingFirstEvent" {
		t.Fatalf("never seen: %v", err)
	}
	status(audit.SourceStatus{Name: "controlplane-default", Category: "kubernetes", LastSeen: now.Format(time.RFC3339)})
	if err = s.auditReady(f.ctx); err != nil || s.auditMessage != "Receiving from controlplane-default" {
		t.Fatalf("%v %s", err, s.auditMessage)
	}
	f.cp.Spec.Audit.OpenChoreoAPI = true
	if err = s.auditReady(f.ctx); auditReason(err) != "OpenChoreoSourceNotRegistered" {
		t.Fatalf("OpenChoreo collection: %v", err)
	}
	// Turning audit off removes the registration and the egress path.
	f.cp.Spec.Audit = nil
	if err = s.auditReady(f.ctx); err != nil || s.auditOKReason != "Disabled" {
		t.Fatal(err)
	}
	if _, err = f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "aep-audit-source-cp-default"); !apierrors.IsNotFound(err) {
		t.Fatalf("source registration kept: %v", err)
	}
	if _, err = f.mgmt.get(f.ctx, "v1", "secrets", cpNS, AuditAPIServerSecret); !apierrors.IsNotFound(err) {
		t.Fatalf("API server Secret kept: %v", err)
	}
}
