package readapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/alertnotifier"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// alertViewStale is the age after which the notifier's read model is no
// longer trusted; it writes it every 15 seconds.
const alertViewStale = 3 * time.Minute

// WithAlertingNamespaceTemplate selects the namespace of an organization's
// alert notifier; {org} is the organization name.
func WithAlertingNamespaceTemplate(template string) func(*Server) {
	return func(s *Server) { s.alertingNamespaceTemplate = template }
}

// AlertDestinationView is the delivery health of one destination. State is
// healthy, degraded or unknown; unknown is never reported as healthy.
type AlertDestinationView struct {
	Name          string     `json:"name"`
	Type          string     `json:"type"`
	State         string     `json:"state"`
	Pending       int        `json:"pending"`
	Retrying      int        `json:"retrying"`
	Suppressed    int        `json:"suppressed"`
	DeadLetters   int        `json:"deadLetters"`
	LastSuccessAt *time.Time `json:"lastSuccessAt,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
}

// AlertsView answers GET /v1/organizations/{org}/alerts.
type AlertsView struct {
	Organization string                    `json:"organization"`
	Configured   bool                      `json:"configured"`
	Stale        bool                      `json:"stale"`
	UpdatedAt    *time.Time                `json:"updatedAt,omitempty"`
	Conditions   []metav1.Condition        `json:"conditions"`
	Destinations []AlertDestinationView    `json:"destinations"`
	Items        []alertnotifier.AlertView `json:"items"`
	Truncated    bool                      `json:"truncated"`
}

func (s *Server) alerts(w http.ResponseWriter, r *http.Request, org *api.Organization) {
	status := r.URL.Query().Get("status")
	if status != "" && status != alertnotifier.StatusFiring && status != alertnotifier.StatusResolved {
		fail(w, 400, "status must be firing or resolved")
		return
	}
	out := AlertsView{Organization: org.Name, Conditions: []metav1.Condition{}, Destinations: []AlertDestinationView{}, Items: []alertnotifier.AlertView{}}
	for _, t := range []string{"AlertingReady", "AlertDeliveryHealthy"} {
		if c := meta.FindStatusCondition(org.Status.Conditions, t); c != nil {
			out.Conditions = append(out.Conditions, *c)
		}
	}
	if org.Spec.Alerting == nil {
		write(w, 200, out)
		return
	}
	out.Configured = true
	template := s.alertingNamespaceTemplate
	if template == "" {
		template = "aep-{org}"
	}
	cm := &corev1.ConfigMap{}
	err := s.client.Get(r.Context(), types.NamespacedName{Namespace: strings.ReplaceAll(template, "{org}", org.Name), Name: alertnotifier.DefaultViewConfigMap}, cm)
	var view alertnotifier.View
	switch {
	case apierrors.IsNotFound(err):
		out.Stale = true
	case err != nil:
		fail(w, 503, "Alert read model unavailable")
		return
	case cm.Labels[alertnotifier.OrganizationLabel] != org.Name:
		fail(w, 503, "Alert read model ownership mismatch")
		return
	case json.Unmarshal([]byte(cm.Data[alertnotifier.ViewKey]), &view) != nil || view.Organization != org.Name || view.UpdatedAt.IsZero():
		fail(w, 503, "Invalid alert read model")
		return
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if err == nil {
		updated := view.UpdatedAt
		out.UpdatedAt = &updated
		out.Stale = now.Sub(view.UpdatedAt) > alertViewStale
		out.Truncated = view.Truncated
		for _, a := range view.Alerts {
			if status == "" || a.Status == status {
				out.Items = append(out.Items, a)
			}
		}
	}
	reported := map[string]alertnotifier.DestinationView{}
	for _, d := range view.Destinations {
		reported[d.Name] = d
	}
	names := []struct{ name, kind string }{}
	for _, d := range org.Spec.Alerting.Destinations {
		names = append(names, struct{ name, kind string }{d.Name, d.Type})
	}
	if org.Spec.Alerting.RCA != nil && org.Spec.Alerting.RCA.Enabled {
		names = append(names, struct{ name, kind string }{alertnotifier.RCADestination, "rca"})
	}
	for _, n := range names {
		d, ok := reported[n.name]
		v := AlertDestinationView{Name: n.name, Type: n.kind, State: "unknown"}
		if ok && !out.Stale {
			v.State = "degraded"
			if d.Healthy {
				v.State = "healthy"
			}
			v.Pending, v.Retrying, v.Suppressed, v.DeadLetters, v.LastError = d.Pending, d.Retrying, d.Suppressed, d.DeadLetters, d.LastError
			if !d.LastSuccessAt.IsZero() {
				at := d.LastSuccessAt
				v.LastSuccessAt = &at
			}
		}
		out.Destinations = append(out.Destinations, v)
	}
	write(w, 200, out)
}
