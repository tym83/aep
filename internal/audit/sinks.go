package audit

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type OpenSearch struct {
	URL, Index, Username, Password string
	Client                         *http.Client
	DeadLetters                    ObjectWriter
	// Category names the dead-letter prefix; default opensearch.
	Category string
}

func (s OpenSearch) Send(ctx context.Context, events []Event) error {
	return bulk(ctx, bulkRequest{
		system: "OpenSearch", url: s.URL, action: "index", index: s.Index, client: s.Client,
		deadLetters: s.DeadLetters, category: orDefault(s.Category, "opensearch"),
		authorize: func(r *http.Request) {
			if s.Username != "" {
				r.SetBasicAuth(s.Username, s.Password)
			}
		},
		document: func(e Event) any {
			raw, _ := json.Marshal(e.Details)
			// Preserve the sealed event while indexing details without dynamic field types.
			return struct {
				Event
				DetailsRaw string `json:"detailsRaw"`
			}{e, string(raw)}
		},
	}, events)
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// bulkRequest is one Elasticsearch-compatible _bulk delivery.
type bulkRequest struct {
	system, url, action, index, pipeline, category string
	client                                         *http.Client
	deadLetters                                    ObjectWriter
	authorize                                      func(*http.Request)
	document                                       func(Event) any
}

// bulk sends events with the sealed hash as document ID. Item 2xx succeed;
// 409 on create is the same document already indexed; permanent item 4xx
// go to the dead-letter store; everything else is retried.
func bulk(ctx context.Context, r bulkRequest, events []Event) error {
	if !strings.HasPrefix(r.url, "https://") && !strings.HasPrefix(r.url, "http://127.0.0.1:") {
		return &DeliveryError{Class: ClassConfig, Err: fmt.Errorf("%s requires HTTPS", r.system)}
	}
	var b bytes.Buffer
	for _, e := range events {
		m, _ := json.Marshal(map[string]any{r.action: map[string]string{"_index": r.index, "_id": e.Hash}})
		b.Write(m)
		b.WriteByte('\n')
		encoded, _ := json.Marshal(r.document(e))
		b.Write(encoded)
		b.WriteByte('\n')
	}
	target := strings.TrimRight(r.url, "/") + "/_bulk"
	if r.pipeline != "" {
		target += "?pipeline=" + url.QueryEscape(r.pipeline)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", target, &b)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	if r.authorize != nil {
		r.authorize(req)
	}
	c := r.client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return httpError(r.system, resp.StatusCode)
	}
	var result struct {
		Errors bool `json:"errors"`
		Items  []map[string]struct {
			Status int `json:"status"`
			Error  struct {
				Type   string `json:"type"`
				Reason string `json:"reason"`
			} `json:"error"`
		} `json:"items"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result); err != nil {
		return &DeliveryError{Class: ClassServer, Err: fmt.Errorf("%s bulk response: %w", r.system, err)}
	}
	if len(result.Items) != len(events) {
		return &DeliveryError{Class: ClassServer, Err: fmt.Errorf("%s incomplete or failed bulk", r.system)}
	}
	var failures []error
	for i, item := range result.Items {
		v, ok := item[r.action]
		if !ok {
			failures = append(failures, &DeliveryError{Class: ClassServer, Err: fmt.Errorf("%s missing %s result", r.system, r.action)})
			continue
		}
		if v.Status/100 == 2 || (r.action == "create" && v.Status == 409) {
			continue
		}
		if v.Status >= 400 && v.Status < 500 && v.Status != 408 && v.Status != 429 && v.Status != 401 && v.Status != 403 {
			if err := deadLetter(ctx, r.deadLetters, r.category, events[i], v.Error.Type, v.Error.Reason); err != nil {
				failures = append(failures, err)
			}
		} else {
			class, _ := Classify(httpError(r.system, v.Status))
			failures = append(failures, &DeliveryError{Class: class, Status: v.Status, Err: fmt.Errorf("%s retryable item status=%d error.type=%q error.reason=%q", r.system, v.Status, v.Error.Type, v.Error.Reason)})
		}
	}
	return errors.Join(failures...)
}

type Syslog struct {
	Address string
	TLS     *tls.Config
	// Format is json (default, the sealed event) or cef.
	Format string
}

func (s Syslog) Send(ctx context.Context, events []Event) error {
	cfg := s.TLS
	if cfg == nil {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: cfg}
	c, e := d.DialContext(ctx, "tcp", s.Address)
	if e != nil {
		return e
	}
	defer c.Close()
	if e = c.SetDeadline(time.Now().Add(30 * time.Second)); e != nil {
		return e
	}
	for _, v := range events {
		m := syslogMessage(v)
		if s.Format == "cef" {
			m = syslogCEF(v)
		}
		if _, e = fmt.Fprintf(c, "%d %s", len(m), m); e != nil {
			return e
		}
	}
	return confirmSyslog(c)
}

// confirmSyslog closes the sending side and waits for the receiver to close
// its side. Syslog over TCP has no acknowledgement, so a successful write only
// means the bytes reached the local socket buffer: a receiver that is
// restarting resets the connection and the batch would be acknowledged in the
// queue and lost. A reset or an error before the receiver closes is reported
// so that the batch is sent again; a receiver that keeps the connection open
// past the deadline is accepted as before.
func confirmSyslog(c net.Conn) error {
	tc, ok := c.(*tls.Conn)
	if !ok {
		return nil
	}
	if e := tc.CloseWrite(); e != nil {
		return e
	}
	if e := c.SetReadDeadline(time.Now().Add(syslogConfirmWait)); e != nil {
		return e
	}
	_, e := io.Copy(io.Discard, c)
	var ne net.Error
	if e == nil || errors.Is(e, io.EOF) || (errors.As(e, &ne) && ne.Timeout()) {
		return nil
	}
	return e
}

// syslogConfirmWait bounds the wait for the receiver to close the connection.
var syslogConfirmWait = 10 * time.Second

// RFC5424 permits at most six fractional digits in the header timestamp.
// Preserve the original precision in the JSON message and thus its chain hash.
func syslogMessage(e Event) string {
	timestamp := "-"
	if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
		timestamp = t.UTC().Format("2006-01-02T15:04:05.000000Z")
	}
	b, _ := json.Marshal(e)
	return fmt.Sprintf("<134>1 %s - aep-audit - event - %s", timestamp, b)
}

// syslogCEF is an RFC5424 record whose MSG is a CEF record, the form the
// Azure Monitor Agent and other CEF collectors parse.
func syslogCEF(e Event) string {
	timestamp := "-"
	if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
		timestamp = t.UTC().Format("2006-01-02T15:04:05.000000Z")
	}
	return fmt.Sprintf("<%d>1 %s - aep-audit - cef - %s", 128+severityToSyslog(CEFSeverity(e)), timestamp, CEF(e))
}

// severityToSyslog maps CEF severity to a syslog severity: 7+ error,
// 5-6 warning, 4 notice, lower informational.
func severityToSyslog(cef int) int {
	switch {
	case cef >= 7:
		return 3
	case cef >= 5:
		return 4
	case cef == 4:
		return 5
	}
	return 6
}

type ObjectWriter interface {
	Put(context.Context, string, []byte, string) error
}
type S3 struct{ Store ObjectWriter }

func (s S3) Send(ctx context.Context, events []Event) error {
	// Immutable chunks in UTC daily partitions; never rewrite a daily object.
	for start := 0; start < len(events); {
		end := start + 1
		stamp, err := time.Parse(time.RFC3339Nano, events[start].RecordedAt)
		if err != nil {
			return err
		}
		day := stamp.UTC().Format("2006-01-02")
		for end < len(events) && strings.HasPrefix(events[end].RecordedAt, day) {
			end++
		}
		p := events[start:end]
		key := fmt.Sprintf("%s/%s/%020d-%020d-%s.jsonl", events[start].Stream, day, p[0].Sequence, p[len(p)-1].Sequence, p[len(p)-1].Hash)
		if e := s.Store.Put(ctx, key, JSONL(p), "application/x-ndjson"); e != nil {
			return e
		}
		start = end
	}
	return nil
}
