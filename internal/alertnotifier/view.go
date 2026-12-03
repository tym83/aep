package alertnotifier

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ViewKey is the data key of the read model ConfigMap.
const ViewKey = "view.json"

// ViewVersion versions the read model.
const ViewVersion = "aep.aenix.io/alerts-view/v1"

// MaxViewAlerts bounds the alerts kept in the read model.
const MaxViewAlerts = 200

// View is the read model the read API serves: destination health and the
// most recent incidents. It never contains credentials.
type View struct {
	Version      string            `json:"version"`
	Organization string            `json:"organization"`
	UpdatedAt    time.Time         `json:"updatedAt"`
	Destinations []DestinationView `json:"destinations"`
	Alerts       []AlertView       `json:"alerts"`
	// Truncated is true when more incidents exist than the view keeps.
	Truncated bool `json:"truncated"`
}

// DestinationView is the delivery health of one destination.
type DestinationView struct {
	Name string `json:"name"`
	Type string `json:"type"`
	// Healthy is false while deliveries retry or sit in the dead letter state.
	Healthy       bool      `json:"healthy"`
	Pending       int       `json:"pending"`
	Retrying      int       `json:"retrying"`
	Suppressed    int       `json:"suppressed"`
	DeadLetters   int       `json:"deadLetters"`
	LastSuccessAt time.Time `json:"lastSuccessAt,omitempty"`
	LastError     string    `json:"lastError,omitempty"`
}

// AlertView is one incident.
type AlertView struct {
	DedupKey    string                  `json:"dedupKey"`
	Route       string                  `json:"route"`
	Status      string                  `json:"status"`
	Severity    string                  `json:"severity"`
	Summary     string                  `json:"summary"`
	Labels      map[string]string       `json:"labels"`
	Firing      int                     `json:"firing"`
	FiringSince time.Time               `json:"firingSince,omitempty"`
	ResolvedAt  time.Time               `json:"resolvedAt,omitempty"`
	UpdatedAt   time.Time               `json:"updatedAt"`
	Deliveries  map[string]DeliveryView `json:"deliveries"`
}

// DeliveryView is the state of one destination of an incident.
type DeliveryView struct {
	State       string    `json:"state"`
	Action      string    `json:"action,omitempty"`
	Attempts    int       `json:"attempts,omitempty"`
	LastError   string    `json:"lastError,omitempty"`
	VendorRef   string    `json:"vendorRef,omitempty"`
	SentAt      time.Time `json:"sentAt,omitempty"`
	NextAttempt time.Time `json:"nextAttempt,omitempty"`
}

// BuildView summarizes groups at now.
func BuildView(cfg *Config, groups []*Group, now time.Time) View {
	v := View{Version: ViewVersion, Organization: cfg.Organization, UpdatedAt: now.UTC(), Alerts: []AlertView{}}
	health := map[string]*DestinationView{}
	order := []string{}
	for _, d := range cfg.Destinations {
		health[d.Name] = &DestinationView{Name: d.Name, Type: d.Type, Healthy: true}
		order = append(order, d.Name)
	}
	if cfg.RCA.Enabled {
		health[RCADestination] = &DestinationView{Name: RCADestination, Type: "rca", Healthy: true}
		order = append(order, RCADestination)
	}
	sort.Slice(groups, func(i, j int) bool {
		if (groups[i].Status == StatusFiring) != (groups[j].Status == StatusFiring) {
			return groups[i].Status == StatusFiring
		}
		return groups[i].UpdatedAt.After(groups[j].UpdatedAt)
	})
	for _, g := range groups {
		a := AlertView{DedupKey: g.DedupKey, Route: g.Route, Status: g.Status, Severity: g.Severity, Summary: g.Summary, Labels: g.Labels, Firing: firingCount(g), FiringSince: g.FiringSince, ResolvedAt: g.ResolvedAt, UpdatedAt: g.UpdatedAt, Deliveries: map[string]DeliveryView{}}
		for name, d := range g.Deliveries {
			state := d.State(now)
			action := d.Desired
			if !d.due() {
				action = d.Sent
			}
			a.Deliveries[name] = DeliveryView{State: state, Action: action, Attempts: d.Attempts, LastError: d.LastError, VendorRef: d.VendorRef, SentAt: d.SentAt, NextAttempt: d.NextAttempt}
			h := health[name]
			if h == nil {
				continue
			}
			switch state {
			case "dead":
				h.DeadLetters++
			case "retrying":
				h.Retrying++
			case "suppressed":
				h.Suppressed++
			case "pending", "confirming":
				h.Pending++
			}
			if d.SentAt.After(h.LastSuccessAt) {
				h.LastSuccessAt = d.SentAt
			}
			if d.LastError != "" && (state == "dead" || state == "retrying") {
				h.LastError = d.LastError
			}
		}
		if len(v.Alerts) < MaxViewAlerts {
			v.Alerts = append(v.Alerts, a)
		} else {
			v.Truncated = true
		}
	}
	for _, name := range order {
		h := health[name]
		h.Healthy = h.DeadLetters == 0 && h.Retrying == 0
		v.Destinations = append(v.Destinations, *h)
	}
	return v
}

// WriteView stores the read model and refreshes the gauges.
func (n *Notifier) WriteView(ctx context.Context) error {
	groups, err := n.Store.List(ctx)
	if err != nil {
		return err
	}
	view := BuildView(n.Config, groups, n.now())
	n.metrics.setView(view)
	data, err := json.Marshal(view)
	if err != nil {
		return err
	}
	cms := n.Client.CoreV1().ConfigMaps(n.Config.Namespace)
	cm, err := cms.Get(ctx, n.Config.ViewConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: n.Config.ViewConfigMap, Namespace: n.Config.Namespace, Labels: map[string]string{OrganizationLabel: n.Config.Organization}}, Data: map[string]string{ViewKey: string(data)}}
		_, err = cms.Create(ctx, cm, metav1.CreateOptions{FieldManager: "aep-alert-notifier"})
		return err
	}
	if err != nil {
		return err
	}
	cm.Data = map[string]string{ViewKey: string(data)}
	if cm.Labels == nil {
		cm.Labels = map[string]string{}
	}
	cm.Labels[OrganizationLabel] = n.Config.Organization
	_, err = cms.Update(ctx, cm, metav1.UpdateOptions{FieldManager: "aep-alert-notifier"})
	return err
}

// metrics are Prometheus counters and gauges in text format.
type metrics struct {
	mu         sync.Mutex
	ingested   map[[2]string]int
	deliveries map[[2]string]int
	view       *View
}

func (m *metrics) ingest(source, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ingested == nil {
		m.ingested = map[[2]string]int{}
	}
	m.ingested[[2]string{source, result}]++
}

func (m *metrics) observe(destination string, r Result) {
	result := "failed"
	switch {
	case r.Done:
		result = "delivered"
	case r.Pending != "":
		result = "pending"
	case r.Status == http.StatusTooManyRequests:
		result = "throttled"
	case r.Permanent:
		result = "rejected"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deliveries == nil {
		m.deliveries = map[[2]string]int{}
	}
	m.deliveries[[2]string{destination, result}]++
}

func (m *metrics) setView(v View) {
	m.mu.Lock()
	m.view = &v
	m.mu.Unlock()
}

// ServeMetrics writes the metrics in Prometheus text format.
func (n *Notifier) ServeMetrics(w http.ResponseWriter, _ *http.Request) {
	m := &n.metrics
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	b.WriteString("# TYPE aep_alert_notifier_ingested_total counter\n")
	for _, k := range sortedKeys(m.ingested) {
		fmt.Fprintf(&b, "aep_alert_notifier_ingested_total{source=%q,result=%q} %d\n", k[0], k[1], m.ingested[k])
	}
	b.WriteString("# TYPE aep_alert_notifier_deliveries_total counter\n")
	for _, k := range sortedKeys(m.deliveries) {
		fmt.Fprintf(&b, "aep_alert_notifier_deliveries_total{destination=%q,result=%q} %d\n", k[0], k[1], m.deliveries[k])
	}
	if m.view != nil {
		b.WriteString("# TYPE aep_alert_notifier_backlog gauge\n# TYPE aep_alert_notifier_dead_letters gauge\n# TYPE aep_alert_notifier_destination_healthy gauge\n")
		for _, d := range m.view.Destinations {
			fmt.Fprintf(&b, "aep_alert_notifier_backlog{destination=%q} %d\n", d.Name, d.Pending+d.Retrying+d.Suppressed)
			fmt.Fprintf(&b, "aep_alert_notifier_dead_letters{destination=%q} %d\n", d.Name, d.DeadLetters)
			healthy := 0
			if d.Healthy {
				healthy = 1
			}
			fmt.Fprintf(&b, "aep_alert_notifier_destination_healthy{destination=%q} %d\n", d.Name, healthy)
		}
		firing := 0
		for _, a := range m.view.Alerts {
			if a.Status == StatusFiring {
				firing++
			}
		}
		fmt.Fprintf(&b, "# TYPE aep_alert_notifier_firing_incidents gauge\naep_alert_notifier_firing_incidents %d\n", firing)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = w.Write([]byte(b.String()))
}

func sortedKeys(m map[[2]string]int) [][2]string {
	keys := make([][2]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+"\x00"+keys[i][1] < keys[j][0]+"\x00"+keys[j][1] })
	return keys
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
