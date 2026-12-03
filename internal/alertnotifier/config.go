// Package alertnotifier delivers organization alerts to on-call vendors.
//
// Senders (an OpenChoreo Observer, the platform alert router or any
// Alertmanager) post firing and resolved events to an authenticated,
// versioned ingest. Every accepted event is persisted in a group record
// before the sender gets 2xx; a dispatcher then delivers each group's
// lifecycle (trigger, repeat, resolve) to PagerDuty Events API v2 or Jira
// Service Management Ops alerts with one stable dedup key, bounded retries
// with jittered backoff and Retry-After, per-destination isolation and a
// dead-letter state. RCA forwarding is an optional, independent consumer.
package alertnotifier

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
)

// Destination types.
const (
	TypePagerDuty = "pagerduty"
	TypeJSM       = "jsm"
	// RCADestination names the RCA consumer in group deliveries.
	RCADestination = "rca"
)

// Secret keys of destination credentials and of the ingest Secret.
const (
	PagerDutyKey = "routing-key"
	JSMKey       = "api-key"
	// IngestTokenKey authenticates Alertmanager webhooks (bearer token).
	IngestTokenKey = "token"
	// IngestHMACKey signs Observer webhooks (X-AEP-Signature).
	IngestHMACKey = "hmac"
	// The *-previous keys stay valid during a rotation.
	IngestTokenPreviousKey = "token-previous"
	IngestHMACPreviousKey  = "hmac-previous"
)

// DefaultGroupBy are the fields forming one incident when a route sets none.
var DefaultGroupBy = []string{"tier", "project", "component", "environment", "rule"}

// Config is the notifier configuration rendered by the chart.
type Config struct {
	Organization string `json:"organization"`
	// Namespace holds the state ConfigMaps; default the pod namespace.
	Namespace string `json:"namespace,omitempty"`
	// IngestSecret names the Secret with the ingest token and HMAC keys.
	IngestSecret string              `json:"ingestSecret"`
	Destinations []DestinationConfig `json:"destinations"`
	Routes       []api.AlertRoute    `json:"routes,omitempty"`
	RCA          RCAConfig           `json:"rca,omitempty"`
	// TrustedServiceAccounts may post with a projected service account
	// token (TokenReview), e.g. system:serviceaccount:aep-system:aep-mcp-alert-router.
	TrustedServiceAccounts []string `json:"trustedServiceAccounts,omitempty"`
	// TokenAudience is the audience such tokens must carry.
	TokenAudience string `json:"tokenAudience,omitempty"`
	// ViewConfigMap is the read model the read API serves.
	ViewConfigMap string `json:"viewConfigMap,omitempty"`
}

// DestinationConfig is one vendor target.
type DestinationConfig struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Secret   string `json:"secret"`
	Region   string `json:"region,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

// RCAConfig enables forwarding to the SRE agent.
type RCAConfig struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url,omitempty"`
}

// DefaultViewConfigMap is the read model ConfigMap name.
const DefaultViewConfigMap = "alert-notifier-view"

// Validate checks the configuration and fills defaults.
func (c *Config) Validate() error {
	if c.Organization == "" || c.IngestSecret == "" {
		return fmt.Errorf("organization and ingestSecret are required")
	}
	if c.ViewConfigMap == "" {
		c.ViewConfigMap = DefaultViewConfigMap
	}
	if len(c.Destinations) == 0 {
		return fmt.Errorf("at least one destination is required")
	}
	names := map[string]bool{}
	for _, d := range c.Destinations {
		if d.Name == "" || d.Name == RCADestination || names[d.Name] {
			return fmt.Errorf("destination name %q is empty, reserved or duplicate", d.Name)
		}
		names[d.Name] = true
		if d.Type != TypePagerDuty && d.Type != TypeJSM {
			return fmt.Errorf("destination %s: type must be pagerduty or jsm", d.Name)
		}
		if d.Secret == "" {
			return fmt.Errorf("destination %s: secret is required", d.Name)
		}
		if _, err := d.BaseURL(); err != nil {
			return fmt.Errorf("destination %s: %w", d.Name, err)
		}
	}
	for _, r := range c.Routes {
		if err := ValidateRoute(r, names); err != nil {
			return err
		}
	}
	if c.RCA.Enabled {
		if err := httpURL(c.RCA.URL); err != nil {
			return fmt.Errorf("rca.url: %w", err)
		}
	}
	return nil
}

// ValidateRoute checks a route against the destination names.
func ValidateRoute(r api.AlertRoute, destinations map[string]bool) error {
	if r.Name == "" || len(r.Destinations) == 0 {
		return fmt.Errorf("route %q needs a name and destinations", r.Name)
	}
	for _, d := range r.Destinations {
		if !destinations[d] {
			return fmt.Errorf("route %s names unknown destination %s", r.Name, d)
		}
	}
	for _, g := range r.GroupBy {
		if !slices.Contains(DefaultGroupBy, g) {
			return fmt.Errorf("route %s: groupBy %s is not one of %s", r.Name, g, strings.Join(DefaultGroupBy, ", "))
		}
	}
	if r.RepeatInterval != "" {
		d, err := time.ParseDuration(r.RepeatInterval)
		if err != nil || d < 5*time.Minute || d > 168*time.Hour {
			return fmt.Errorf("route %s: repeatInterval must be a duration between 5m and 168h", r.Name)
		}
	}
	for i, w := range r.Suppressions {
		if _, err := parseWindow(w); err != nil {
			return fmt.Errorf("route %s suppression %d: %w", r.Name, i, err)
		}
	}
	return nil
}

func httpURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must be an HTTP(S) URL without credentials, query or fragment")
	}
	return nil
}

// BaseURL is the vendor API base of d.
func (d DestinationConfig) BaseURL() (string, error) {
	if d.Endpoint != "" {
		if err := httpURL(d.Endpoint); err != nil {
			return "", fmt.Errorf("endpoint %w", err)
		}
		return strings.TrimRight(d.Endpoint, "/"), nil
	}
	eu := d.Region == "eu"
	if d.Region != "" && d.Region != "us" && !eu {
		return "", fmt.Errorf("region must be us or eu")
	}
	switch {
	case d.Type == TypePagerDuty && eu:
		return "https://events.eu.pagerduty.com", nil
	case d.Type == TypePagerDuty:
		return "https://events.pagerduty.com", nil
	case eu:
		return "https://api.eu.atlassian.com/jsm/ops/integration", nil
	}
	return "https://api.atlassian.com/jsm/ops/integration", nil
}

// SecretKey is the credential key of the destination type.
func (d DestinationConfig) SecretKey() string {
	if d.Type == TypeJSM {
		return JSMKey
	}
	return PagerDutyKey
}

// routes returns the effective routes: the configured ones, or one route
// sending every alert to every destination.
func (c *Config) routes() []api.AlertRoute {
	if len(c.Routes) > 0 {
		return c.Routes
	}
	all := api.AlertRoute{Name: "default"}
	for _, d := range c.Destinations {
		all.Destinations = append(all.Destinations, d.Name)
	}
	return []api.AlertRoute{all}
}

// Match returns the routes an event takes, in order.
func (c *Config) Match(e *Event) []api.AlertRoute {
	var out []api.AlertRoute
	for _, r := range c.routes() {
		m := r.Match
		if matchAny(m.Tiers, e.Tier) && matchAny(m.Projects, e.Project) && matchAny(m.Environments, e.Environment) && matchAny(m.Severities, e.Severity) {
			out = append(out, r)
			if !r.Continue {
				break
			}
		}
	}
	return out
}

func matchAny(values []string, v string) bool { return len(values) == 0 || slices.Contains(values, v) }

// window is a parsed suppression.
type window struct {
	from, until time.Time
	weekdays    []time.Weekday
	start, end  int // minutes after midnight
	loc         *time.Location
	recurring   bool
}

var weekdays = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

func parseWindow(s api.AlertSuppression) (window, error) {
	var w window
	if s.From != "" || s.Until != "" {
		if s.Start != "" || s.End != "" {
			return w, fmt.Errorf("absolute and recurring fields cannot be combined")
		}
		var err error
		if w.from, err = time.Parse(time.RFC3339, s.From); err != nil {
			return w, fmt.Errorf("from: %v", err)
		}
		if w.until, err = time.Parse(time.RFC3339, s.Until); err != nil {
			return w, fmt.Errorf("until: %v", err)
		}
		if !w.until.After(w.from) {
			return w, fmt.Errorf("until must be after from")
		}
		return w, nil
	}
	clock := func(v string) (int, error) {
		t, err := time.Parse("15:04", v)
		if err != nil {
			return 0, fmt.Errorf("time %q must be HH:MM", v)
		}
		return t.Hour()*60 + t.Minute(), nil
	}
	var err error
	if w.start, err = clock(s.Start); err != nil {
		return w, err
	}
	if w.end, err = clock(s.End); err != nil {
		return w, err
	}
	if w.start == w.end {
		return w, fmt.Errorf("start and end must differ")
	}
	w.loc = time.UTC
	if s.TimeZone != "" {
		if w.loc, err = time.LoadLocation(s.TimeZone); err != nil {
			return w, fmt.Errorf("timeZone: %v", err)
		}
	}
	for _, d := range s.Weekdays {
		wd, ok := weekdays[d]
		if !ok {
			return w, fmt.Errorf("weekday %q", d)
		}
		w.weekdays = append(w.weekdays, wd)
	}
	w.recurring = true
	return w, nil
}

// activeUntil reports whether now is inside w and when that occurrence ends.
func (w window) activeUntil(now time.Time) (time.Time, bool) {
	if !w.recurring {
		if !now.Before(w.from) && now.Before(w.until) {
			return w.until, true
		}
		return time.Time{}, false
	}
	local := now.In(w.loc)
	// The occurrence may have started today or, crossing midnight, yesterday.
	for _, back := range []int{0, 1} {
		day := local.AddDate(0, 0, -back)
		if len(w.weekdays) > 0 && !slices.Contains(w.weekdays, day.Weekday()) {
			continue
		}
		midnight := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, w.loc)
		start := midnight.Add(time.Duration(w.start) * time.Minute)
		end := midnight.Add(time.Duration(w.end) * time.Minute)
		if w.end < w.start {
			end = end.AddDate(0, 0, 1)
		}
		if !local.Before(start) && local.Before(end) {
			return end, true
		}
	}
	return time.Time{}, false
}

// suppressedUntil returns the end of the latest active suppression window of
// r at now, or zero when none is active.
func suppressedUntil(r api.AlertRoute, now time.Time) time.Time {
	var until time.Time
	for _, s := range r.Suppressions {
		w, err := parseWindow(s)
		if err != nil {
			continue
		}
		if end, ok := w.activeUntil(now); ok && end.After(until) {
			until = end
		}
	}
	return until
}
