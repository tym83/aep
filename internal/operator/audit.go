package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/audit"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Audit conditions of an Organization with spec.audit. None of them holds
// the Organization: a SIEM outage is the SIEM's, not the tenant's.
const (
	// AuditDestinationsCondition: the forwarder applies the current
	// configuration and every destination has its Secrets.
	AuditDestinationsCondition = "AuditDestinationsReady"
	// AuditSourcesCondition: every selected source category has a source
	// with a recent heartbeat.
	AuditSourcesCondition = "AuditSourcesReady"
	// AuditDeliveryCondition: every destination delivers without failures,
	// lag or dropped events.
	AuditDeliveryCondition = "AuditDeliveryHealthy"
)

const (
	// DefaultAuditNamespace is the namespace of the shared audit forwarder.
	DefaultAuditNamespace = "aep-system"
	// AuditStatusStaleAfter is the age after which forwarder status is
	// unknown rather than healthy.
	AuditStatusStaleAfter = 2 * time.Minute
	// AuditSourceStaleAfter is the age after which a source heartbeat is
	// stale. Management watches beat at least on every bookmark.
	AuditSourceStaleAfter = 15 * time.Minute
	// AuditLagLimit is the oldest undelivered event age that breaks the
	// five-minute delivery target.
	AuditLagLimit = 5 * time.Minute
	// AuditDropWindow keeps AuditDeliveryHealthy False after events were dropped.
	AuditDropWindow = time.Hour
)

// auditNow is the clock of status freshness checks.
var auditNow = time.Now

type auditError struct{ reason, message string }

func (e *auditError) Error() string { return e.message }

func auditReason(err error) string {
	var failure *auditError
	if errors.As(err, &failure) {
		return failure.reason
	}
	return ""
}

func (o Options) auditNamespace() string { return orDefault(o.AuditNamespace, DefaultAuditNamespace) }

// AuditConfig renders the forwarder configuration of o.
func AuditConfig(o *api.Organization) audit.OrgConfig {
	spec := o.Spec.Audit
	cfg := audit.OrgConfig{Organization: o.Name, UID: string(o.UID), Generation: o.Generation, Suspend: spec.Suspend, Sources: append([]string(nil), spec.Sources...)}
	if len(cfg.Sources) == 0 {
		cfg.Sources = []string{audit.CategoryManagement}
	}
	sort.Strings(cfg.Sources)
	for _, d := range spec.Destinations {
		dc := audit.DestinationConfig{Name: d.Name, Type: d.Type, Endpoint: d.Endpoint, Format: d.Format}
		if d.CredentialsSecretRef != nil {
			dc.CredentialsSecret = d.CredentialsSecretRef.Name
		}
		if d.CABundleSecretRef != nil {
			dc.CABundleSecret = d.CABundleSecretRef.Name
		}
		if d.Splunk != nil {
			dc.Splunk = &audit.SplunkOptions{Index: d.Splunk.Index, Source: d.Splunk.Source, Sourcetype: d.Splunk.Sourcetype, Ack: d.Splunk.Ack}
		}
		if d.Elastic != nil {
			dc.Elastic = &audit.ElasticOptions{DataStream: d.Elastic.DataStream, Pipeline: d.Elastic.Pipeline}
		}
		if d.OpenSearch != nil {
			dc.OpenSearch = &audit.OpenSearchOptions{Index: d.OpenSearch.Index}
		}
		if d.S3 != nil {
			dc.S3 = &audit.S3Options{Bucket: d.S3.Bucket, Prefix: d.S3.Prefix, Region: d.S3.Region}
		}
		cfg.Destinations = append(cfg.Destinations, dc)
	}
	return cfg
}

// auditConfigMap renders the configuration ConfigMap of o.
func auditConfigMap(o *api.Organization, ns string) (*unstructured.Unstructured, error) {
	cfg := AuditConfig(o)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	u := obj("v1", "ConfigMap", ns, audit.OrgConfigName(o.Name), nil)
	u.Object["data"] = M{audit.ConfigKey: string(b)}
	u.SetLabels(map[string]string{audit.OrganizationLabel: o.Name})
	return u, nil
}

// auditStatus reads the forwarder status of the organization. It returns
// nil without error when there is none yet.
func (s *session) auditStatus(ctx context.Context) (*audit.OrgStatus, error) {
	cm, err := s.r.Management.get(ctx, "v1", "configmaps", s.r.Options.auditNamespace(), audit.OrgStatusName(s.o.Name))
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	raw, _, _ := unstructured.NestedString(cm.Object, "data", audit.StatusKey)
	var st audit.OrgStatus
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, &auditError{reason: "StatusUnreadable", message: "the audit forwarder status of the organization is not valid JSON"}
	}
	if st.UID != string(s.o.UID) && st.UID != "" {
		return nil, nil
	}
	return &st, nil
}

// freshStatus returns the forwarder status for the current generation, or
// an error naming why it is unknown.
func (s *session) freshStatus(ctx context.Context) (*audit.OrgStatus, error) {
	st, err := s.auditStatus(ctx)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, &auditError{reason: "StatusUnknown", message: "the audit forwarder has not reported this organization yet"}
	}
	updated, err := time.Parse(time.RFC3339, st.UpdatedAt)
	if err != nil || auditNow().Sub(updated) > AuditStatusStaleAfter {
		return nil, &auditError{reason: "StatusStale", message: "the audit forwarder status is older than " + AuditStatusStaleAfter.String() + "; delivery is unknown"}
	}
	if st.ConfigError != "" {
		return nil, &auditError{reason: "ConfigurationRefused", message: "the audit forwarder refused the configuration: " + st.ConfigError}
	}
	if st.ConfigGeneration < s.o.Generation {
		return nil, pending("waiting for the audit forwarder to apply generation %d (applied %d)", s.o.Generation, st.ConfigGeneration)
	}
	return st, nil
}

// auditDestinations writes the forwarder configuration after checking every
// referenced Secret, then waits until the forwarder applied it and built
// every destination. Without spec.audit it removes the configuration; the
// forwarder keeps the queue on its volume.
func (s *session) auditDestinations(ctx context.Context) error {
	ns := s.r.Options.auditNamespace()
	if s.o.Spec.Audit == nil {
		s.setAuditMessage(AuditDestinationsCondition, "Audit delivery not configured")
		return s.deleteOwnedNamed(ctx, s.r.Management, "v1", "configmaps", ns, audit.OrgConfigName(s.o.Name))
	}
	cm, err := auditConfigMap(s.o, ns)
	if err != nil {
		return &auditError{reason: "InvalidSpec", message: "spec.audit: " + err.Error()}
	}
	var problems []string
	reason := ""
	for _, d := range AuditConfig(s.o).Destinations {
		for _, ref := range []struct{ name, kind string }{{d.CredentialsSecret, "credentials"}, {d.CABundleSecret, "CA bundle"}} {
			if ref.name == "" {
				continue
			}
			secret, err := s.r.Management.get(ctx, "v1", "secrets", ns, ref.name)
			if apierrors.IsNotFound(err) {
				problems, reason = append(problems, fmt.Sprintf("%s: %s Secret %s/%s not found", d.Name, ref.kind, ns, ref.name)), "SecretNotFound"
				continue
			}
			if err != nil {
				return err
			}
			if secret.GetLabels()[audit.OrganizationLabel] != s.o.Name {
				problems, reason = append(problems, fmt.Sprintf("%s: Secret %s/%s lacks label %s=%s", d.Name, ns, ref.name, audit.OrganizationLabel, s.o.Name)), "SecretNotBound"
				continue
			}
			data := map[string][]byte{}
			for k := range secretKeys(secret) {
				data[k] = []byte{1}
			}
			missing := []string{}
			if ref.kind == "CA bundle" {
				if len(data["ca.crt"]) == 0 {
					missing = []string{"ca.crt"}
				}
			} else if d.Type != audit.TypeSyslog && d.Type != audit.TypeOpenSearch {
				missing = d.MissingKeys(data)
			}
			if len(missing) > 0 {
				problems, reason = append(problems, fmt.Sprintf("%s: Secret %s/%s lacks %s", d.Name, ns, ref.name, strings.Join(missing, ", "))), "SecretIncomplete"
			}
		}
	}
	if err := s.r.Management.apply(ctx, s.o, "configmaps", cm); err != nil {
		return err
	}
	if len(problems) > 0 {
		return &auditError{reason: reason, message: strings.Join(problems, "; ")}
	}
	st, err := s.freshStatus(ctx)
	if err != nil {
		return err
	}
	var notReady []string
	for _, d := range st.Destinations {
		if !d.Ready {
			notReady = append(notReady, d.Name)
		}
	}
	if len(notReady) > 0 || len(st.Destinations) != len(s.o.Spec.Audit.Destinations) {
		return &auditError{reason: "DestinationInvalid", message: "the audit forwarder cannot build destination " + strings.Join(notReady, ", ") + " (class config: check endpoint, Secret keys and CA bundle)"}
	}
	s.setAuditMessage(AuditDestinationsCondition, fmt.Sprintf("%d destination(s) configured, generation %d applied", len(st.Destinations), st.ConfigGeneration))
	return nil
}

func secretKeys(u *unstructured.Unstructured) map[string]bool {
	keys := map[string]bool{}
	for _, field := range []string{"data", "stringData"} {
		m, _, _ := unstructured.NestedMap(u.Object, field)
		for k, v := range m {
			if str, ok := v.(string); ok && str != "" {
				keys[k] = true
			}
		}
	}
	return keys
}

// auditSources reports whether every selected source category has a source
// whose heartbeat is recent. A category without any source, or a source
// never seen, is not healthy.
func (s *session) auditSources(ctx context.Context) error {
	if s.o.Spec.Audit == nil {
		s.setAuditMessage(AuditSourcesCondition, "Audit delivery not configured")
		return nil
	}
	st, err := s.freshStatus(ctx)
	if err != nil {
		return err
	}
	var missing, stale, ok []string
	for _, category := range AuditConfig(s.o).Sources {
		var fresh, seen bool
		for _, src := range st.Sources {
			if src.Category != category {
				continue
			}
			seen = true
			if t, err := time.Parse(time.RFC3339, src.LastSeen); err == nil && auditNow().Sub(t) <= AuditSourceStaleAfter {
				fresh = true
				ok = append(ok, src.Name)
			}
		}
		switch {
		case !seen:
			missing = append(missing, category)
		case !fresh:
			stale = append(stale, category)
		}
	}
	if len(missing) > 0 {
		return &auditError{reason: "SourceNotRegistered", message: "no source is registered for " + strings.Join(missing, ", ")}
	}
	if len(stale) > 0 {
		return &auditError{reason: "SourceStale", message: "no heartbeat within " + AuditSourceStaleAfter.String() + " from " + strings.Join(stale, ", ")}
	}
	sort.Strings(ok)
	s.setAuditMessage(AuditSourcesCondition, "Receiving from "+strings.Join(ok, ", "))
	return nil
}

// auditDelivery reports whether every destination delivers: no current
// failure, no event older than the five-minute target, no recent drop.
func (s *session) auditDelivery(ctx context.Context) error {
	if s.o.Spec.Audit == nil {
		s.setAuditMessage(AuditDeliveryCondition, "Audit delivery not configured")
		return nil
	}
	if s.o.Spec.Audit.Suspend {
		return &auditError{reason: "Suspended", message: "spec.audit.suspend stops delivery"}
	}
	st, err := s.freshStatus(ctx)
	if err != nil {
		return err
	}
	now := auditNow()
	var problems []string
	reason := ""
	for _, d := range st.Destinations {
		switch {
		case d.ConsecutiveFailures > 0 && d.LastError != nil:
			problems, reason = append(problems, fmt.Sprintf("%s: failing (%s)", d.Name, d.LastError.Class)), "DeliveryFailing"
		case d.LastDropAt != "" && within(d.LastDropAt, now, AuditDropWindow):
			problems = append(problems, fmt.Sprintf("%s: %d event(s) dropped on queue overflow", d.Name, d.Dropped))
			if reason == "" {
				reason = "BacklogOverflow"
			}
		case d.OldestPendingAt != "" && !within(d.OldestPendingAt, now, AuditLagLimit):
			problems = append(problems, fmt.Sprintf("%s: %d event(s) older than %s", d.Name, d.Backlog, AuditLagLimit))
			if reason == "" {
				reason = "DeliveryLagging"
			}
		}
	}
	if len(problems) > 0 {
		return &auditError{reason: reason, message: strings.Join(problems, "; ")}
	}
	s.setAuditMessage(AuditDeliveryCondition, fmt.Sprintf("%d destination(s) delivering", len(st.Destinations)))
	return nil
}

func within(stamp string, now time.Time, d time.Duration) bool {
	t, err := time.Parse(time.RFC3339Nano, stamp)
	return err == nil && now.Sub(t) <= d
}

// cleanupAudit removes the forwarder configuration of a deleted
// Organization. The queue stays on the forwarder volume.
func (s *session) cleanupAudit(ctx context.Context) error {
	return s.deleteOwnedNamed(ctx, s.r.Management, "v1", "configmaps", s.r.Options.auditNamespace(), audit.OrgConfigName(s.o.Name))
}

func (s *session) setAuditMessage(condition, message string) {
	if s.auditMessages == nil {
		s.auditMessages = map[string]string{}
	}
	s.auditMessages[condition] = message
}

// auditStepMessage returns the success message of one audit condition.
func (s *session) auditStepMessage(condition string) func() string {
	return func() string { return s.auditMessages[condition] }
}

// auditStepReason is NotConfigured without spec.audit.
func (s *session) auditStepReason() string {
	if s.o.Spec.Audit == nil {
		return "NotConfigured"
	}
	return ""
}
