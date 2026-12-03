package alertnotifier

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// EventAPIVersion is the versioned AEP alert event envelope.
const EventAPIVersion = "aep.aenix.io/alerts/v1"

// Status values of an alert.
const (
	StatusFiring   = "firing"
	StatusResolved = "resolved"
)

// Bounds keep persisted records and vendor payloads small.
const (
	maxField   = 256
	maxSummary = 1024
	maxDetails = 32
	maxDetail  = 1024
)

// Event is one normalized alert state change.
type Event struct {
	Source string `json:"source"`
	Status string `json:"status"`
	// Fingerprint identifies the alert across its lifecycle.
	Fingerprint string `json:"fingerprint"`
	// Occurrence identifies this state change; retries carry the same one.
	Occurrence  string            `json:"occurrence"`
	Tier        string            `json:"tier,omitempty"`
	Project     string            `json:"project,omitempty"`
	Component   string            `json:"component,omitempty"`
	Environment string            `json:"environment,omitempty"`
	Rule        string            `json:"rule"`
	Severity    string            `json:"severity"`
	Summary     string            `json:"summary"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt,omitempty"`
	Details     map[string]string `json:"details,omitempty"`
	// Analyze is the Observer RCA request as received, forwarded to the
	// SRE agent unchanged when RCA is enabled.
	Analyze json.RawMessage `json:"analyze,omitempty"`
}

// At is the time of the state change, used to discard reordered events.
func (e *Event) At() time.Time {
	if e.Status == StatusResolved && !e.EndsAt.IsZero() {
		return e.EndsAt
	}
	return e.StartsAt
}

// ReceiptID is the deterministic receipt of an occurrence: a retry of the
// same state change returns the same receipt.
func ReceiptID(org string, e *Event) string {
	return "rcpt-" + digest(org, e.Source, e.Occurrence)[:32]
}

func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// NormalizeSeverity maps vendor and Prometheus severities to critical,
// error, warning or info; unknown values become warning.
func NormalizeSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical", "crit", "page", "p1", "fatal", "emergency", "alert":
		return "critical"
	case "error", "err", "high", "major", "p2":
		return "error"
	case "info", "informational", "low", "none", "p4", "p5", "notice":
		return "info"
	}
	return "warning"
}

func (e *Event) normalize() error {
	e.Severity = NormalizeSeverity(e.Severity)
	for _, f := range []*string{&e.Tier, &e.Project, &e.Component, &e.Environment, &e.Rule, &e.Fingerprint, &e.Occurrence} {
		*f = clip(*f, maxField)
	}
	e.Summary = clip(e.Summary, maxSummary)
	if e.Summary == "" {
		e.Summary = e.Rule
	}
	if e.Status != StatusFiring && e.Status != StatusResolved {
		return fmt.Errorf("status must be firing or resolved")
	}
	if e.Rule == "" || e.Fingerprint == "" || e.Occurrence == "" {
		return fmt.Errorf("rule, fingerprint and occurrence are required")
	}
	if e.Tier != "" && e.Tier != "nonprod" && e.Tier != "prod" {
		return fmt.Errorf("tier must be nonprod or prod")
	}
	if e.StartsAt.IsZero() {
		return fmt.Errorf("startsAt is required")
	}
	if len(e.Details) > 0 {
		keys := make([]string, 0, len(e.Details))
		for k := range e.Details {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := map[string]string{}
		for _, k := range keys {
			if len(out) == maxDetails {
				break
			}
			out[clip(k, maxField)] = clip(e.Details[k], maxDetail)
		}
		e.Details = out
	}
	return nil
}

// envelope is the AEP v1 event a trusted Observer or adapter sends.
type envelope struct {
	APIVersion   string            `json:"apiVersion"`
	Organization string            `json:"organization"`
	Status       string            `json:"status"`
	Fingerprint  string            `json:"fingerprint"`
	OccurrenceID string            `json:"occurrenceId"`
	Tier         string            `json:"tier"`
	Project      string            `json:"project"`
	Component    string            `json:"component"`
	Environment  string            `json:"environment"`
	Rule         string            `json:"rule"`
	Severity     string            `json:"severity"`
	Summary      string            `json:"summary"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	Details      map[string]string `json:"details"`
}

// analyzeRequest is the OpenChoreo Observer RCA payload (alert router contract).
type analyzeRequest struct {
	Namespace   string `json:"namespace"`
	Project     string `json:"project"`
	Component   string `json:"component"`
	Environment string `json:"environment"`
	Alert       struct {
		ID        string         `json:"id"`
		Value     any            `json:"value"`
		Timestamp string         `json:"timestamp"`
		Rule      map[string]any `json:"rule"`
	} `json:"alert"`
	Meta map[string]any `json:"meta"`
}

// ParseObserver accepts the AEP v1 envelope or the Observer RCA payload,
// which is always a firing alert. org must match the payload's organization.
func ParseObserver(org string, body []byte) (*Event, error) {
	var probe struct {
		APIVersion string `json:"apiVersion"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("invalid JSON")
	}
	if probe.APIVersion != "" {
		if probe.APIVersion != EventAPIVersion {
			return nil, fmt.Errorf("unsupported apiVersion %q", clip(probe.APIVersion, 64))
		}
		var v envelope
		if err := json.Unmarshal(body, &v); err != nil {
			return nil, fmt.Errorf("invalid event: %v", err)
		}
		if v.Organization != org {
			return nil, errWrongOrganization
		}
		e := &Event{Source: "observer", Status: v.Status, Fingerprint: v.Fingerprint, Occurrence: v.OccurrenceID, Tier: v.Tier, Project: v.Project, Component: v.Component, Environment: v.Environment, Rule: v.Rule, Severity: v.Severity, Summary: v.Summary, StartsAt: v.StartsAt, EndsAt: v.EndsAt, Details: v.Details}
		if e.Fingerprint == "" {
			e.Fingerprint = digest(e.Tier, e.Project, e.Component, e.Environment, e.Rule)[:32]
		}
		if e.Occurrence == "" {
			e.Occurrence = digest(e.Fingerprint, e.Status, e.At().UTC().Format(time.RFC3339Nano))[:32]
		}
		return e, e.normalize()
	}
	var a analyzeRequest
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, fmt.Errorf("invalid analyze payload")
	}
	if a.Namespace != org {
		return nil, errWrongOrganization
	}
	name, _ := a.Alert.Rule["name"].(string)
	if a.Project == "" || a.Component == "" || a.Environment == "" || a.Alert.ID == "" || name == "" {
		return nil, fmt.Errorf("invalid analyze payload")
	}
	at, err := time.Parse(time.RFC3339, a.Alert.Timestamp)
	if err != nil {
		return nil, fmt.Errorf("alert.timestamp must be RFC 3339")
	}
	severity, _ := a.Alert.Rule["severity"].(string)
	summary, _ := a.Alert.Rule["description"].(string)
	tier, _ := a.Meta["tier"].(string)
	e := &Event{Source: "observer", Status: StatusFiring, Occurrence: a.Alert.ID, Project: a.Project, Component: a.Component, Environment: a.Environment, Tier: tier, Rule: name, Severity: severity, Summary: summary, StartsAt: at, Analyze: append(json.RawMessage(nil), body...)}
	e.Fingerprint = digest(e.Project, e.Component, e.Environment, e.Rule)[:32]
	e.Details = map[string]string{"value": clip(fmt.Sprint(a.Alert.Value), maxDetail)}
	return e, e.normalize()
}

// alertmanagerMessage is the Alertmanager webhook payload, version 4.
type alertmanagerMessage struct {
	Version string `json:"version"`
	Status  string `json:"status"`
	Alerts  []struct {
		Status       string            `json:"status"`
		Labels       map[string]string `json:"labels"`
		Annotations  map[string]string `json:"annotations"`
		StartsAt     time.Time         `json:"startsAt"`
		EndsAt       time.Time         `json:"endsAt"`
		GeneratorURL string            `json:"generatorURL"`
		Fingerprint  string            `json:"fingerprint"`
	} `json:"alerts"`
}

// MaxAlertmanagerAlerts bounds one webhook delivery.
const MaxAlertmanagerAlerts = 1000

func first(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := m[k]; v != "" {
			return v
		}
	}
	return ""
}

// ParseAlertmanager converts an Alertmanager webhook into events. Alerts
// labelled with another organization are refused as a whole.
func ParseAlertmanager(org string, body []byte) ([]*Event, error) {
	var m alertmanagerMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("invalid Alertmanager payload")
	}
	if m.Version != "4" {
		return nil, fmt.Errorf("unsupported Alertmanager webhook version %q", clip(m.Version, 16))
	}
	if len(m.Alerts) == 0 || len(m.Alerts) > MaxAlertmanagerAlerts {
		return nil, fmt.Errorf("a webhook must carry 1 to %d alerts", MaxAlertmanagerAlerts)
	}
	var out []*Event
	for _, a := range m.Alerts {
		if o := first(a.Labels, "aep_organization", "organization"); o != "" && o != org {
			return nil, errWrongOrganization
		}
		fp := a.Fingerprint
		if fp == "" {
			keys := make([]string, 0, len(a.Labels))
			for k := range a.Labels {
				keys = append(keys, k+"="+a.Labels[k])
			}
			sort.Strings(keys)
			fp = digest(keys...)[:32]
		}
		e := &Event{
			Source: "alertmanager", Status: a.Status, Fingerprint: fp,
			Tier:        first(a.Labels, "aep_tier", "tier"),
			Project:     first(a.Labels, "project", "openchoreo_project", "openchoreo_dev_project"),
			Component:   first(a.Labels, "component", "openchoreo_component", "openchoreo_dev_component"),
			Environment: first(a.Labels, "environment", "openchoreo_environment", "openchoreo_dev_environment"),
			Rule:        a.Labels["alertname"],
			Severity:    a.Labels["severity"],
			Summary:     first(a.Annotations, "summary", "description", "message"),
			StartsAt:    a.StartsAt,
			Details:     map[string]string{},
		}
		if a.Status == StatusResolved {
			e.EndsAt = a.EndsAt
		}
		for k, v := range a.Labels {
			e.Details["label."+k] = v
		}
		if a.GeneratorURL != "" {
			e.Details["generatorURL"] = a.GeneratorURL
		}
		e.Occurrence = digest(fp, e.Status, e.StartsAt.UTC().Format(time.RFC3339Nano), e.EndsAt.UTC().Format(time.RFC3339Nano))[:32]
		if err := e.normalize(); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

var errWrongOrganization = fmt.Errorf("the event names another organization")
