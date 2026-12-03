package audit

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// CEF identity fields. The device version is the event schema version, so a
// SIEM parser can key on it.
const (
	CEFVendor  = "Aenix"
	CEFProduct = "AEP"
	// CEFMaxMessage bounds one CEF record. The details extension is left out
	// when it would exceed the bound; the full sealed event stays in the
	// JSON archive (S3, Elastic, OpenSearch).
	CEFMaxMessage = 8192
)

var cefHeaderEscaper = strings.NewReplacer(`\`, `\\`, `|`, `\|`, "\r", " ", "\n", " ")
var cefValueEscaper = strings.NewReplacer(`\`, `\\`, `=`, `\=`, "\r", `\r`, "\n", `\n`)

func cefHeader(s string, limit int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) > limit {
		s = truncateUTF8(s, limit)
	}
	return cefHeaderEscaper.Replace(s)
}

func cefValue(s string, limit int) string {
	s = strings.ToValidUTF8(s, "�")
	if limit > 0 && len(s) > limit {
		s = truncateUTF8(s, limit)
	}
	return cefValueEscaper.Replace(s)
}

func truncateUTF8(s string, limit int) string {
	for limit > 0 && limit < len(s) && (s[limit]&0xC0) == 0x80 {
		limit--
	}
	return s[:limit]
}

// Outcome derives success, failure or unknown from source evidence:
// Kubernetes response status, OpenChoreo result, ChangeRequest phase.
func Outcome(e Event) string {
	if strings.HasSuffix(e.Action, ".failed") {
		return "failure"
	}
	if strings.HasSuffix(e.Action, ".applied") {
		return "success"
	}
	if rs, ok := e.Details["responseStatus"].(map[string]any); ok {
		if code, ok := number(rs["code"]); ok {
			if code >= 400 {
				return "failure"
			}
			return "success"
		}
	}
	if r, ok := e.Details["result"].(string); ok {
		switch strings.ToLower(r) {
		case "success", "succeeded", "allowed", "ok":
			return "success"
		case "failure", "failed", "denied", "error", "forbidden", "unauthorized":
			return "failure"
		}
	}
	return "unknown"
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// CEFSeverity is deterministic: denied or failed operations 7, deletions 6,
// change decisions and applications 5, other writes 4, reads and
// observations 2.
func CEFSeverity(e Event) int {
	a := strings.ToLower(e.Action)
	switch {
	case Outcome(e) == "failure":
		return 7
	case a == "delete" || a == "deletecollection" || strings.HasSuffix(a, ".deleted") || strings.HasSuffix(a, ".delete"):
		return 6
	case strings.HasPrefix(a, "changerequest.decided") || strings.HasPrefix(a, "changerequest.applied"):
		return 5
	case a == "create" || a == "update" || a == "patch" || strings.HasSuffix(a, ".created") || strings.HasSuffix(a, ".changed") || strings.HasSuffix(a, ".create") || strings.HasSuffix(a, ".update"):
		return 4
	}
	return 2
}

// correlationID is the source request identity: the Kubernetes audit ID or
// the OpenChoreo request ID.
func correlationID(e Event) string {
	for _, k := range []string{"auditID", "requestID"} {
		if v, ok := e.Details[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// CEF renders one event as an ArcSight CEF:0 record. Header fields escape
// backslash and pipe; extension values escape backslash, equals sign and line
// breaks. Field mapping is documented in docs/audit-siem/cef.md.
func CEF(e Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CEF:0|%s|%s|%s|%s|%s|%d|", CEFVendor, CEFProduct, cefHeader(e.Version, 63), cefHeader(e.Action, 1023), cefHeader(e.Source+" "+e.Action, 512), CEFSeverity(e))
	ext := [][2]string{}
	if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
		ext = append(ext, [2]string{"rt", fmt.Sprint(t.UnixMilli())})
	}
	if t, err := time.Parse(time.RFC3339Nano, e.RecordedAt); err == nil {
		ext = append(ext, [2]string{"art", fmt.Sprint(t.UnixMilli())})
	}
	ext = append(ext,
		[2]string{"externalId", e.ID},
		[2]string{"act", e.Action},
		[2]string{"cat", e.Source},
		[2]string{"suser", e.Actor},
		[2]string{"outcome", Outcome(e)},
		[2]string{"cs1Label", "organization"}, [2]string{"cs1", e.Organization},
		[2]string{"cs2Label", "resource"}, [2]string{"cs2", e.Resource},
		[2]string{"cs3Label", "stream"}, [2]string{"cs3", e.Stream},
		[2]string{"cn1Label", "sequence"}, [2]string{"cn1", fmt.Sprint(e.Sequence)},
		[2]string{"cs4Label", "hash"}, [2]string{"cs4", e.Hash},
		[2]string{"cs5Label", "prevHash"}, [2]string{"cs5", e.PrevHash},
	)
	if id := correlationID(e); id != "" {
		ext = append(ext, [2]string{"cs6Label", "correlationId"}, [2]string{"cs6", id})
	}
	for i, kv := range ext {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(kv[0])
		b.WriteByte('=')
		b.WriteString(cefValue(kv[1], 4000))
	}
	if len(e.Details) > 0 {
		raw, _ := json.Marshal(e.Details)
		msg := " msg=" + cefValue(string(raw), 0)
		if b.Len()+len(msg) <= CEFMaxMessage {
			b.WriteString(msg)
		}
	}
	return b.String()
}
