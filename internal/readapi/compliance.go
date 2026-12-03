package readapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/authn"
	"github.com/tym83/aep/internal/change"
	"github.com/tym83/aep/internal/compliance"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
)

// WithComplianceNamespace selects the management namespace used by the operator collector.
func WithComplianceNamespace(namespace string) func(*Server) {
	return func(s *Server) { s.complianceNamespace = namespace }
}

// TierView is the compliance state of one tier: the policy report snapshot
// and the scan summary (Trivy, CIS, exceptions). Missing or old objects are
// stale, never healthy.
type TierView struct {
	Tier      string                  `json:"tier"`
	Stale     bool                    `json:"stale"`
	Snapshot  *compliance.Snapshot    `json:"snapshot"`
	ScanStale bool                    `json:"scanStale"`
	Scan      *compliance.ScanSummary `json:"scan"`
}

func complianceRoles(id *authn.Identity, o *api.Organization) []string {
	roles := []string{}
	canonical := memberships(id.Groups)[o.Name]
	for _, role := range []string{"developer", "platform", "admin", "auditor", "approver"} {
		// Keep canonical groups consistent with the main read API; additionally
		// honor explicit external-group grants for compliance.
		allowed := contains(canonical, role)
		for _, group := range o.Spec.Access[role] {
			allowed = allowed || change.HasGroup(id.Groups, group)
		}
		if allowed {
			roles = append(roles, role)
		}
	}
	return roles
}

// complianceOrganization authorizes a compliance read and returns the
// Organization; it writes the error response itself.
func (s *Server) complianceOrganization(w http.ResponseWriter, r *http.Request, id *authn.Identity) *api.Organization {
	o := &api.Organization{}
	if err := s.client.Get(r.Context(), types.NamespacedName{Name: r.PathValue("org")}, o); err != nil {
		if apierrors.IsNotFound(err) {
			fail(w, 403, "Organization access denied")
		} else {
			fail(w, 503, "Organization lookup unavailable")
		}
		return nil
	}
	roles := complianceRoles(id, o)
	allowed := false
	for _, role := range []string{"developer", "platform", "admin", "auditor"} {
		allowed = allowed || slices.Contains(roles, role)
	}
	if !allowed {
		fail(w, 403, "Organization access denied")
		return nil
	}
	return o
}

func complianceTiers(o *api.Organization) []string {
	tiers := []string{"nonprod"}
	if o.Spec.Profile != "small" {
		tiers = append(tiers, "prod")
	}
	return tiers
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// errSnapshot marks a stored object that is foreign or malformed.
var errSnapshot = errors.New("invalid compliance object")

// complianceObject reads key of an operator ConfigMap after checking its
// ownership. found is false for a missing object.
func (s *Server) complianceObject(r *http.Request, o *api.Organization, name, key string, into any) (found bool, err error) {
	cm := &corev1.ConfigMap{}
	err = s.client.Get(r.Context(), types.NamespacedName{Namespace: s.complianceNamespace, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cm.Labels["aep.aenix.io/organization"] != string(o.UID) || json.Unmarshal([]byte(cm.Data[key]), into) != nil {
		return true, errSnapshot
	}
	return true, nil
}

func (s *Server) compliance(w http.ResponseWriter, r *http.Request, id *authn.Identity) {
	o := s.complianceOrganization(w, r, id)
	if o == nil {
		return
	}
	now := s.clock()
	out := []TierView{}
	for _, tier := range complianceTiers(o) {
		view := TierView{Tier: tier, Stale: true, ScanStale: true}
		var snapshot compliance.Snapshot
		found, err := s.complianceObject(r, o, "compliance-"+o.Name+"-"+tier, "snapshot.json", &snapshot)
		switch {
		case errors.Is(err, errSnapshot) || (found && (snapshot.Tier != tier || snapshot.CollectedAt.IsZero())):
			fail(w, 503, "Invalid compliance snapshot")
			return
		case err != nil:
			fail(w, 503, "Compliance snapshot unavailable")
			return
		case found:
			view.Snapshot, view.Stale = &snapshot, now.Sub(snapshot.CollectedAt) > 6*time.Minute
		}
		var scan compliance.ScanSummary
		found, err = s.complianceObject(r, o, compliance.ScanName(o.Name, tier), "summary.json", &scan)
		switch {
		case errors.Is(err, errSnapshot) || (found && (scan.Tier != tier || scan.CollectedAt.IsZero() || scan.SchemaVersion != compliance.ScanSchemaVersion)):
			fail(w, 503, "Invalid compliance scan summary")
			return
		case err != nil:
			fail(w, 503, "Compliance scan summary unavailable")
			return
		case found:
			view.Scan, view.ScanStale = &scan, now.Sub(scan.CollectedAt) > ScanStaleAfter
		}
		out = append(out, view)
	}
	write(w, 200, map[string]any{"organization": o.Name, "items": out})
}

// ScanStaleAfter marks scan summaries the operator has not refreshed: it
// collects every five minutes and rewrites the summary each time.
const ScanStaleAfter = 12 * time.Minute

// FindingView is a stored finding with its tier.
type FindingView struct {
	Tier string `json:"tier"`
	compliance.Finding
}

const maxFindingsLimit = 200

// complianceFindings pages through the stored findings of the requested
// tiers, filtered by kind, severity and namespace. The cursor is an offset.
func (s *Server) complianceFindings(w http.ResponseWriter, r *http.Request, id *authn.Identity) {
	o := s.complianceOrganization(w, r, id)
	if o == nil {
		return
	}
	q := r.URL.Query()
	tiers := complianceTiers(o)
	if t := q.Get("tier"); t != "" {
		if !slices.Contains(tiers, t) {
			fail(w, 400, "Unknown tier")
			return
		}
		tiers = []string{t}
	}
	kind, severity, namespace := q.Get("kind"), strings.ToUpper(q.Get("severity")), q.Get("namespace")
	if kind != "" && kind != compliance.KindVulnerability && kind != compliance.KindConfiguration {
		fail(w, 400, "kind must be vulnerability or configuration")
		return
	}
	if severity != "" && !slices.Contains(compliance.Severities, severity) {
		fail(w, 400, "Unknown severity")
		return
	}
	limit, offset := 50, 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxFindingsLimit {
			fail(w, 400, "limit must be 1..200")
			return
		}
		limit = n
	}
	if v := q.Get("cursor"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			fail(w, 400, "Invalid cursor")
			return
		}
		offset = n
	}
	now := s.clock()
	matched := []FindingView{}
	stale, truncated, configured := false, false, false
	for _, tier := range tiers {
		var scan compliance.ScanSummary
		found, err := s.complianceObject(r, o, compliance.ScanName(o.Name, tier), "summary.json", &scan)
		if err != nil {
			fail(w, 503, "Compliance scan summary unavailable")
			return
		}
		if !found {
			stale = true
			continue
		}
		configured = configured || scan.Trivy.State != compliance.StateNotConfigured
		stale = stale || now.Sub(scan.CollectedAt) > ScanStaleAfter
		truncated = truncated || scan.FindingsTruncated
		for page := 0; page < scan.FindingPages; page++ {
			var p compliance.FindingPage
			found, err := s.complianceObject(r, o, compliance.FindingsName(o.Name, tier, page), "findings.json", &p)
			if err != nil || !found || p.Tier != tier || !p.CollectedAt.Equal(scan.CollectedAt) {
				// A page from another collection: the snapshot is being rewritten.
				fail(w, 503, "Compliance findings unavailable")
				return
			}
			for _, f := range p.Findings {
				if (kind == "" || f.Kind == kind) && (severity == "" || f.Severity == severity) && (namespace == "" || f.Namespace == namespace) {
					matched = append(matched, FindingView{Tier: tier, Finding: f})
				}
			}
		}
	}
	total := len(matched)
	page := []FindingView{}
	if offset < total {
		page = matched[offset:min(offset+limit, total)]
	}
	next := ""
	if offset+limit < total {
		next = strconv.Itoa(offset + limit)
	}
	write(w, 200, map[string]any{"organization": o.Name, "items": page, "total": total, "nextCursor": next, "stale": stale, "truncated": truncated, "configured": configured})
}

// complianceRun returns one stored CIS run.
func (s *Server) complianceRun(w http.ResponseWriter, r *http.Request, id *authn.Identity) {
	o := s.complianceOrganization(w, r, id)
	if o == nil {
		return
	}
	runID := r.PathValue("id")
	tier := compliance.RunTier(runID)
	if tier == "" || !slices.Contains(complianceTiers(o), tier) {
		fail(w, 404, "Run not found")
		return
	}
	var run compliance.CISRun
	found, err := s.complianceObject(r, o, compliance.RunName(o.Name, runID), "run.json", &run)
	switch {
	case err != nil:
		fail(w, 503, "Compliance run unavailable")
	case !found:
		fail(w, 404, "Run not found")
	case run.ID != runID || run.Tier != tier:
		fail(w, 503, "Invalid compliance run")
	default:
		write(w, 200, map[string]any{"organization": o.Name, "run": run})
	}
}
