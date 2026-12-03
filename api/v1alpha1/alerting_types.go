package v1alpha1

// AlertingSpec declares the organization's on-call delivery (docs/alerting.md).
// The operator runs the aep-alert-notifier chart for it in aep-<org>: an
// authenticated ingest for Observer and Alertmanager webhooks, a durable
// outbox and adapters for PagerDuty Events API v2 and Jira Service
// Management Ops alerts. Delivery never depends on the SRE agent; RCA is one
// optional consumer.
type AlertingSpec struct {
	// Destinations are the paging targets, referenced by name from routes.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	Destinations []AlertDestination `json:"destinations"`
	// Routes select destinations for an alert in order; the first matching
	// route wins unless it sets continue. Without routes every alert goes to
	// every destination with the default grouping.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	Routes []AlertRoute `json:"routes,omitempty"`
	// RCA forwards firing alerts to the organization's SRE agent. Forwarding
	// is best effort and never delays or blocks paging.
	RCA *AlertRCASpec `json:"rca,omitempty"`
}

// AlertDestination is one PagerDuty service or JSM Ops integration.
type AlertDestination struct {
	// Name identifies the destination in routes, status and metrics.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Type is the vendor protocol.
	// +kubebuilder:validation:Enum=pagerduty;jsm
	Type string `json:"type"`
	// CredentialsSecretRef names a Secret in aep-<org> provided by the
	// platform repository: key routing-key (PagerDuty integration key) or
	// api-key (JSM Ops API integration key). The operator never writes it.
	CredentialsSecretRef SecretNameReference `json:"credentialsSecretRef"`
	// Region selects the vendor's service region: us (default) or eu.
	// +kubebuilder:validation:Enum=us;eu
	Region string `json:"region,omitempty"`
	// Endpoint overrides the vendor base URL, for example a regional proxy;
	// PagerDuty posts to <endpoint>/v2/enqueue, JSM to <endpoint>/v2/alerts.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://`
	Endpoint string `json:"endpoint,omitempty"`
}

// AlertRoute selects destinations and the notification policy for alerts.
type AlertRoute struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Match is a conjunction; an empty list matches any value.
	Match AlertMatch `json:"match,omitempty"`
	// Destinations receive the matching alerts.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	Destinations []string `json:"destinations"`
	// GroupBy lists the alert fields that form one incident; alerts that
	// agree on them share one dedup key and one incident, which resolves when
	// the last of them resolves. Default tier, project, component,
	// environment and rule.
	// +kubebuilder:validation:MaxItems=5
	// +listType=set
	// +kubebuilder:validation:items:Enum=tier;project;component;environment;rule
	GroupBy []string `json:"groupBy,omitempty"`
	// RepeatInterval re-sends the trigger of an incident that is still
	// firing, a Go duration between 5m and 168h. Empty sends it once.
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(s|m|h))+$`
	RepeatInterval string `json:"repeatInterval,omitempty"`
	// Suppressions are windows in which new triggers are held; an incident
	// still firing when the window ends is delivered then. Resolutions of
	// delivered incidents are never held.
	// +kubebuilder:validation:MaxItems=16
	Suppressions []AlertSuppression `json:"suppressions,omitempty"`
	// Continue evaluates the following routes after this one matched.
	Continue bool `json:"continue,omitempty"`
}

// AlertMatch filters alerts by their attributes.
type AlertMatch struct {
	// +kubebuilder:validation:MaxItems=2
	// +listType=set
	// +kubebuilder:validation:items:Enum=nonprod;prod
	Tiers []string `json:"tiers,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	Projects []string `json:"projects,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	Environments []string `json:"environments,omitempty"`
	// +kubebuilder:validation:MaxItems=4
	// +listType=set
	// +kubebuilder:validation:items:Enum=critical;error;warning;info
	Severities []string `json:"severities,omitempty"`
}

// AlertSuppression is an absolute window (from/until) or a weekly recurring
// one (weekdays, start, end, timeZone).
type AlertSuppression struct {
	// From and Until bound an absolute window, RFC 3339.
	From  string `json:"from,omitempty"`
	Until string `json:"until,omitempty"`
	// Weekdays on which the recurring window starts; empty means every day.
	// +kubebuilder:validation:MaxItems=7
	// +listType=set
	// +kubebuilder:validation:items:Enum=mon;tue;wed;thu;fri;sat;sun
	Weekdays []string `json:"weekdays,omitempty"`
	// Start and End are HH:MM in TimeZone; an End before Start crosses midnight.
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]$`
	Start string `json:"start,omitempty"`
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]$`
	End string `json:"end,omitempty"`
	// TimeZone is an IANA name; default UTC.
	// +kubebuilder:validation:MaxLength=64
	TimeZone string `json:"timeZone,omitempty"`
}

// AlertRCASpec controls the optional RCA consumer.
type AlertRCASpec struct {
	Enabled bool `json:"enabled"`
}

// DeepCopy returns a copy of in sharing no slices.
func (in *AlertingSpec) DeepCopy() *AlertingSpec {
	if in == nil {
		return nil
	}
	out := *in
	out.Destinations = append([]AlertDestination(nil), in.Destinations...)
	out.Routes = nil
	for _, r := range in.Routes {
		r.Destinations = append([]string(nil), r.Destinations...)
		r.GroupBy = append([]string(nil), r.GroupBy...)
		r.Match.Tiers = append([]string(nil), r.Match.Tiers...)
		r.Match.Projects = append([]string(nil), r.Match.Projects...)
		r.Match.Environments = append([]string(nil), r.Match.Environments...)
		r.Match.Severities = append([]string(nil), r.Match.Severities...)
		var windows []AlertSuppression
		for _, w := range r.Suppressions {
			w.Weekdays = append([]string(nil), w.Weekdays...)
			windows = append(windows, w)
		}
		r.Suppressions = windows
		out.Routes = append(out.Routes, r)
	}
	if in.RCA != nil {
		rca := *in.RCA
		out.RCA = &rca
	}
	return &out
}
