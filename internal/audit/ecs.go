package audit

import (
	"encoding/json"
	"strings"
)

// ECSVersion is the Elastic Common Schema version of ECS documents.
const ECSVersion = "8.11.0"

// ECS projects a sealed event onto Elastic Common Schema. The projection is
// for search; event.original carries the sealed event byte for byte as it
// was hashed, so the chain can be verified from the index alone.
func ECS(e Event) map[string]any {
	original, _ := json.Marshal(e)
	outcome := Outcome(e)
	types := []string{"info"}
	a := strings.ToLower(e.Action)
	switch {
	case a == "delete" || a == "deletecollection" || strings.HasSuffix(a, ".deleted"):
		types = []string{"deletion"}
	case a == "create" || strings.HasSuffix(a, ".created"):
		types = []string{"creation"}
	case a == "update" || a == "patch" || strings.HasSuffix(a, ".changed") || strings.HasSuffix(a, ".applied"):
		types = []string{"change"}
	case strings.HasSuffix(a, ".decided"):
		types = []string{"change", "allowed"}
	case a == "get" || a == "list" || a == "watch":
		types = []string{"access"}
	}
	if outcome == "failure" && (types[0] == "access" || types[0] == "info") {
		types = []string{"denied"}
	}
	event := map[string]any{
		"id":       e.ID,
		"kind":     "event",
		"category": []string{"configuration"},
		"type":     types,
		"action":   e.Action,
		"outcome":  outcome,
		"created":  e.RecordedAt,
		"dataset":  "aep.audit",
		"module":   "aep",
		"provider": e.Source,
		"sequence": e.Sequence,
		"hash":     e.Hash,
		"original": string(original),
		"severity": CEFSeverity(e),
	}
	doc := map[string]any{
		"@timestamp": e.Time,
		"ecs":        map[string]any{"version": ECSVersion},
		"event":      event,
		"message":    strings.TrimSpace(e.Actor + " " + e.Action + " " + e.Resource),
		"aep": map[string]any{
			"version":   e.Version,
			"stream":    e.Stream,
			"sequence":  e.Sequence,
			"hash":      e.Hash,
			"prev_hash": e.PrevHash,
			"resource":  e.Resource,
			"source":    e.Source,
		},
		"observer": map[string]any{"vendor": CEFVendor, "product": CEFProduct, "type": "audit"},
	}
	if e.Organization != "" {
		doc["organization"] = map[string]any{"name": e.Organization}
	}
	if e.Actor != "" && e.Actor != "unknown" {
		doc["user"] = map[string]any{"name": e.Actor}
		doc["related"] = map[string]any{"user": []string{e.Actor}}
	}
	if id := correlationID(e); id != "" {
		doc["trace"] = map[string]any{"id": id}
	}
	return doc
}
