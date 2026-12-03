package alertnotifier

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Delivery policy.
const (
	baseBackoff = 2 * time.Second
	maxBackoff  = 5 * time.Minute
	// MaxAttempts sends a delivery to the dead letter state.
	MaxAttempts = 15
	// RCAMaxAttempts bounds the optional RCA consumer.
	RCAMaxAttempts = 5
	// confirmTimeout re-sends a JSM action whose request never confirmed.
	confirmTimeout = 10 * time.Minute
	tick           = 2 * time.Second
)

// Notifier ingests, persists and delivers alerts of one organization.
type Notifier struct {
	Config   *Config
	Store    *Store
	Client   kubernetes.Interface
	Adapters map[string]Adapter
	// Now is the clock; nil uses time.Now.
	Now func() time.Time

	wakeup  chan struct{}
	mu      sync.Mutex
	metrics metrics
	// replay holds HMAC signatures already used (see Ingest).
	replay map[string]time.Time
	// secrets caches Secrets for a short time; rotation applies within it.
	secrets map[string]cachedSecret
}

type cachedSecret struct {
	data    map[string][]byte
	version string
	at      time.Time
}

// New builds a notifier with the vendor adapters of cfg.
func New(cfg *Config, c kubernetes.Interface, namespace string) (*Notifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Namespace == "" {
		cfg.Namespace = namespace
	}
	if cfg.Namespace == "" {
		return nil, fmt.Errorf("state namespace is required")
	}
	hc := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	n := &Notifier{Config: cfg, Client: c, Store: &Store{Client: c, Namespace: cfg.Namespace, Organization: cfg.Organization}, Adapters: map[string]Adapter{}}
	for _, d := range cfg.Destinations {
		base, _ := d.BaseURL()
		if d.Type == TypeJSM {
			n.Adapters[d.Name] = &JSM{BaseURL: base, HTTP: hc}
		} else {
			n.Adapters[d.Name] = &PagerDuty{BaseURL: base, HTTP: hc}
		}
	}
	if cfg.RCA.Enabled {
		n.Adapters[RCADestination] = &RCA{URL: cfg.RCA.URL, Organization: cfg.Organization, HTTP: hc}
	}
	return n, nil
}

func (n *Notifier) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

func (n *Notifier) wake() {
	n.mu.Lock()
	if n.wakeup == nil {
		n.wakeup = make(chan struct{}, 1)
	}
	ch := n.wakeup
	n.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

// secret reads a Secret of the notifier namespace with a 30 s cache.
func (n *Notifier) secret(ctx context.Context, name string) (map[string][]byte, string, error) {
	n.mu.Lock()
	if c, ok := n.secrets[name]; ok && n.now().Sub(c.at) < 30*time.Second {
		n.mu.Unlock()
		return c.data, c.version, nil
	}
	n.mu.Unlock()
	s, err := n.Client.CoreV1().Secrets(n.Config.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return nil, "", fmt.Errorf("Secret %s is not readable", name)
		}
		return nil, "", fmt.Errorf("Secret %s: %s", name, apierrors.ReasonForError(err))
	}
	n.mu.Lock()
	if n.secrets == nil {
		n.secrets = map[string]cachedSecret{}
	}
	n.secrets[name] = cachedSecret{data: s.Data, version: s.ResourceVersion, at: n.now()}
	n.mu.Unlock()
	return s.Data, s.ResourceVersion, nil
}

// Run dispatches deliveries and refreshes the read model until ctx ends.
func (n *Notifier) Run(ctx context.Context) {
	n.wake()
	n.mu.Lock()
	ch := n.wakeup
	n.mu.Unlock()
	t := time.NewTicker(tick)
	defer t.Stop()
	lastView := time.Time{}
	for {
		if err := n.Dispatch(ctx); err != nil && ctx.Err() == nil {
			log.Printf("dispatch: %v", err)
		}
		if n.now().Sub(lastView) >= 15*time.Second {
			if err := n.WriteView(ctx); err != nil && ctx.Err() == nil {
				log.Printf("read model: %v", err)
			}
			lastView = n.now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-ch:
		}
	}
}

// work is one due delivery.
type work struct {
	group  *Group
	name   string
	action string
	gen    int
}

// Dispatch runs one round: every destination works through its due
// deliveries in its own goroutine, so a slow or failing vendor never delays
// another one.
func (n *Notifier) Dispatch(ctx context.Context) error {
	groups, err := n.Store.List(ctx)
	if err != nil {
		return err
	}
	now := n.now()
	byDestination := map[string][]work{}
	versions := map[string]string{}
	for _, d := range n.Config.Destinations {
		if _, v, err := n.secret(ctx, d.Secret); err == nil {
			versions[d.Name] = v
		}
	}
	for _, g := range groups {
		if g.settled(now) {
			if err := n.Store.Delete(ctx, g.DedupKey); err != nil {
				log.Printf("collect %s: %v", g.DedupKey, err)
			}
			continue
		}
		route, known := routeByName(n.Config, g.Route)
		for name, d := range g.Deliveries {
			if _, ok := n.Adapters[name]; !ok {
				continue
			}
			// Repeat a delivered trigger of a still firing incident.
			if known && name != RCADestination && route.RepeatInterval != "" && g.Status == StatusFiring && !d.due() && d.Sent == ActionTrigger {
				if every, err := time.ParseDuration(route.RepeatInterval); err == nil && now.Sub(d.SentAt) >= every {
					byDestination[name] = append(byDestination[name], work{group: g, name: name, action: "repeat", gen: d.Generation})
					continue
				}
			}
			if !d.due() {
				continue
			}
			if d.Dead {
				// Redrive dead letters after the credentials changed.
				if v := versions[name]; v != "" && d.CredentialVersion != "" && v != d.CredentialVersion {
					byDestination[name] = append(byDestination[name], work{group: g, name: name, action: "redrive", gen: d.Generation})
				}
				continue
			}
			if d.NextAttempt.After(now) {
				continue
			}
			byDestination[name] = append(byDestination[name], work{group: g, name: name, action: d.Desired, gen: d.Generation})
		}
	}
	var wg sync.WaitGroup
	for name, items := range byDestination {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, w := range items {
				if ctx.Err() != nil {
					return
				}
				if err := n.deliver(ctx, w); err != nil {
					log.Printf("deliver %s to %s: %v", w.group.DedupKey, name, err)
				}
			}
		}()
	}
	wg.Wait()
	return nil
}

func (n *Notifier) destination(name string) (DestinationConfig, bool) {
	for _, d := range n.Config.Destinations {
		if d.Name == name {
			return d, true
		}
	}
	return DestinationConfig{}, false
}

// backoff is exponential with full jitter in [delay/2, delay].
func backoff(attempts int) time.Duration {
	d := baseBackoff << min(attempts, 16)
	if d > maxBackoff || d <= 0 {
		d = maxBackoff
	}
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

// deliver performs one action and records the outcome.
func (n *Notifier) deliver(ctx context.Context, w work) error {
	now := n.now()
	g, d := w.group, w.group.Deliveries[w.name]
	switch w.action {
	case "repeat":
		return n.Store.Update(ctx, g.DedupKey, func(g *Group, _ bool) bool {
			d := g.Deliveries[w.name]
			if d == nil || d.Generation != w.gen || d.due() || g.Status != StatusFiring {
				return false
			}
			d.Desired, d.Generation, d.Attempts, d.NextAttempt = ActionTrigger, d.Generation+1, 0, now
			return true
		})
	case "redrive":
		return n.Store.Update(ctx, g.DedupKey, func(g *Group, _ bool) bool {
			d := g.Deliveries[w.name]
			if d == nil || d.Generation != w.gen || !d.Dead {
				return false
			}
			d.Dead, d.Attempts, d.NextAttempt, d.LastError = false, 0, now, ""
			return true
		})
	}
	// Suppression holds triggers, never resolutions of delivered incidents.
	if w.name != RCADestination && w.action == ActionTrigger {
		if route, ok := routeByName(n.Config, g.Route); ok {
			if until := suppressedUntil(route, now); !until.IsZero() {
				return n.Store.Update(ctx, g.DedupKey, func(g *Group, _ bool) bool {
					d := g.Deliveries[w.name]
					if d == nil || d.Generation != w.gen {
						return false
					}
					d.SuppressedUntil, d.NextAttempt = until, until
					return true
				})
			}
		}
	}
	credential, version := "", ""
	if w.name != RCADestination {
		dest, ok := n.destination(w.name)
		if !ok {
			return nil
		}
		data, v, err := n.secret(ctx, dest.Secret)
		if err == nil && len(data[dest.SecretKey()]) == 0 {
			err = fmt.Errorf("Secret %s has no key %s", dest.Secret, dest.SecretKey())
		}
		if err != nil {
			return n.record(ctx, w, Result{Err: err, Permanent: true}, v, now)
		}
		credential, version = string(data[dest.SecretKey()]), v
	}
	adapter := n.Adapters[w.name]
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var r Result
	if d.Pending != "" && now.Sub(d.PendingSince) < confirmTimeout {
		r = adapter.Confirm(callCtx, w.action, g, d, credential)
	} else {
		r = adapter.Send(callCtx, w.action, g, d, credential)
	}
	return n.record(ctx, w, r, version, now)
}

// record writes the result of a delivery attempt into its group.
func (n *Notifier) record(ctx context.Context, w work, r Result, version string, now time.Time) error {
	n.metrics.observe(w.name, r)
	return n.Store.Update(ctx, w.group.DedupKey, func(g *Group, created bool) bool {
		d := g.Deliveries[w.name]
		if created || d == nil {
			return false
		}
		d.LastStatus, d.SuppressedUntil = r.Status, time.Time{}
		if version != "" {
			d.CredentialVersion = version
		}
		switch {
		case r.Done:
			// The action reached the vendor; a newer desired action, if
			// any, stays due because the generation moved on.
			d.Sent, d.SentGeneration, d.SentAt = w.action, w.gen, now
			d.Pending, d.Attempts, d.LastError, d.Dead = "", 0, "", false
			if r.Ref != "" {
				d.VendorRef = r.Ref
			}
			return true
		case r.Pending != "" && r.Err == nil:
			d.Pending, d.PendingSince, d.NextAttempt = r.Pending, now, now.Add(time.Second)
			return true
		case r.Pending != "":
			// Still processing: poll again soon without counting a failure.
			d.NextAttempt = now.Add(2 * time.Second)
			return true
		}
		if d.Generation != w.gen {
			// A newer action arrived meanwhile; it starts fresh.
			return false
		}
		d.Pending = ""
		d.Attempts++
		d.LastError = trimError(r.Err.Error())
		limit := MaxAttempts
		if w.name == RCADestination {
			limit = RCAMaxAttempts
		}
		if r.Permanent || d.Attempts >= limit {
			d.Dead = true
			return true
		}
		wait := backoff(d.Attempts)
		if r.RetryAfter > wait {
			wait = r.RetryAfter
		}
		d.NextAttempt = now.Add(wait)
		return true
	})
}
