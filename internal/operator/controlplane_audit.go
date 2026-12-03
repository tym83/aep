package operator

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tym83/aep/internal/audit"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

const (
	// AuditReadyCondition reports the control plane API server audit
	// wiring to the forwarder.
	AuditReadyCondition = "AuditReady"
	// DefaultAuditCASecret is the forwarder serving certificate Secret.
	DefaultAuditCASecret = "aep-audit-tls"
	// AuditAPIServerSecret holds the audit policy and webhook configuration
	// mounted into the control plane API server.
	AuditAPIServerSecret = "aep-audit-apiserver"
	auditVolume          = "aep-audit"
	auditMountPath       = "/etc/aep-audit"
)

// auditAPIServerArgs are the kube-apiserver flags of the audit webhook.
var auditAPIServerArgs = []string{
	"--audit-policy-file=" + auditMountPath + "/policy.yaml",
	"--audit-webhook-config-file=" + auditMountPath + "/webhook.yaml",
	"--audit-webhook-version=audit.k8s.io/v1",
	"--audit-webhook-mode=batch",
	"--audit-webhook-batch-max-wait=5s",
}

// AuditPolicy records writes to AEP, Cozystack and OpenChoreo resources at
// Metadata level, without request or response bodies.
const AuditPolicy = `apiVersion: audit.k8s.io/v1
kind: Policy
omitStages: [RequestReceived]
rules:
  - level: Metadata
    verbs: [create, update, patch, delete, deletecollection]
    resources:
      - group: aep.aenix.io
      - group: apps.cozystack.io
      - group: openchoreo.dev
      - group: core.openchoreo.dev
      - group: rbac.authorization.k8s.io
  - level: None
`

// AuditSourceName is the source name of a control plane API server.
func AuditSourceName(cp string) string { return "controlplane-" + cp }

// AuditOpenChoreoSourceName is the source name of a control plane's
// OpenChoreo API log collection.
func AuditOpenChoreoSourceName(cp string) string { return "openchoreo-" + cp }

func auditSourceSecret(cp string) string { return "aep-audit-source-cp-" + cp }

// auditOpenChoreoSecret registers the control plane's OpenChoreo log
// collection with the forwarder.
func auditOpenChoreoSecret(cp string) string { return "aep-audit-source-oc-" + cp }

// AuditLogReaderAccount is the ServiceAccount on aep-cp whose token the
// forwarder uses to read OpenChoreo API pod logs.
const AuditLogReaderAccount = "aep-audit-log-reader"

// auditLogReaderRules grant reading OpenChoreo API pods and their logs, and
// nothing else, in the OpenChoreo namespace.
func auditLogReaderRules() []any {
	return []any{rule("", []string{"pods", "pods/log"}, []string{"get", "list", "watch"})}
}

// auditTokenRenewBefore renews the log reader token this long before it
// expires, as the operator's own aep-cp token.
const auditTokenRenewBefore = 12 * time.Hour

func (o Options) auditCASecret() string { return orDefault(o.AuditCASecret, DefaultAuditCASecret) }

// controlPlaneAuditState is the outcome of preparing audit wiring before
// the cluster is applied: the API server patch, or why it is withheld.
type controlPlaneAuditState struct {
	wired bool
	err   error
}

// prepareAudit registers the control plane as an audit source and writes
// the API server's audit Secret and egress policy. The cluster step only
// adds the API server flags once this succeeded, so a missing forwarder
// never stops the control plane from starting.
func (s *controlPlaneSession) prepareAudit(ctx context.Context) controlPlaneAuditState {
	a := s.cp.Spec.Audit
	if a == nil {
		return controlPlaneAuditState{}
	}
	mgmt := s.r.Management
	ns := s.r.Options.auditNamespace()
	svcNS, svcName, _ := strings.Cut(a.ForwarderService, "/")
	svc, err := mgmt.Kube.CoreV1().Services(svcNS).Get(ctx, svcName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return controlPlaneAuditState{err: &auditError{reason: "ForwarderNotFound", message: "audit forwarder Service " + a.ForwarderService + " not found"}}
	}
	if err != nil {
		return controlPlaneAuditState{err: err}
	}
	port, target := int32(443), "8443"
	for _, p := range svc.Spec.Ports {
		if p.Name == "https" || len(svc.Spec.Ports) == 1 {
			port = p.Port
			if p.TargetPort.IntVal > 0 {
				target = strconv.Itoa(int(p.TargetPort.IntVal))
			}
		}
	}
	caSecret, err := mgmt.Kube.CoreV1().Secrets(svcNS).Get(ctx, s.r.Options.auditCASecret(), metav1.GetOptions{})
	if err != nil || len(caSecret.Data["ca.crt"]) == 0 {
		if err != nil && !apierrors.IsNotFound(err) {
			return controlPlaneAuditState{err: err}
		}
		return controlPlaneAuditState{err: &auditError{reason: "ForwarderCAUnavailable", message: "Secret " + svcNS + "/" + s.r.Options.auditCASecret() + " has no ca.crt"}}
	}
	token, err := s.auditToken(ctx, ns)
	if err != nil {
		return controlPlaneAuditState{err: err}
	}
	server := fmt.Sprintf("https://%s.%s.svc:%d/kubernetes", svcName, svcNS, port)
	webhook, _ := json.Marshal(M{
		"apiVersion": "v1", "kind": "Config",
		"clusters":        []any{M{"name": "aep-audit", "cluster": M{"server": server, "certificate-authority-data": base64.StdEncoding.EncodeToString(caSecret.Data["ca.crt"])}}},
		"users":           []any{M{"name": "aep-audit", "user": M{"token": token}}},
		"contexts":        []any{M{"name": "aep-audit", "context": M{"cluster": "aep-audit", "user": "aep-audit"}}},
		"current-context": "aep-audit",
	})
	b64 := func(v []byte) string { return base64.StdEncoding.EncodeToString(v) }
	secret := obj("v1", "Secret", s.ns, AuditAPIServerSecret, nil)
	secret.Object["type"] = "Opaque"
	secret.Object["data"] = M{"policy.yaml": b64([]byte(AuditPolicy)), "webhook.yaml": b64(webhook), "ca.crt": b64(caSecret.Data["ca.crt"]), "token": b64([]byte(token))}
	if err = mgmt.applyAs(ctx, s.owner, "secrets", secret); err != nil {
		return controlPlaneAuditState{err: err}
	}
	// Tenant isolation keeps control plane pods inside the tenant: open
	// exactly the path from its API server to the forwarder.
	policy := obj("cilium.io/v2", "CiliumNetworkPolicy", s.ns, "aep-audit-egress", M{
		"endpointSelector": M{"matchLabels": M{"kamaji.clastix.io/name": "kubernetes-" + s.cp.Spec.Cluster.Name}},
		"egress": []any{M{
			"toEndpoints": []any{M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": svcNS, "app.kubernetes.io/instance": svcName}}},
			"toPorts":     ports(target),
		}},
	})
	if err = mgmt.applyAs(ctx, s.owner, "ciliumnetworkpolicies", policy); err != nil {
		return controlPlaneAuditState{err: err}
	}
	return controlPlaneAuditState{wired: true}
}

// auditToken returns the control plane's source token: from
// spec.audit.tokenSecretRef in the operator namespace, or generated once and
// kept in the source registration Secret in the forwarder namespace.
func (s *controlPlaneSession) auditToken(ctx context.Context, ns string) (string, error) {
	mgmt := s.r.Management
	name := auditSourceSecret(s.cp.Name)
	token := ""
	if ref := s.cp.Spec.Audit.TokenSecretRef; ref != nil {
		b, err := s.operatorSecret(ctx, ref.Name, "token", "token")
		var waiting *pendingError
		if errors.As(err, &waiting) {
			return "", &auditError{reason: "TokenSecretMissing", message: err.Error()}
		}
		if err != nil {
			return "", err
		}
		token = strings.TrimSpace(string(b))
		if len(token) < 32 {
			return "", &auditError{reason: "InvalidToken", message: "Secret " + s.r.Options.Namespace + "/" + ref.Name + " token must have at least 32 characters"}
		}
	}
	live, err := mgmt.get(ctx, "v1", "secrets", ns, name)
	switch {
	case err == nil:
		if live.GetLabels()[ControlPlaneLabel] != string(s.cp.UID) {
			return "", &auditError{reason: "SourceConflict", message: "Secret " + ns + "/" + name + " belongs to another owner"}
		}
		if token == "" {
			token = string(secretValue(live, "token"))
		}
	case !apierrors.IsNotFound(err):
		return "", err
	}
	if len(token) < 32 {
		raw := make([]byte, 36)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		token = base64.RawURLEncoding.EncodeToString(raw)
	}
	u := obj("v1", "Secret", ns, name, nil)
	u.Object["type"] = "Opaque"
	u.SetLabels(map[string]string{audit.SourceLabel: audit.CategoryKubernetes})
	u.Object["data"] = M{"token": base64.StdEncoding.EncodeToString([]byte(token)), "source": base64.StdEncoding.EncodeToString([]byte(AuditSourceName(s.cp.Name)))}
	if err := mgmt.applyAs(ctx, s.owner, "secrets", u); err != nil {
		return "", err
	}
	return token, nil
}

// withAuditAPIServer returns the control plane section of the Kubernetes
// application with the audit flags, volume and mount set when wired and
// removed otherwise, keeping every other value as Cozystack defaulted it.
func withAuditAPIServer(live M, wired bool) M {
	cp := M{}
	if live != nil {
		cp = deepCopyMap(live)
	}
	api, _ := cp["apiServer"].(M)
	if api == nil {
		api = M{}
	}
	var args, volumes, mounts []any
	for _, a := range sliceOf(api["extraArgs"]) {
		if str, ok := a.(string); ok && strings.HasPrefix(str, "--audit-") {
			continue
		}
		args = append(args, a)
	}
	for _, v := range sliceOf(api["extraVolumes"]) {
		if m, ok := v.(M); ok && m["name"] == auditVolume {
			continue
		}
		volumes = append(volumes, v)
	}
	for _, v := range sliceOf(api["extraVolumeMounts"]) {
		if m, ok := v.(M); ok && m["name"] == auditVolume {
			continue
		}
		mounts = append(mounts, v)
	}
	if wired {
		for _, a := range auditAPIServerArgs {
			args = append(args, any(a))
		}
		volumes = append(volumes, M{"name": auditVolume, "secret": M{"secretName": AuditAPIServerSecret}})
		mounts = append(mounts, M{"name": auditVolume, "mountPath": auditMountPath, "readOnly": true})
	}
	api["extraArgs"], api["extraVolumes"], api["extraVolumeMounts"] = orEmpty(args), orEmpty(volumes), orEmpty(mounts)
	cp["apiServer"] = api
	return cp
}

func sliceOf(v any) []any {
	s, _ := v.([]any)
	return s
}

func orEmpty(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

func deepCopyMap(m M) M {
	b, _ := json.Marshal(m)
	out := M{}
	_ = json.Unmarshal(b, &out)
	return out
}

// hasAuditFlags reports whether the live Kubernetes application carries any
// audit flag, so the operator knows to remove them.
func hasAuditFlags(live M) bool {
	api, _ := live["apiServer"].(M)
	for _, a := range sliceOf(api["extraArgs"]) {
		if str, ok := a.(string); ok && strings.HasPrefix(str, "--audit-") {
			return true
		}
	}
	return false
}

// liveControlPlane returns spec.controlPlane of the live Kubernetes
// application, or nil.
func (s *controlPlaneSession) liveControlPlane(ctx context.Context) (M, error) {
	u, err := s.r.Management.get(ctx, appsAPI, "kuberneteses", s.ns, s.cp.Spec.Cluster.Name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m, _, _ := unstructured.NestedMap(u.Object, "spec", "controlPlane")
	return m, nil
}

// auditReady reports the audit wiring: Disabled without spec.audit, the
// preparation failure, or the source heartbeats in the forwarder status.
// It does not hold Ready.
func (s *controlPlaneSession) auditReady(ctx context.Context) error {
	if s.cp.Spec.Audit == nil {
		s.auditMessage, s.auditOKReason = "Audit is not configured", "Disabled"
		return s.cleanupAudit(ctx)
	}
	s.auditOKReason = ""
	if s.audit.err != nil {
		return s.audit.err
	}
	if !s.audit.wired {
		return pending("waiting for the cluster step to wire the API server audit webhook")
	}
	cm, err := s.r.Management.get(ctx, "v1", "configmaps", s.r.Options.auditNamespace(), audit.SourcesStatusName)
	if apierrors.IsNotFound(err) {
		return &auditError{reason: "StatusUnknown", message: "the audit forwarder has not published source status in " + s.r.Options.auditNamespace()}
	}
	if err != nil {
		return err
	}
	raw, _, _ := unstructured.NestedString(cm.Object, "data", audit.StatusKey)
	var st audit.SourcesStatus
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return &auditError{reason: "StatusUnreadable", message: "the audit forwarder source status is not valid JSON"}
	}
	if !within(st.UpdatedAt, auditNow(), AuditStatusStaleAfter) {
		return &auditError{reason: "StatusStale", message: "the audit forwarder source status is older than " + AuditStatusStaleAfter.String()}
	}
	want := []string{AuditSourceName(s.cp.Name)}
	if s.cp.Spec.Audit.OpenChoreoAPI {
		if err := s.registerOpenChoreoLogs(ctx); err != nil {
			return err
		}
		want = append(want, AuditOpenChoreoSourceName(s.cp.Name))
	} else if err := s.deleteAuditSecret(ctx, auditOpenChoreoSecret(s.cp.Name)); err != nil {
		return err
	}
	var received []string
	for _, name := range want {
		var found *audit.SourceStatus
		for i := range st.Sources {
			if st.Sources[i].Name == name {
				found = &st.Sources[i]
			}
		}
		switch {
		case found == nil:
			return pending("waiting for the audit forwarder to load source %s", name)
		case found.LastSeen == "":
			return &auditError{reason: "AwaitingFirstEvent", message: "source " + name + " has not delivered yet: check the API server audit backend and the egress path to the forwarder"}
		case !within(found.LastSeen, auditNow(), AuditSourceStaleAfter):
			return &auditError{reason: "SourceStale", message: "source " + name + " has not delivered within " + AuditSourceStaleAfter.String()}
		}
		received = append(received, name)
	}
	s.auditMessage = "Receiving from " + strings.Join(received, ", ")
	return nil
}

// cleanupAudit removes the source registration, the API server Secret and
// the egress policy. The cluster step has already removed the flags.
func (s *controlPlaneSession) cleanupAudit(ctx context.Context) error {
	mgmt := s.r.Management
	var errs []error
	for _, item := range []struct{ av, r, ns, name string }{
		{"v1", "secrets", s.r.Options.auditNamespace(), auditSourceSecret(s.cp.Name)},
		{"v1", "secrets", s.r.Options.auditNamespace(), auditOpenChoreoSecret(s.cp.Name)},
		{"cilium.io/v2", "ciliumnetworkpolicies", s.ns, "aep-audit-egress"},
	} {
		u, err := mgmt.get(ctx, item.av, item.r, item.ns, item.name)
		if apierrors.IsNotFound(err) || (err == nil && u.GetLabels()[ControlPlaneLabel] != string(s.cp.UID)) {
			continue
		}
		if err != nil {
			if meta404(err) {
				continue
			}
			errs = append(errs, err)
			continue
		}
		errs = append(errs, s.deleteObject(ctx, mgmt, item.r, u))
	}
	live, err := s.liveControlPlane(ctx)
	if err != nil {
		return err
	}
	if live == nil || !hasAuditFlags(live) {
		u, err := mgmt.get(ctx, "v1", "secrets", s.ns, AuditAPIServerSecret)
		if err == nil && u.GetLabels()[ControlPlaneLabel] == string(s.cp.UID) {
			errs = append(errs, s.deleteObject(ctx, mgmt, "secrets", u))
		} else if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// registerOpenChoreoLogs writes the forwarder's OpenChoreo log source
// registration: a kubeconfig of the aep-cp audit log reader with a token the
// operator mints through its scoped identity and renews before expiry.
func (s *controlPlaneSession) registerOpenChoreoLogs(ctx context.Context) error {
	mgmt := s.r.Management
	ns, name := s.r.Options.auditNamespace(), auditOpenChoreoSecret(s.cp.Name)
	live, err := mgmt.get(ctx, "v1", "secrets", ns, name)
	switch {
	case err == nil:
		if live.GetLabels()[ControlPlaneLabel] != string(s.cp.UID) {
			return &auditError{reason: "SourceConflict", message: "Secret " + ns + "/" + name + " belongs to another owner"}
		}
		expires, perr := time.Parse(time.RFC3339, string(secretValue(live, "expires")))
		if perr == nil && time.Until(expires) > auditTokenRenewBefore {
			return nil
		}
	case !apierrors.IsNotFound(err):
		return err
	}
	c, err := s.identity(ctx)
	if err != nil {
		return err
	}
	token, expiry, err := requestTokenIn(ctx, c, OpenChoreoNamespace, AuditLogReaderAccount)
	if err != nil {
		return &auditError{reason: "LogReaderTokenFailed", message: "cannot mint the OpenChoreo audit log reader token: " + err.Error()}
	}
	cfg := rest.AnonymousClientConfig(c.Config)
	cfg.BearerToken = token
	kubeconfig, err := operatorKubeconfig(cfg)
	if err != nil {
		return err
	}
	b64 := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	u := obj("v1", "Secret", ns, name, nil)
	u.Object["type"] = "Opaque"
	u.SetLabels(map[string]string{audit.SourceLabel: audit.OpenChoreoLogsSource})
	u.Object["data"] = M{
		"kubeconfig": base64.StdEncoding.EncodeToString(kubeconfig),
		"source":     b64(AuditOpenChoreoSourceName(s.cp.Name)),
		"namespace":  b64(OpenChoreoNamespace),
		"expires":    b64(expiry.UTC().Format(time.RFC3339)),
	}
	return mgmt.applyAs(ctx, s.owner, "secrets", u)
}

// deleteAuditSecret removes one of the control plane's registrations from
// the forwarder namespace.
func (s *controlPlaneSession) deleteAuditSecret(ctx context.Context, name string) error {
	u, err := s.r.Management.get(ctx, "v1", "secrets", s.r.Options.auditNamespace(), name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if u.GetLabels()[ControlPlaneLabel] != string(s.cp.UID) {
		return nil
	}
	return s.deleteObject(ctx, s.r.Management, "secrets", u)
}

// meta404 treats a missing resource type (Cilium not installed) as absent.
func meta404(err error) bool {
	var status apierrors.APIStatus
	return errors.As(err, &status) && status.Status().Code == 404
}

// openChoreoAuditValues enables OpenChoreo's structured API audit records.
// OpenChoreo requires an observability plane reference; the records go to
// the API pods' stdout, where the forwarder collects them.
func openChoreoAuditValues() M {
	return M{"enabled": true, "observabilityPlaneRef": M{"kind": "ClusterObservabilityPlane", "name": "default"}}
}
