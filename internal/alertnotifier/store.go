package alertnotifier

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Labels of the state ConfigMaps.
const (
	GroupLabel        = "aep.aenix.io/alert-group"
	OrganizationLabel = "aep.aenix.io/alert-organization"
	groupKey          = "group.json"
	maxReceipts       = 64
	maxMembers        = 256
	// Member tombstones and settled groups are kept this long, so late or
	// reordered events are recognized and the read model shows history.
	retention = 72 * time.Hour
)

// Actions sent to a destination.
const (
	ActionTrigger = "trigger"
	ActionResolve = "resolve"
)

// Group is the persisted incident of one route and grouping key.
type Group struct {
	DedupKey string            `json:"dedupKey"`
	Route    string            `json:"route"`
	Labels   map[string]string `json:"labels"`
	Status   string            `json:"status"`
	Severity string            `json:"severity"`
	Summary  string            `json:"summary"`
	// Sample is the latest firing event, the source of vendor payloads.
	Sample      Event                `json:"sample"`
	Members     map[string]*Member   `json:"members"`
	Receipts    []string             `json:"receipts,omitempty"`
	Deliveries  map[string]*Delivery `json:"deliveries"`
	FiringSince time.Time            `json:"firingSince,omitempty"`
	ResolvedAt  time.Time            `json:"resolvedAt,omitempty"`
	CreatedAt   time.Time            `json:"createdAt"`
	UpdatedAt   time.Time            `json:"updatedAt"`
}

// Member is one alert of a group.
type Member struct {
	Status    string    `json:"status"`
	ChangedAt time.Time `json:"changedAt"`
}

// Delivery is the outbox entry of one destination of a group.
type Delivery struct {
	// Desired is the action the destination should have received last;
	// Generation increments with every new action or repeat.
	Desired    string `json:"desired,omitempty"`
	Generation int    `json:"generation"`
	// Sent and SentGeneration record the last action the vendor accepted.
	Sent           string    `json:"sent,omitempty"`
	SentGeneration int       `json:"sentGeneration"`
	SentAt         time.Time `json:"sentAt,omitempty"`
	Attempts       int       `json:"attempts,omitempty"`
	NextAttempt    time.Time `json:"nextAttempt,omitempty"`
	LastError      string    `json:"lastError,omitempty"`
	LastStatus     int       `json:"lastStatus,omitempty"`
	// Dead marks a dead letter: no more attempts until the credentials
	// change (CredentialVersion) or a new action arrives.
	Dead              bool   `json:"dead,omitempty"`
	CredentialVersion string `json:"credentialVersion,omitempty"`
	// Pending is an asynchronous vendor request (JSM) awaiting its status.
	Pending      string    `json:"pending,omitempty"`
	PendingSince time.Time `json:"pendingSince,omitempty"`
	// VendorRef is the vendor's identifier of the incident.
	VendorRef       string    `json:"vendorRef,omitempty"`
	SuppressedUntil time.Time `json:"suppressedUntil,omitempty"`
}

// due reports whether d has work.
func (d *Delivery) due() bool {
	return d.Desired != "" && (d.Desired != d.Sent || d.Generation != d.SentGeneration)
}

// State is the presentation state of a delivery.
func (d *Delivery) State(now time.Time) string {
	switch {
	case d.Dead:
		return "dead"
	case !d.due():
		if d.Sent == "" {
			return "none"
		}
		return "delivered"
	case d.SuppressedUntil.After(now):
		return "suppressed"
	case d.Pending != "":
		return "confirming"
	case d.Attempts > 0:
		return "retrying"
	}
	return "pending"
}

// groupValues are the values of the grouping fields of e.
func groupValues(r api.AlertRoute, e *Event) map[string]string {
	by := r.GroupBy
	if len(by) == 0 {
		by = DefaultGroupBy
	}
	values := map[string]string{}
	for _, f := range by {
		switch f {
		case "tier":
			values[f] = e.Tier
		case "project":
			values[f] = e.Project
		case "component":
			values[f] = e.Component
		case "environment":
			values[f] = e.Environment
		case "rule":
			values[f] = e.Rule
		}
	}
	return values
}

// DedupKey is the stable vendor dedup key and alias of a group.
func DedupKey(org string, r api.AlertRoute, values map[string]string) string {
	keys := make([]string, 0, len(values))
	for k, v := range values {
		keys = append(keys, k+"="+v)
	}
	slices.Sort(keys)
	return "aep-" + org + "-" + digest(append([]string{org, r.Name}, keys...)...)[:24]
}

func configMapName(dedupKey string) string { return "alert-" + digest(dedupKey)[:40] }

// apply records e in g for route r and destinations; it returns whether
// anything changed. Transitions are idempotent, so a retried event leaves
// the group unchanged and no second delivery is scheduled.
func (g *Group) apply(e *Event, r api.AlertRoute, destinations []string, now time.Time) bool {
	receipt := e.Source + "/" + e.Occurrence
	if slices.Contains(g.Receipts, receipt) {
		return false
	}
	g.Receipts = append(g.Receipts, receipt)
	if len(g.Receipts) > maxReceipts {
		g.Receipts = g.Receipts[len(g.Receipts)-maxReceipts:]
	}
	g.UpdatedAt = now
	m := g.Members[e.Fingerprint]
	if m != nil && e.At().Before(m.ChangedAt) {
		// A reordered event older than the member's last change.
		return true
	}
	if m != nil && m.Status == e.Status {
		if e.Status == StatusFiring {
			g.Sample = *e
		}
		return true
	}
	if m == nil {
		if e.Status == StatusResolved {
			// A resolution of an alert this group never saw firing: keep a
			// tombstone so a late firing of the same occurrence is ignored.
			g.Members[e.Fingerprint] = &Member{Status: StatusResolved, ChangedAt: e.At()}
			return true
		}
		if len(g.Members) >= maxMembers {
			g.pruneMembers(now)
		}
		m = &Member{}
		g.Members[e.Fingerprint] = m
	}
	m.Status, m.ChangedAt = e.Status, e.At()
	if e.Status == StatusFiring {
		g.Sample = *e
	}
	firing := false
	severity := ""
	for _, member := range g.Members {
		firing = firing || member.Status == StatusFiring
	}
	if e.Status == StatusFiring {
		severity = e.Severity
		if rank(g.Severity) < rank(severity) || g.Status != StatusFiring {
			g.Severity = severity
		}
		g.Summary = e.Summary
	}
	switch {
	case firing && g.Status != StatusFiring:
		g.Status, g.FiringSince, g.ResolvedAt = StatusFiring, e.At(), time.Time{}
		for _, name := range destinations {
			g.want(name, ActionTrigger, now)
		}
	case !firing && g.Status == StatusFiring:
		g.Status, g.ResolvedAt = StatusResolved, e.At()
		for name, d := range g.Deliveries {
			if name == RCADestination {
				continue
			}
			if d.Sent == ActionTrigger {
				g.want(name, ActionResolve, now)
			} else {
				// Nothing reached the vendor: cancel the trigger instead of
				// opening and closing an incident.
				d.Desired, d.Attempts, d.LastError, d.Dead, d.Pending, d.SuppressedUntil = "", 0, "", false, "", time.Time{}
			}
		}
	}
	return true
}

func (g *Group) want(name, action string, now time.Time) {
	d := g.Deliveries[name]
	if d == nil {
		d = &Delivery{}
		g.Deliveries[name] = d
	}
	d.Desired = action
	d.Generation++
	d.Attempts, d.NextAttempt, d.Dead, d.LastError, d.SuppressedUntil = 0, now, false, "", time.Time{}
	if d.Pending != "" && action == ActionResolve {
		// A resolve supersedes an unconfirmed create; the close by alias
		// works whatever became of it.
		d.Pending = ""
	}
}

func (g *Group) pruneMembers(now time.Time) {
	for fp, m := range g.Members {
		if m.Status == StatusResolved && now.Sub(m.ChangedAt) > time.Hour {
			delete(g.Members, fp)
		}
	}
}

func rank(severity string) int {
	return map[string]int{"info": 1, "warning": 2, "error": 3, "critical": 4}[severity]
}

// settled reports whether g needs no more work and may be collected.
func (g *Group) settled(now time.Time) bool {
	if g.Status == StatusFiring || now.Sub(g.UpdatedAt) < retention {
		return false
	}
	for _, d := range g.Deliveries {
		if d.due() && !d.Dead {
			return false
		}
	}
	return true
}

// Store persists groups as ConfigMaps in the notifier namespace.
type Store struct {
	Client       kubernetes.Interface
	Namespace    string
	Organization string
}

func (s *Store) selector() string {
	return GroupLabel + "=true," + OrganizationLabel + "=" + s.Organization
}

// List returns every group with its ConfigMap resource version.
func (s *Store) List(ctx context.Context) ([]*Group, error) {
	list, err := s.Client.CoreV1().ConfigMaps(s.Namespace).List(ctx, metav1.ListOptions{LabelSelector: s.selector()})
	if err != nil {
		return nil, err
	}
	var out []*Group
	for i := range list.Items {
		g := &Group{}
		if json.Unmarshal([]byte(list.Items[i].Data[groupKey]), g) != nil || g.DedupKey == "" {
			continue
		}
		out = append(out, g)
	}
	return out, nil
}

// Update reads the group of dedupKey (a new one when absent), applies fn
// and writes it with optimistic concurrency, retrying on conflicts. fn
// returns false to skip the write.
func (s *Store) Update(ctx context.Context, dedupKey string, fn func(g *Group, created bool) bool) error {
	name := configMapName(dedupKey)
	cms := s.Client.CoreV1().ConfigMaps(s.Namespace)
	for attempt := 0; attempt < 8; attempt++ {
		cm, err := cms.Get(ctx, name, metav1.GetOptions{})
		created := apierrors.IsNotFound(err)
		if err != nil && !created {
			return err
		}
		g := &Group{}
		if created {
			cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace, Labels: map[string]string{GroupLabel: "true", OrganizationLabel: s.Organization}}}
		} else if err = json.Unmarshal([]byte(cm.Data[groupKey]), g); err != nil || g.DedupKey != dedupKey {
			return fmt.Errorf("group record %s is corrupt or belongs to another key", name)
		}
		if g.Members == nil {
			g.Members = map[string]*Member{}
		}
		if g.Deliveries == nil {
			g.Deliveries = map[string]*Delivery{}
		}
		if !fn(g, created) {
			return nil
		}
		data, err := json.Marshal(g)
		if err != nil {
			return err
		}
		cm.Data = map[string]string{groupKey: string(data)}
		if created {
			_, err = cms.Create(ctx, cm, metav1.CreateOptions{FieldManager: "aep-alert-notifier"})
		} else {
			_, err = cms.Update(ctx, cm, metav1.UpdateOptions{FieldManager: "aep-alert-notifier"})
		}
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			continue
		}
		return err
	}
	return fmt.Errorf("group %s: too many concurrent updates", name)
}

// Delete removes a settled group.
func (s *Store) Delete(ctx context.Context, dedupKey string) error {
	err := s.Client.CoreV1().ConfigMaps(s.Namespace).Delete(ctx, configMapName(dedupKey), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Record persists e for every route it takes. It returns the dedup keys
// and whether the event was a duplicate in all of them.
func (n *Notifier) Record(ctx context.Context, e *Event) (keys []string, duplicate bool, err error) {
	now := n.now()
	duplicate = true
	for _, r := range n.Config.Match(e) {
		values := groupValues(r, e)
		key := DedupKey(n.Config.Organization, r, values)
		destinations := append([]string(nil), r.Destinations...)
		if n.Config.RCA.Enabled {
			destinations = append(destinations, RCADestination)
		}
		err = n.Store.Update(ctx, key, func(g *Group, created bool) bool {
			if created {
				g.DedupKey, g.Route, g.Labels, g.CreatedAt = key, r.Name, values, now
			}
			before := len(g.Receipts) > 0 && slices.Contains(g.Receipts, e.Source+"/"+e.Occurrence)
			changed := g.apply(e, r, destinations, now)
			duplicate = duplicate && before
			return changed
		})
		if err != nil {
			return nil, false, err
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		duplicate = false
	}
	n.wake()
	return keys, duplicate, nil
}

func routeByName(c *Config, name string) (api.AlertRoute, bool) {
	for _, r := range c.routes() {
		if r.Name == name {
			return r, true
		}
	}
	return api.AlertRoute{}, false
}

func trimError(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	return clip(s, 512)
}
