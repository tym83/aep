package readapi

import (
	"encoding/json"
	"net/http"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/audit"
	"github.com/tym83/aep/internal/operator"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// WithAuditNamespace selects the namespace of the audit forwarder status;
// default the compliance namespace.
func WithAuditNamespace(namespace string) func(*Server) {
	return func(s *Server) { s.auditNamespace = namespace }
}

// Audit delivery states. Only healthy means every condition is True for the
// current generation and the forwarder status is fresh.
const (
	AuditNotConfigured = "notConfigured"
	AuditHealthy       = "healthy"
	AuditDegraded      = "degraded"
	AuditUnknown       = "unknown"
)

// AuditConditionView is one audit condition of the Organization.
type AuditConditionView struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observedGeneration"`
	Current            bool   `json:"current"`
}

// AuditStatusView is the audit delivery status of an organization. It
// carries no endpoint, credential or receiver message.
type AuditStatusView struct {
	Organization     string                    `json:"organization"`
	State            string                    `json:"state"`
	Stale            bool                      `json:"stale"`
	Generation       int64                     `json:"generation"`
	ConfigGeneration int64                     `json:"configGeneration,omitempty"`
	UpdatedAt        string                    `json:"updatedAt,omitempty"`
	Suspended        bool                      `json:"suspended,omitempty"`
	Sources          []audit.SourceStatus      `json:"sources"`
	LastEventAt      string                    `json:"lastEventAt,omitempty"`
	Queue            *audit.QueueStatus        `json:"queue,omitempty"`
	Destinations     []audit.DestinationStatus `json:"destinations"`
	Conditions       []AuditConditionView      `json:"conditions"`
}

var auditConditions = []string{operator.AuditSourcesCondition, operator.AuditDestinationsCondition, operator.AuditDeliveryCondition}

func (s *Server) auditStatus(w http.ResponseWriter, r *http.Request, o *api.Organization) {
	view := AuditStatusView{Organization: o.Name, Generation: o.Generation, Sources: []audit.SourceStatus{}, Destinations: []audit.DestinationStatus{}, Conditions: []AuditConditionView{}}
	if o.Spec.Audit == nil {
		view.State = AuditNotConfigured
		write(w, 200, view)
		return
	}
	view.Suspended = o.Spec.Audit.Suspend
	healthy := true
	for _, t := range auditConditions {
		c := meta.FindStatusCondition(o.Status.Conditions, t)
		if c == nil {
			healthy = false
			view.Conditions = append(view.Conditions, AuditConditionView{Type: t, Status: string(metav1.ConditionUnknown), Reason: "NotReported"})
			continue
		}
		current := c.ObservedGeneration == o.Generation
		healthy = healthy && current && c.Status == metav1.ConditionTrue
		view.Conditions = append(view.Conditions, AuditConditionView{Type: t, Status: string(c.Status), Reason: c.Reason, Message: c.Message, ObservedGeneration: c.ObservedGeneration, Current: current})
	}
	ns := s.auditNamespace
	if ns == "" {
		ns = s.complianceNamespace
	}
	cm := &corev1.ConfigMap{}
	err := s.client.Get(r.Context(), types.NamespacedName{Namespace: ns, Name: audit.OrgStatusName(o.Name)}, cm)
	switch {
	case apierrors.IsNotFound(err):
		view.State, view.Stale = AuditUnknown, true
		write(w, 200, view)
		return
	case err != nil:
		fail(w, 503, "audit status unavailable")
		return
	}
	var st audit.OrgStatus
	if json.Unmarshal([]byte(cm.Data[audit.StatusKey]), &st) != nil || (st.UID != "" && st.UID != string(o.UID)) {
		view.State, view.Stale = AuditUnknown, true
		write(w, 200, view)
		return
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	updated, perr := time.Parse(time.RFC3339, st.UpdatedAt)
	view.Stale = perr != nil || now.Sub(updated) > operator.AuditStatusStaleAfter || st.ConfigGeneration < o.Generation
	view.ConfigGeneration, view.UpdatedAt, view.LastEventAt = st.ConfigGeneration, st.UpdatedAt, st.LastEventAt
	if st.Sources != nil {
		view.Sources = st.Sources
	}
	if st.Destinations != nil {
		view.Destinations = st.Destinations
	}
	q := st.Queue
	view.Queue = &q
	switch {
	case view.Stale:
		view.State = AuditUnknown
	case healthy:
		view.State = AuditHealthy
	default:
		view.State = AuditDegraded
	}
	write(w, 200, view)
}
