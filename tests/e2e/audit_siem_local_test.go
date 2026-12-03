//go:build e2e

package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tym83/aep/internal/audit"
)

// The SIEM journey's shape checks must accept what the forwarder emits and
// reject a record whose sealed copy was altered.
func TestAuditSIEMShapeChecksLocal(t *testing.T) {
	e := audit.Event{RecordedAt: "2026-12-02T12:00:01Z", Version: "1", Stream: "management", Sequence: 7, ID: "id-1", Time: "2026-12-02T12:00:00Z",
		Source: "management-watch", Action: "organization.changed", Actor: "unknown", Organization: "acme", Resource: "Organization//acme",
		Details: map[string]any{"resourceVersion": "42", "generation": float64(3)}, PrevHash: "prev"}
	e.Hash = audit.Digest(e)
	b, _ := json.Marshal(audit.ECS(e))
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if err := checkECS(doc, "acme"); err != nil {
		t.Fatal(err)
	}
	record := "<134>1 2026-12-02T12:00:00.000000Z - aep-audit - cef - " + audit.CEF(e)
	if err := checkCEF(record, e, "acme"); err != nil {
		t.Fatal(err)
	}
	if cefFor([]string{record}, "42") == "" {
		t.Fatal("CEF record not found by revision")
	}
	if err := checkCEF(record, e, "globex"); err == nil {
		t.Fatal("wrong organization accepted")
	}
	ev := doc["event"].(map[string]any)
	ev["original"] = strings.Replace(ev["original"].(string), "acme", "acme2", 1)
	if err := checkECS(doc, "acme"); err == nil {
		t.Fatal("altered sealed record accepted")
	}
}
