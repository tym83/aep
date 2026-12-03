package audit

import (
	"sort"
	"sync"
	"time"
)

// SourceRegistry holds the source credentials (static from the credentials
// file, dynamic from registration Secrets) and the heartbeat of every source.
// An organization's events are attributed by the credential that sent them
// or by server-observed fields, never by a label in the payload.
type SourceRegistry struct {
	mu      sync.Mutex
	static  []Credential
	dynamic []Credential
	// categories of sources that have no credential: the management watch
	// and the OpenChoreo log followers.
	internal map[string]string
	health   map[string]*sourceHealth
	now      func() time.Time
}

type sourceHealth struct {
	lastSeen, lastEvent time.Time
}

// NewSourceRegistry returns a registry with the static credentials.
func NewSourceRegistry(static []Credential) *SourceRegistry {
	return &SourceRegistry{static: static, internal: map[string]string{ManagementWatchSource: CategoryManagement}, health: map[string]*sourceHealth{}, now: time.Now}
}

// SetDynamic replaces the credentials registered through Secrets. Invalid
// or duplicate ones are dropped and returned for logging by name.
func (r *SourceRegistry) SetDynamic(credentials []Credential) {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	for _, c := range r.static {
		seen[c.Token] = true
	}
	var out []Credential
	for _, c := range credentials {
		if len(c.Token) < 32 || c.Source == "" || categoryOfPath(c.Path) == "" || seen[c.Token] {
			continue
		}
		seen[c.Token] = true
		out = append(out, c)
	}
	r.dynamic = out
}

// AddInternal registers a source without a credential.
func (r *SourceRegistry) AddInternal(source, category string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.internal[source] = category
}

// RemoveInternal forgets a source without a credential.
func (r *SourceRegistry) RemoveInternal(source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.internal, source)
	delete(r.health, source)
}

// Credentials are every credential the receiver accepts.
func (r *SourceRegistry) Credentials() []Credential {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append(append([]Credential(nil), r.static...), r.dynamic...)
}

func categoryOfPath(path string) string {
	switch path {
	case "/kubernetes":
		return CategoryKubernetes
	case "/openchoreo":
		return CategoryOpenChoreo
	case "/cozyai":
		return CategoryCozyAI
	}
	return ""
}

// Category is the category of a source name, or "" when unknown.
func (r *SourceRegistry) Category(source string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.categoryLocked(source)
}

func (r *SourceRegistry) categoryLocked(source string) string {
	if c, ok := r.internal[source]; ok {
		return c
	}
	for _, list := range [][]Credential{r.static, r.dynamic} {
		for _, c := range list {
			if c.Source == source {
				return categoryOfPath(c.Path)
			}
		}
	}
	return ""
}

// Touch records an authenticated contact of source and, when events is
// positive, accepted events.
func (r *SourceRegistry) Touch(source string, events int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.health[source]
	if h == nil {
		h = &sourceHealth{}
		r.health[source] = h
	}
	now := r.now().UTC()
	h.lastSeen = now
	if events > 0 {
		h.lastEvent = now
	}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Status lists every known source with its heartbeat, sorted by name.
// Sources never seen have empty timestamps: unknown, not healthy.
func (r *SourceRegistry) Status() []SourceStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	byName := map[string]SourceStatus{}
	add := func(name, category, org string) {
		s := byName[name]
		s.Name, s.Category = name, category
		if org != "" {
			s.Organization = org
		}
		byName[name] = s
	}
	for name, category := range r.internal {
		add(name, category, "")
	}
	for _, list := range [][]Credential{r.static, r.dynamic} {
		for _, c := range list {
			add(c.Source, categoryOfPath(c.Path), c.Organization)
		}
	}
	out := make([]SourceStatus, 0, len(byName))
	for name, s := range byName {
		if h := r.health[name]; h != nil {
			s.LastSeen, s.LastEvent = stamp(h.lastSeen), stamp(h.lastEvent)
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ForOrganization lists the sources feeding org's selected categories:
// sources bound to org, and shared sources bound to no organization.
func (r *SourceRegistry) ForOrganization(org string, categories []string) []SourceStatus {
	var out []SourceStatus
	for _, s := range r.Status() {
		if (s.Organization == "" || s.Organization == org) && contains(categories, s.Category) {
			out = append(out, s)
		}
	}
	return out
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
