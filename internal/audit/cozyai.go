package audit

import (
	"encoding/json"
	"fmt"
	"time"
)

// CozyAIRecords accepts a batch of metadata-only aep.audit/v1 records.
// Authentication determines source; the forwarder alone owns chain fields.
// Reject the entire batch before appending so callers can retry it atomically.
func CozyAIRecords(source string, body []byte) ([]Event, error) {
	var input []Event
	if err := json.Unmarshal(body, &input); err != nil || len(input) == 0 || len(input) > 1000 {
		return nil, fmt.Errorf("expected 1..1000 aep.audit/v1 records")
	}
	out := make([]Event, 0, len(input))
	for _, e := range input {
		if e.Version != Version || e.ID == "" || e.Action == "" || e.Actor == "" || e.Organization == "" || e.Resource == "" {
			return nil, fmt.Errorf("audit record requires version, id, action, actor, organization and resource")
		}
		if _, err := time.Parse(time.RFC3339Nano, e.Time); err != nil {
			return nil, fmt.Errorf("audit record requires an RFC3339 timestamp")
		}
		// Only operational metadata is allowed, never prompts, completions,
		// key material or arbitrary nested payloads.
		details := map[string]any{}
		for _, k := range []string{"requestID", "keyID", "model", "endpoint", "aisystem", "result", "policy", "rule", "digest", "changeRequest", "reasonCode"} {
			if v, ok := e.Details[k].(string); ok {
				details[k] = v
			}
		}
		out = append(out, Event{ID: Digest([]string{source, e.ID}), Source: source, Time: e.Time,
			Action: e.Action, Actor: e.Actor, Organization: e.Organization, Resource: e.Resource, Details: details})
	}
	return out, nil
}
