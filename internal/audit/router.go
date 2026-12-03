package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// SecretSource reads Secrets of the forwarder namespace.
type SecretSource interface {
	Secret(ctx context.Context, name string) (data map[string][]byte, labels map[string]string, err error)
}

// Router is the sink of the shared stream that demultiplexes it into one
// durable queue per configured organization and delivers each queue to the
// organization's destinations with independent cursors. A failing
// destination retries on its own and never re-sends to the others; a full
// queue drops its oldest events instead of holding the shared stream, so one
// organization cannot exhaust another's delivery.
type Router struct {
	Dir         string
	MaxBytes    int
	Sources     *SourceRegistry
	Secrets     SecretSource
	DeadLetters ObjectWriter
	// MaxBackoff bounds the retry delay of a failing destination; default 1m.
	MaxBackoff time.Duration

	mu      sync.Mutex
	orgs    map[string]*orgRuntime
	refused map[string]OrgStatus
	now     func() time.Time
}

type orgRuntime struct {
	cfg    OrgConfig
	raw    string
	queue  *OrgQueue
	dests  map[string]*destRuntime
	cancel context.CancelFunc
}

type destRuntime struct {
	cfg  DestinationConfig
	wake chan struct{}

	mu          sync.Mutex
	sink        Sink
	fingerprint string
	stats       destStats
}

type destStats struct {
	ready          bool
	delivered      uint64
	failures       map[string]uint64
	consecutive    int
	lastAttempt    time.Time
	lastAck        time.Time
	lastAckSeq     uint64
	lastAckEventID string
	lastErr        *ErrorStatus
}

// NewRouter returns a router keeping queues under dir.
func NewRouter(dir string, maxBytes int, sources *SourceRegistry, secrets SecretSource, deadLetters ObjectWriter) *Router {
	return &Router{Dir: dir, MaxBytes: maxBytes, Sources: sources, Secrets: secrets, DeadLetters: deadLetters, orgs: map[string]*orgRuntime{}, refused: map[string]OrgStatus{}, now: time.Now}
}

// Configure applies the organization configurations. Organizations no longer
// listed stop delivering; their queues stay on disk until a deliberate
// retention decision removes them. refused carries configurations that
// failed to parse or validate, reported back in status.
func (r *Router) Configure(ctx context.Context, configs []OrgConfig, refused map[string]OrgStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	want := map[string]OrgConfig{}
	for _, c := range configs {
		if err := c.Validate(); err != nil {
			refused[c.Organization] = OrgStatus{Organization: c.Organization, UID: c.UID, ConfigGeneration: c.Generation, ConfigError: err.Error()}
			continue
		}
		want[c.Organization] = c
	}
	r.refused = refused
	for name, rt := range r.orgs {
		if c, ok := want[name]; !ok || c.UID != rt.cfg.UID {
			rt.cancel()
			rt.queue.Close()
			delete(r.orgs, name)
		}
	}
	for name, c := range want {
		raw, _ := json.Marshal(c)
		rt := r.orgs[name]
		if rt != nil && rt.raw == string(raw) {
			continue
		}
		if rt == nil {
			q, err := OpenOrgQueue(r.Dir, c.Organization, c.UID, r.MaxBytes)
			if err != nil {
				r.refused[name] = OrgStatus{Organization: name, UID: c.UID, ConfigGeneration: c.Generation, ConfigError: "queue unavailable: " + err.Error()}
				continue
			}
			rt = &orgRuntime{queue: q, cancel: func() {}}
			r.orgs[name] = rt
		}
		rt.cancel()
		old := rt.dests
		rt.cfg, rt.raw, rt.dests = c, string(raw), map[string]*destRuntime{}
		names := []string{}
		for _, d := range c.Destinations {
			dr := &destRuntime{cfg: d, wake: make(chan struct{}, 1), stats: destStats{failures: map[string]uint64{}}}
			if prev := old[d.Name]; prev != nil && prev.cfg.Type == d.Type {
				prev.mu.Lock()
				dr.stats = prev.stats
				prev.mu.Unlock()
			}
			rt.dests[d.Name] = dr
			names = append(names, d.Name)
		}
		if err := rt.queue.Register(names); err != nil {
			log.Printf("audit organization %s: register destinations: %v", name, err)
		}
		dctx, cancel := context.WithCancel(ctx)
		rt.cancel = cancel
		for _, dr := range rt.dests {
			r.build(dctx, name, dr)
			go r.deliver(dctx, name, c.Suspend, rt.queue, dr)
		}
	}
}

// Refresh rebuilds destinations whose Secrets changed, so credential and CA
// rotation takes effect without a restart.
func (r *Router) Refresh(ctx context.Context) {
	r.mu.Lock()
	type item struct {
		org string
		d   *destRuntime
	}
	var items []item
	for name, rt := range r.orgs {
		for _, d := range rt.dests {
			items = append(items, item{name, d})
		}
	}
	r.mu.Unlock()
	for _, it := range items {
		r.build(ctx, it.org, it.d)
	}
}

func (r *Router) secret(ctx context.Context, org, name string) (map[string][]byte, error) {
	if name == "" {
		return nil, nil
	}
	if r.Secrets == nil {
		return nil, fmt.Errorf("Secret %s unavailable", name)
	}
	data, labels, err := r.Secrets.Secret(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("Secret %s unavailable", name)
	}
	if labels[OrganizationLabel] != org {
		return nil, fmt.Errorf("Secret %s is not labelled %s=%s", name, OrganizationLabel, org)
	}
	return data, nil
}

func (r *Router) build(ctx context.Context, org string, d *destRuntime) {
	creds, err := r.secret(ctx, org, d.cfg.CredentialsSecret)
	var ca map[string][]byte
	if err == nil {
		ca, err = r.secret(ctx, org, d.cfg.CABundleSecret)
	}
	if err == nil && d.cfg.CABundleSecret != "" && len(ca["ca.crt"]) == 0 {
		err = fmt.Errorf("Secret %s lacks ca.crt", d.cfg.CABundleSecret)
	}
	h := sha256.New()
	cfg, _ := json.Marshal(d.cfg)
	h.Write(cfg)
	for _, m := range []map[string][]byte{creds, ca} {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h.Write([]byte(k))
			h.Write([]byte{0})
			h.Write(m[k])
			h.Write([]byte{0})
		}
	}
	if err != nil {
		h.Write([]byte(err.Error()))
	}
	fp := hex.EncodeToString(h.Sum(nil))
	d.mu.Lock()
	defer d.mu.Unlock()
	if fp == d.fingerprint {
		return
	}
	d.fingerprint = fp
	var sink Sink
	if err == nil {
		sink, err = BuildSink(org, d.cfg, creds, ca["ca.crt"], r.DeadLetters)
	}
	if err != nil {
		d.sink = nil
		d.stats.ready = false
		d.stats.lastErr = &ErrorStatus{Class: ClassConfig, At: r.now().UTC().Format(time.RFC3339)}
		log.Printf("audit organization %s destination %s: %v", org, d.cfg.Name, err)
		return
	}
	d.sink = sink
	d.stats.ready = true
	if d.stats.lastErr != nil && d.stats.lastErr.Class == ClassConfig {
		d.stats.lastErr = nil
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Send admits events of the shared stream to the queues of their
// organizations. The organization of an event is the one its authenticated
// source or the observing server assigned when it was sealed.
func (r *Router) Send(ctx context.Context, events []Event) error {
	r.mu.Lock()
	byOrg := map[string][]Event{}
	queues := map[string]*orgRuntime{}
	for _, e := range events {
		rt := r.orgs[e.Organization]
		if e.Organization == "" || rt == nil {
			continue
		}
		category := ""
		if r.Sources != nil {
			category = r.Sources.Category(e.Source)
		}
		if !contains(rt.cfg.Sources, category) {
			continue
		}
		byOrg[e.Organization] = append(byOrg[e.Organization], e)
		queues[e.Organization] = rt
	}
	r.mu.Unlock()
	var failures []error
	for org, list := range byOrg {
		rt := queues[org]
		if err := rt.queue.Append(list); err != nil {
			failures = append(failures, fmt.Errorf("organization %s queue: %w", org, err))
			continue
		}
		for _, d := range rt.dests {
			select {
			case d.wake <- struct{}{}:
			default:
			}
		}
	}
	return errors.Join(failures...)
}

func (r *Router) deliver(ctx context.Context, org string, suspend bool, queue *OrgQueue, d *destRuntime) {
	wait := func(t time.Duration, wakeable bool) {
		var wake <-chan struct{}
		if wakeable {
			wake = d.wake
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-time.After(t):
		}
	}
	for ctx.Err() == nil {
		d.mu.Lock()
		sink := d.sink
		d.mu.Unlock()
		if sink == nil || suspend {
			wait(5*time.Second, true)
			continue
		}
		batch := queue.Batch(d.cfg.Name, BatchSize)
		if len(batch) == 0 {
			wait(2*time.Second, true)
			continue
		}
		events := make([]Event, len(batch))
		for i, q := range batch {
			events[i] = q.Event
		}
		sctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		err := sink.Send(sctx, events)
		cancel()
		if ctx.Err() != nil {
			return
		}
		now := r.now().UTC()
		if err == nil {
			err = queue.Ack(d.cfg.Name, batch[len(batch)-1].Seq)
		}
		d.mu.Lock()
		d.stats.lastAttempt = now
		if err == nil {
			last := batch[len(batch)-1]
			d.stats.delivered += uint64(len(batch))
			d.stats.consecutive = 0
			d.stats.lastAck, d.stats.lastAckSeq, d.stats.lastAckEventID = now, last.Seq, last.Event.ID
			d.mu.Unlock()
			continue
		}
		class, status := Classify(err)
		d.stats.consecutive++
		d.stats.failures[class]++
		d.stats.lastErr = &ErrorStatus{Class: class, HTTPStatus: status, At: now.Format(time.RFC3339)}
		backoff := time.Second << min(d.stats.consecutive, 6)
		d.mu.Unlock()
		log.Printf("audit organization %s destination %s: delivery failed, class %s", org, d.cfg.Name, class)
		limit := r.MaxBackoff
		if limit == 0 {
			limit = time.Minute
		}
		wait(min(backoff, limit), false)
	}
}

// Status reports every configured or refused organization.
func (r *Router) Status() []OrgStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UTC().Format(time.RFC3339)
	out := []OrgStatus{}
	for name, rt := range r.orgs {
		st := OrgStatus{Organization: name, UID: rt.cfg.UID, ConfigGeneration: rt.cfg.Generation, UpdatedAt: now, Suspended: rt.cfg.Suspend}
		if refused, ok := r.refused[name]; ok && refused.UID == rt.cfg.UID {
			st.ConfigError = refused.ConfigError
		}
		if r.Sources != nil {
			st.Sources = r.Sources.ForOrganization(name, rt.cfg.Sources)
		}
		if st.Sources == nil {
			st.Sources = []SourceStatus{}
		}
		st.Queue, st.LastEventAt = rt.queue.Status()
		for _, dc := range rt.cfg.Destinations {
			d := rt.dests[dc.Name]
			n, oldest, _, dropped, lastDrop := rt.queue.DestinationBacklog(dc.Name)
			d.mu.Lock()
			ds := DestinationStatus{Name: dc.Name, Type: dc.Type, Ready: d.stats.ready, Backlog: n, OldestPendingAt: oldest, Delivered: d.stats.delivered, Dropped: dropped, LastDropAt: lastDrop, ConsecutiveFailures: d.stats.consecutive, LastAckSequence: d.stats.lastAckSeq, LastAckEventID: d.stats.lastAckEventID}
			if dc.Type == TypeSyslog {
				ds.Format = orDefault(dc.Format, "json")
			}
			ds.LastAttemptAt, ds.LastAckAt = stamp(d.stats.lastAttempt), stamp(d.stats.lastAck)
			if d.stats.lastErr != nil {
				e := *d.stats.lastErr
				ds.LastError = &e
			}
			d.mu.Unlock()
			st.Destinations = append(st.Destinations, ds)
		}
		out = append(out, st)
	}
	for name, refused := range r.refused {
		if _, ok := r.orgs[name]; ok {
			continue
		}
		refused.UpdatedAt = now
		refused.Sources = []SourceStatus{}
		refused.Destinations = []DestinationStatus{}
		out = append(out, refused)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Organization < out[j].Organization })
	return out
}

func label(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

// WriteMetrics writes the per-organization delivery metrics in the
// Prometheus text format.
func (r *Router) WriteMetrics(w io.Writer, now time.Time) {
	for _, st := range r.Status() {
		o := label(st.Organization)
		fmt.Fprintf(w, "aep_audit_organization_queue_events{organization=\"%s\"} %d\n", o, st.Queue.Events)
		fmt.Fprintf(w, "aep_audit_organization_queue_bytes{organization=\"%s\"} %d\n", o, st.Queue.Bytes)
		fmt.Fprintf(w, "aep_audit_organization_queue_capacity_bytes{organization=\"%s\"} %d\n", o, st.Queue.CapacityBytes)
		configOK := 1
		if st.ConfigError != "" {
			configOK = 0
		}
		fmt.Fprintf(w, "aep_audit_organization_config_valid{organization=\"%s\"} %d\n", o, configOK)
		for _, d := range st.Destinations {
			l := fmt.Sprintf("organization=\"%s\",destination=\"%s\",type=\"%s\"", o, label(d.Name), d.Type)
			age := 0.0
			if t, err := time.Parse(time.RFC3339Nano, d.OldestPendingAt); err == nil {
				age = now.Sub(t).Seconds()
			}
			ready := 0
			if d.Ready {
				ready = 1
			}
			fmt.Fprintf(w, "aep_audit_destination_ready{%s} %d\n", l, ready)
			fmt.Fprintf(w, "aep_audit_destination_backlog_events{%s} %d\n", l, d.Backlog)
			fmt.Fprintf(w, "aep_audit_destination_oldest_pending_seconds{%s} %f\n", l, age)
			fmt.Fprintf(w, "aep_audit_destination_delivered_total{%s} %d\n", l, d.Delivered)
			fmt.Fprintf(w, "aep_audit_destination_dropped_total{%s} %d\n", l, d.Dropped)
			fmt.Fprintf(w, "aep_audit_destination_consecutive_failures{%s} %d\n", l, d.ConsecutiveFailures)
			if t, err := time.Parse(time.RFC3339, d.LastAckAt); err == nil {
				fmt.Fprintf(w, "aep_audit_destination_last_ack_timestamp_seconds{%s} %d\n", l, t.Unix())
			}
		}
	}
	r.mu.Lock()
	for name, rt := range r.orgs {
		for dn, d := range rt.dests {
			d.mu.Lock()
			for class, n := range d.stats.failures {
				fmt.Fprintf(w, "aep_audit_destination_failures_total{organization=\"%s\",destination=\"%s\",class=\"%s\"} %d\n", label(name), label(dn), class, n)
			}
			d.mu.Unlock()
		}
	}
	r.mu.Unlock()
	if r.Sources != nil {
		for _, s := range r.Sources.Status() {
			if t, err := time.Parse(time.RFC3339, s.LastSeen); err == nil {
				fmt.Fprintf(w, "aep_audit_source_last_seen_timestamp_seconds{source=\"%s\",category=\"%s\",organization=\"%s\"} %d\n", label(s.Name), s.Category, label(s.Organization), t.Unix())
			}
		}
	}
}

// OrganizationIndex resolves the organization of a namespace an API server
// observed: an organization's own name (its OpenChoreo namespace) or its
// tenant namespaces tenant-<org> and tenant-<org>-<tier>.
type OrganizationIndex struct {
	mu    sync.Mutex
	known map[string]bool
}

// Set records whether an organization exists.
func (x *OrganizationIndex) Set(name string, exists bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.known == nil {
		x.known = map[string]bool{}
	}
	if exists {
		x.known[name] = true
	} else {
		delete(x.known, name)
	}
}

// Resolve returns the organization of namespace, or "".
func (x *OrganizationIndex) Resolve(namespace string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.known[namespace] {
		return namespace
	}
	rest, ok := strings.CutPrefix(namespace, "tenant-")
	if !ok {
		return ""
	}
	if x.known[rest] {
		return rest
	}
	for _, tier := range []string{"-nonprod", "-prod"} {
		if org, ok := strings.CutSuffix(rest, tier); ok && x.known[org] {
			return org
		}
	}
	return ""
}
