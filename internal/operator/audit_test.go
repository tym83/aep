package operator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/audit"
	"github.com/tym83/aep/internal/crdcheck"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func auditSpec() *api.AuditSpec {
	return &api.AuditSpec{Sources: []string{"kubernetes", "management"}, Destinations: []api.AuditDestination{
		{Name: "splunk", Type: "splunk-hec", Endpoint: "https://hec.example:8088", CredentialsSecretRef: &api.SecretNameReference{Name: "acme-hec"}, Splunk: &api.AuditSplunk{Index: "aep", Ack: true}},
		{Name: "sentinel", Type: "syslog", Endpoint: "collector.example:6514", Format: "cef", CABundleSecretRef: &api.SecretNameReference{Name: "acme-ca"}},
	}}
}

func auditSession(t *testing.T) *session {
	t.Helper()
	s := integrationSession(t)
	s.o.Generation = 4
	s.o.Spec.Audit = auditSpec()
	return s
}

func putSecret(t *testing.T, s *session, name, org string, data map[string]string) {
	t.Helper()
	u := obj("v1", "Secret", "aep-system", name, nil)
	if org != "" {
		u.SetLabels(map[string]string{audit.OrganizationLabel: org})
	}
	enc := M{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	u.Object["data"] = enc
	ri := s.r.Management.resource("v1", "secrets", "aep-system")
	_ = ri.Delete(context.Background(), name, metav1.DeleteOptions{})
	if _, err := ri.Create(context.Background(), u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func putStatus(t *testing.T, s *session, st audit.OrgStatus) {
	t.Helper()
	b, _ := json.Marshal(st)
	u := obj("v1", "ConfigMap", "aep-system", audit.OrgStatusName(s.o.Name), nil)
	u.Object["data"] = M{audit.StatusKey: string(b)}
	ri := s.r.Management.resource("v1", "configmaps", "aep-system")
	_ = ri.Delete(context.Background(), u.GetName(), metav1.DeleteOptions{})
	if _, err := ri.Create(context.Background(), u, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditConfigRendersSecretNamesOnly(t *testing.T) {
	o := organization()
	o.Generation = 7
	o.Spec.Audit = auditSpec()
	cfg := AuditConfig(o)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Generation != 7 || cfg.UID != "org-uid" || strings.Join(cfg.Sources, ",") != "kubernetes,management" || cfg.Destinations[0].CredentialsSecret != "acme-hec" || !cfg.Destinations[0].Splunk.Ack || cfg.Destinations[1].Format != "cef" || cfg.Destinations[1].CABundleSecret != "acme-ca" {
		t.Fatalf("%+v", cfg)
	}
	o.Spec.Audit.Sources = nil
	if got := AuditConfig(o).Sources; len(got) != 1 || got[0] != "management" {
		t.Fatalf("default sources %v", got)
	}
}

func TestAuditDestinationsChecksSecretsAndForwarder(t *testing.T) {
	s := auditSession(t)
	ctx := context.Background()
	err := s.auditDestinations(ctx)
	if auditReason(err) != "SecretNotFound" {
		t.Fatalf("missing Secret: %v", err)
	}
	// The configuration is written even while a Secret is missing, so the
	// forwarder reports the destination too.
	cm, err := s.r.Management.get(ctx, "v1", "configmaps", "aep-system", audit.OrgConfigName("acme"))
	if err != nil || cm.GetLabels()[OwnerLabel] != "org-uid" || cm.GetLabels()[audit.OrganizationLabel] != "acme" {
		t.Fatalf("configuration ConfigMap: %v %v", err, cm)
	}
	raw, _, _ := unstructured.NestedString(cm.Object, "data", audit.ConfigKey)
	if strings.Contains(raw, "token") {
		t.Fatal("credentials in configuration")
	}
	putSecret(t, s, "acme-hec", "globex", map[string]string{"token": "t"})
	putSecret(t, s, "acme-ca", "acme", map[string]string{"ca.crt": "pem"})
	if err = s.auditDestinations(ctx); auditReason(err) != "SecretNotBound" {
		t.Fatalf("foreign Secret: %v", err)
	}
	putSecret(t, s, "acme-hec", "acme", map[string]string{"user": "t"})
	if err = s.auditDestinations(ctx); auditReason(err) != "SecretIncomplete" || !strings.Contains(err.Error(), "token") {
		t.Fatalf("incomplete Secret: %v", err)
	}
	putSecret(t, s, "acme-hec", "acme", map[string]string{"token": "t"})
	if err = s.auditDestinations(ctx); auditReason(err) != "StatusUnknown" {
		t.Fatalf("no status: %v", err)
	}
	now := time.Now().UTC()
	auditNow = func() time.Time { return now }
	defer func() { auditNow = time.Now }()
	st := audit.OrgStatus{Organization: "acme", UID: "org-uid", ConfigGeneration: 3, UpdatedAt: now.Format(time.RFC3339)}
	putStatus(t, s, st)
	var waiting *pendingError
	if err = s.auditDestinations(ctx); err == nil || !asPending(err, &waiting) {
		t.Fatalf("old generation: %v", err)
	}
	st.ConfigGeneration = 4
	st.Destinations = []audit.DestinationStatus{{Name: "splunk", Ready: true}, {Name: "sentinel", Ready: false}}
	putStatus(t, s, st)
	if err = s.auditDestinations(ctx); auditReason(err) != "DestinationInvalid" {
		t.Fatalf("unbuildable destination: %v", err)
	}
	st.Destinations[1].Ready = true
	putStatus(t, s, st)
	if err = s.auditDestinations(ctx); err != nil {
		t.Fatal(err)
	}
	st.UpdatedAt = now.Add(-3 * time.Minute).Format(time.RFC3339)
	putStatus(t, s, st)
	if err = s.auditDestinations(ctx); auditReason(err) != "StatusStale" {
		t.Fatalf("stale status shown healthy: %v", err)
	}
	// Removing spec.audit removes the configuration.
	s.o.Spec.Audit = nil
	if err = s.auditDestinations(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.r.Management.get(ctx, "v1", "configmaps", "aep-system", audit.OrgConfigName("acme")); !apierrors.IsNotFound(err) {
		t.Fatalf("configuration kept: %v", err)
	}
}

func asPending(err error, target **pendingError) bool {
	p, ok := err.(*pendingError)
	*target = p
	return ok
}

func TestAuditSourcesAndDelivery(t *testing.T) {
	s := auditSession(t)
	ctx := context.Background()
	now := time.Now().UTC()
	auditNow = func() time.Time { return now }
	defer func() { auditNow = time.Now }()
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	st := audit.OrgStatus{Organization: "acme", UID: "org-uid", ConfigGeneration: 4, UpdatedAt: ts(0),
		Sources:      []audit.SourceStatus{{Name: "management-watch", Category: "management", LastSeen: ts(time.Minute)}},
		Destinations: []audit.DestinationStatus{{Name: "splunk", Ready: true}, {Name: "sentinel", Ready: true}}}
	putStatus(t, s, st)
	if err := s.auditSources(ctx); auditReason(err) != "SourceNotRegistered" || !strings.Contains(err.Error(), "kubernetes") {
		t.Fatalf("missing category: %v", err)
	}
	st.Sources = append(st.Sources, audit.SourceStatus{Name: "controlplane-cp2", Category: "kubernetes"})
	putStatus(t, s, st)
	if err := s.auditSources(ctx); auditReason(err) != "SourceStale" {
		t.Fatalf("never seen source shown healthy: %v", err)
	}
	st.Sources[1].LastSeen = ts(time.Minute)
	putStatus(t, s, st)
	if err := s.auditSources(ctx); err != nil {
		t.Fatal(err)
	}
	if msg := s.auditMessages[AuditSourcesCondition]; msg != "Receiving from controlplane-cp2, management-watch" {
		t.Fatal(msg)
	}
	if err := s.auditDelivery(ctx); err != nil {
		t.Fatal(err)
	}
	for reason, edit := range map[string]func(*audit.OrgStatus){
		"DeliveryFailing": func(st *audit.OrgStatus) {
			st.Destinations[0].ConsecutiveFailures = 2
			st.Destinations[0].LastError = &audit.ErrorStatus{Class: "auth", HTTPStatus: 403, At: ts(0)}
		},
		"BacklogOverflow": func(st *audit.OrgStatus) {
			st.Destinations[1].Dropped, st.Destinations[1].LastDropAt = 3, ts(10*time.Minute)
		},
		"DeliveryLagging": func(st *audit.OrgStatus) {
			st.Destinations[1].Backlog, st.Destinations[1].OldestPendingAt = 9, ts(6*time.Minute)
		},
		"StatusStale": func(st *audit.OrgStatus) { st.UpdatedAt = ts(time.Hour) },
	} {
		bad := st
		bad.Destinations = append([]audit.DestinationStatus(nil), st.Destinations...)
		edit(&bad)
		putStatus(t, s, bad)
		if err := s.auditDelivery(ctx); auditReason(err) != reason {
			t.Fatalf("%s: %v", reason, err)
		}
	}
	s.o.Spec.Audit.Suspend = true
	if err := s.auditDelivery(ctx); auditReason(err) != "Suspended" {
		t.Fatal(err)
	}
	s.o.Spec.Audit = nil
	if err := s.auditDelivery(ctx); err != nil || s.auditStepReason() != "NotConfigured" {
		t.Fatal(err)
	}
}

func TestAuditCRDSchema(t *testing.T) {
	v, err := crdcheck.Load("../../config/crd/aep.aenix.io_organizations.yaml")
	if err != nil {
		t.Fatal(err)
	}
	convert := func(o *api.Organization) map[string]any {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		if err != nil {
			t.Fatal(err)
		}
		u["apiVersion"], u["kind"] = "aep.aenix.io/v1alpha1", "Organization"
		delete(u, "status")
		return u
	}
	o := organization()
	o.Spec.Audit = auditSpec()
	o.Spec.Audit.Destinations = append(o.Spec.Audit.Destinations,
		api.AuditDestination{Name: "lake", Type: "s3", Endpoint: "https://s3.example", CredentialsSecretRef: &api.SecretNameReference{Name: "acme-s3"}, S3: &api.AuditS3{Bucket: "audit"}},
		api.AuditDestination{Name: "elastic", Type: "elastic", Endpoint: "https://es.example", CredentialsSecretRef: &api.SecretNameReference{Name: "acme-es"}, Elastic: &api.AuditElastic{Pipeline: "aep-audit-ecs"}})
	if err := v.Validate(convert(o), nil); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*api.Organization){
		"type":            func(o *api.Organization) { o.Spec.Audit.Destinations[0].Type = "kafka" },
		"format on https": func(o *api.Organization) { o.Spec.Audit.Destinations[0].Format = "cef" },
		"syslog url":      func(o *api.Organization) { o.Spec.Audit.Destinations[1].Endpoint = "https://collector" },
		"http endpoint":   func(o *api.Organization) { o.Spec.Audit.Destinations[0].Endpoint = "http://hec" },
		"hec no secret":   func(o *api.Organization) { o.Spec.Audit.Destinations[0].CredentialsSecretRef = nil },
		"s3 no bucket":    func(o *api.Organization) { o.Spec.Audit.Destinations[2].S3 = nil },
		"duplicate name":  func(o *api.Organization) { o.Spec.Audit.Destinations[1].Name = "splunk" },
		"source":          func(o *api.Organization) { o.Spec.Audit.Sources = []string{"keycloak"} },
		"no destinations": func(o *api.Organization) { o.Spec.Audit.Destinations = nil },
	} {
		t.Run(name, func(t *testing.T) {
			bad := o.DeepCopy()
			edit(bad)
			if err := v.Validate(convert(bad), nil); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestWithAuditAPIServerKeepsOtherValues(t *testing.T) {
	live := M{"replicas": int64(2), "apiServer": M{"resourcesPreset": "c1.medium", "extraArgs": []any{"--v=2", "--audit-log-maxage=1"}, "extraVolumes": []any{M{"name": "oidc"}}, "extraVolumeMounts": []any{}}}
	on := withAuditAPIServer(live, true)
	apiServer := on["apiServer"].(M)
	args := apiServer["extraArgs"].([]any)
	if on["replicas"] != float64(2) || apiServer["resourcesPreset"] != "c1.medium" || args[0] != "--v=2" || len(args) != 1+len(auditAPIServerArgs) {
		t.Fatalf("%v", on)
	}
	if len(apiServer["extraVolumes"].([]any)) != 2 || len(apiServer["extraVolumeMounts"].([]any)) != 1 || !hasAuditFlags(on) {
		t.Fatalf("%v", apiServer)
	}
	off := withAuditAPIServer(on, false)
	if hasAuditFlags(off) || len(off["apiServer"].(M)["extraVolumes"].([]any)) != 1 || len(off["apiServer"].(M)["extraVolumeMounts"].([]any)) != 0 {
		t.Fatalf("%v", off)
	}
	if live["apiServer"].(M)["extraArgs"].([]any)[1] != "--audit-log-maxage=1" {
		t.Fatal("live object mutated")
	}
}

func TestOpenChoreoAuditValues(t *testing.T) {
	v := ControlPlaneValues(ControlPlaneSettings{Domain: "example.org", Issuer: "https://id.example.org/realms/aep", OpenChoreoAudit: true})
	cfg := v["openchoreoApi"].(M)["config"].(M)
	if cfg["audit"].(M)["enabled"] != true || cfg["server"].(M)["publicUrl"] != "https://api.example.org" {
		t.Fatalf("%v", cfg)
	}
	if _, ok := ControlPlaneValues(ControlPlaneSettings{Domain: "example.org"})["openchoreoApi"].(M)["config"].(M)["audit"]; ok {
		t.Fatal("audit enabled without spec.audit.openChoreoAPI")
	}
}
