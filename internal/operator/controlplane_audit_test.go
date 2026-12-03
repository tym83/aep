package operator

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/audit"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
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
	// OpenChoreo log collection: the operator mints the log reader token
	// through its scoped identity and registers the source itself.
	f.secret(f.mgmtKube, cpNS, "kubernetes-aepcp-admin-kubeconfig", corev1.SecretTypeOpaque, map[string][]byte{"super-admin.svc": adminKubeconfig(t)})
	minted := 0
	f.remoteKube.PrependReactor("create", "serviceaccounts", func(a ktesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "token" || a.GetNamespace() != OpenChoreoNamespace {
			return false, nil, nil
		}
		if a.(ktesting.CreateActionImpl).Name != AuditLogReaderAccount {
			t.Errorf("token for %s", a.(ktesting.CreateActionImpl).Name)
		}
		minted++
		return true, &authv1.TokenRequest{Status: authv1.TokenRequestStatus{Token: "reader-token", ExpirationTimestamp: metav1.NewTime(time.Now().Add(24 * time.Hour))}}, nil
	})
	f.cp.Spec.Audit.OpenChoreoAPI = true
	if err = s.auditReady(f.ctx); err == nil || !strings.Contains(err.Error(), "openchoreo-default") {
		t.Fatalf("OpenChoreo source not yet loaded: %v", err)
	}
	reg, err := f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "aep-audit-source-oc-default")
	if err != nil || reg.GetLabels()[audit.SourceLabel] != audit.OpenChoreoLogsSource || reg.GetLabels()[ControlPlaneLabel] != "cp-uid" || string(secretValue(reg, "source")) != "openchoreo-default" || string(secretValue(reg, "namespace")) != OpenChoreoNamespace {
		t.Fatalf("OpenChoreo registration: %v %v", err, reg)
	}
	kc, err := clientcmd.RESTConfigFromKubeConfig(secretValue(reg, "kubeconfig"))
	if err != nil || kc.BearerToken != "reader-token" {
		t.Fatalf("log reader kubeconfig: %v", err)
	}
	for _, r := range []struct{ resource, name string }{{"serviceaccounts", AuditLogReaderAccount}, {"roles", AuditLogReaderAccount}, {"rolebindings", AuditLogReaderAccount}} {
		av := "rbac.authorization.k8s.io/v1"
		if r.resource == "serviceaccounts" {
			av = "v1"
		}
		u, err := f.remote.get(f.ctx, av, r.resource, OpenChoreoNamespace, r.name)
		if err != nil {
			t.Fatalf("log reader %s: %v", r.resource, err)
		}
		if r.resource == "roles" {
			b, _ := json.Marshal(u.Object["rules"])
			if string(b) != `[{"apiGroups":[""],"resources":["pods","pods/log"],"verbs":["get","list","watch"]}]` {
				t.Fatalf("log reader rules %s", b)
			}
		}
	}
	status(audit.SourceStatus{Name: "controlplane-default", Category: "kubernetes", LastSeen: now.Format(time.RFC3339)},
		audit.SourceStatus{Name: "openchoreo-default", Category: "openchoreo", LastSeen: now.Format(time.RFC3339)})
	if err = s.auditReady(f.ctx); err != nil || minted != 1 {
		t.Fatalf("OpenChoreo collection: %v, minted %d", err, minted)
	}
	// Close to expiry the token is renewed.
	auditNow = func() time.Time { return time.Now().UTC() }
	reg.Object["data"].(map[string]any)["expires"] = base64.StdEncoding.EncodeToString([]byte(time.Now().Add(time.Hour).UTC().Format(time.RFC3339)))
	if _, err = f.mgmt.resource("v1", "secrets", "aep-system").Update(f.ctx, reg, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _ = s.auditReady(f.ctx); minted != 2 {
		t.Fatalf("token not renewed: minted %d", minted)
	}
	auditNow = func() time.Time { return now }
	f.cp.Spec.Audit.OpenChoreoAPI = false
	if err = s.auditReady(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "aep-audit-source-oc-default"); !apierrors.IsNotFound(err) {
		t.Fatalf("OpenChoreo registration kept: %v", err)
	}
	f.cp.Spec.Audit.OpenChoreoAPI = true
	if _ = s.auditReady(f.ctx); minted != 3 {
		t.Fatalf("re-enabled: minted %d", minted)
	}
	// Turning audit off removes the registration and the egress path.
	f.cp.Spec.Audit = nil
	if err = s.auditReady(f.ctx); err != nil || s.auditOKReason != "Disabled" {
		t.Fatal(err)
	}
	if _, err = f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "aep-audit-source-cp-default"); !apierrors.IsNotFound(err) {
		t.Fatalf("source registration kept: %v", err)
	}
	if _, err = f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "aep-audit-source-oc-default"); !apierrors.IsNotFound(err) {
		t.Fatalf("OpenChoreo registration kept: %v", err)
	}
	if _, err = f.mgmt.get(f.ctx, "v1", "secrets", cpNS, AuditAPIServerSecret); !apierrors.IsNotFound(err) {
		t.Fatalf("API server Secret kept: %v", err)
	}
}
