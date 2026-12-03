package alertnotifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Result is the outcome of one vendor call.
type Result struct {
	// Status is the HTTP status, 0 for transport failures.
	Status int
	// Done means the vendor accepted the action.
	Done bool
	// Pending is an asynchronous request to confirm later (JSM).
	Pending string
	// Ref is the vendor's identifier of the incident.
	Ref string
	// Permanent failures go to the dead letter state at once.
	Permanent  bool
	RetryAfter time.Duration
	Err        error
}

// Adapter speaks one vendor protocol.
type Adapter interface {
	// Send delivers action for g with the destination credential.
	Send(ctx context.Context, action string, g *Group, d *Delivery, credential string) Result
	// Confirm polls an asynchronous request returned by Send.
	Confirm(ctx context.Context, action string, g *Group, d *Delivery, credential string) Result
}

const maxResponse = 64 << 10

// call posts or gets JSON and classifies the response.
func call(ctx context.Context, c *http.Client, method, endpoint string, header http.Header, body any) (Result, []byte) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return Result{Err: err, Permanent: true}, nil
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return Result{Err: err, Permanent: true}, nil
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "aep-alert-notifier")
	resp, err := c.Do(req)
	if err != nil {
		return Result{Err: fmt.Errorf("%s unreachable: %s", host(endpoint), transportReason(err))}, nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	r := Result{Status: resp.StatusCode}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		r.Done = true
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout:
		r.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), time.Now())
		r.Err = fmt.Errorf("%s answered %d", host(endpoint), resp.StatusCode)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		r.Permanent, r.Err = true, fmt.Errorf("%s redirected (%d); redirects are refused", host(endpoint), resp.StatusCode)
	default:
		r.Permanent, r.Err = true, fmt.Errorf("%s rejected the request (%d): %s", host(endpoint), resp.StatusCode, vendorMessage(data))
	}
	return r, data
}

func host(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "vendor"
	}
	return u.Host
}

// transportReason drops URLs from transport errors.
func transportReason(err error) string {
	var ue *url.Error
	if e, ok := err.(*url.Error); ok {
		ue = e
		if ue.Timeout() {
			return "timeout"
		}
		return clip(ue.Err.Error(), 200)
	}
	return clip(err.Error(), 200)
}

// vendorMessage extracts a short error message, never echoing request data.
func vendorMessage(data []byte) string {
	var v struct {
		Message string   `json:"message"`
		Errors  []string `json:"errors"`
	}
	if json.Unmarshal(data, &v) == nil {
		msg := v.Message
		if len(v.Errors) > 0 {
			msg = strings.TrimSpace(msg + " " + strings.Join(v.Errors, "; "))
		}
		if msg != "" {
			return clip(msg, 300)
		}
	}
	return "no error message"
}

// retryAfter parses seconds or an HTTP date; it is capped at one hour.
func retryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	var d time.Duration
	if s, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && s >= 0 {
		d = time.Duration(s) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = t.Sub(now)
	}
	if d < 0 {
		return 0
	}
	return min(d, time.Hour)
}

// PagerDuty speaks Events API v2.
type PagerDuty struct {
	BaseURL string
	HTTP    *http.Client
}

var pagerDutySeverity = map[string]string{"critical": "critical", "error": "error", "warning": "warning", "info": "info"}

// Send posts trigger or resolve with the group's dedup key.
func (p *PagerDuty) Send(ctx context.Context, action string, g *Group, _ *Delivery, key string) Result {
	event := map[string]any{"routing_key": key, "event_action": action, "dedup_key": g.DedupKey}
	if action == ActionTrigger {
		details := map[string]any{}
		for k, v := range g.Sample.Details {
			details[k] = v
		}
		details["route"], details["firing"] = g.Route, firingCount(g)
		for k, v := range g.Labels {
			details[k] = v
		}
		event["payload"] = map[string]any{
			"summary":        clip(g.Summary, 1024),
			"source":         source(g),
			"severity":       pagerDutySeverity[g.Severity],
			"timestamp":      g.FiringSince.UTC().Format(time.RFC3339),
			"component":      g.Sample.Component,
			"group":          g.Sample.Project,
			"class":          g.Sample.Rule,
			"custom_details": details,
		}
		event["client"] = "AEP alert notifier"
	}
	r, data := call(ctx, p.HTTP, http.MethodPost, p.BaseURL+"/v2/enqueue", nil, event)
	if r.Done {
		var v struct {
			DedupKey string `json:"dedup_key"`
		}
		_ = json.Unmarshal(data, &v)
		r.Ref = v.DedupKey
		if r.Ref == "" {
			r.Ref = g.DedupKey
		}
	}
	if r.Status == http.StatusBadRequest {
		r.Permanent = true
	}
	return r
}

// Confirm is never needed: PagerDuty accepts events synchronously.
func (p *PagerDuty) Confirm(context.Context, string, *Group, *Delivery, string) Result {
	return Result{Done: true}
}

func firingCount(g *Group) int {
	n := 0
	for _, m := range g.Members {
		if m.Status == StatusFiring {
			n++
		}
	}
	return n
}

func source(g *Group) string {
	parts := []string{}
	for _, v := range []string{g.Sample.Tier, g.Sample.Project, g.Sample.Component, g.Sample.Environment} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	if len(parts) == 0 {
		return "aep"
	}
	return strings.Join(parts, "/")
}

// JSM speaks the Jira Service Management Ops alert API of an API
// integration (GenieKey): asynchronous create and close, confirmed through
// the request status endpoint.
type JSM struct {
	BaseURL string
	HTTP    *http.Client
}

var jsmPriority = map[string]string{"critical": "P1", "error": "P2", "warning": "P3", "info": "P5"}

func (j *JSM) header(key string) http.Header {
	return http.Header{"Authorization": {"GenieKey " + key}}
}

// Send creates the alert with the dedup key as alias, or closes it by its
// alert ID (by alias when the create was never confirmed).
func (j *JSM) Send(ctx context.Context, action string, g *Group, d *Delivery, key string) Result {
	var endpoint string
	var body map[string]any
	if action == ActionTrigger {
		details := map[string]string{"route": g.Route, "dedupKey": g.DedupKey}
		for k, v := range g.Labels {
			details[k] = v
		}
		for k, v := range g.Sample.Details {
			if len(details) < 40 {
				details[k] = clip(v, 500)
			}
		}
		tags := []string{"aep", "severity:" + g.Severity}
		for _, k := range []string{"tier", "project", "environment"} {
			if v := g.Labels[k]; v != "" {
				tags = append(tags, clip(k+":"+v, 50))
			}
		}
		endpoint = j.BaseURL + "/v2/alerts"
		body = map[string]any{
			"message":     clip(g.Summary, 130),
			"alias":       g.DedupKey,
			"description": clip(g.Summary, 15000),
			"priority":    jsmPriority[g.Severity],
			"source":      "aep",
			"entity":      clip(source(g), 512),
			"tags":        tags,
			"details":     details,
		}
	} else {
		identifier, kind := d.VendorRef, "id"
		if identifier == "" {
			identifier, kind = g.DedupKey, "alias"
		}
		endpoint = j.BaseURL + "/v2/alerts/" + url.PathEscape(identifier) + "/close?identifierType=" + kind
		body = map[string]any{"source": "aep", "note": "Resolved in AEP"}
	}
	r, data := call(ctx, j.HTTP, http.MethodPost, endpoint, j.header(key), body)
	if action == ActionResolve && r.Status == http.StatusNotFound {
		// The alert is already gone: nothing is left open.
		return Result{Status: r.Status, Done: true, Ref: d.VendorRef}
	}
	if !r.Done {
		return r
	}
	var v struct {
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal(data, &v) != nil || v.RequestID == "" {
		// No request to follow: the vendor accepted the action.
		return r
	}
	return Result{Status: r.Status, Pending: v.RequestID}
}

// Confirm reads the request status; the action counts as delivered only
// once JSM processed it successfully.
func (j *JSM) Confirm(ctx context.Context, action string, g *Group, d *Delivery, key string) Result {
	r, data := call(ctx, j.HTTP, http.MethodGet, j.BaseURL+"/v2/alerts/requests/"+url.PathEscape(d.Pending), j.header(key), nil)
	if r.Status == http.StatusNotFound {
		// Not processed yet.
		return Result{Status: r.Status, Pending: d.Pending, Err: fmt.Errorf("request not processed yet")}
	}
	if !r.Done {
		return r
	}
	var v struct {
		Data struct {
			Success   *bool  `json:"success"`
			IsSuccess *bool  `json:"isSuccess"`
			Status    string `json:"status"`
			AlertID   string `json:"alertId"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &v) != nil {
		return Result{Status: r.Status, Err: fmt.Errorf("unreadable request status")}
	}
	ok := (v.Data.IsSuccess != nil && *v.Data.IsSuccess) || (v.Data.Success != nil && *v.Data.Success)
	if ok {
		ref := v.Data.AlertID
		if ref == "" {
			ref = d.VendorRef
		}
		return Result{Status: r.Status, Done: true, Ref: ref}
	}
	if v.Data.IsSuccess == nil && v.Data.Success == nil {
		return Result{Status: r.Status, Pending: d.Pending, Err: fmt.Errorf("request still processing")}
	}
	if action == ActionResolve && strings.Contains(strings.ToLower(v.Data.Status), "not exist") {
		return Result{Status: r.Status, Done: true, Ref: d.VendorRef}
	}
	// Processing failed; send the action again.
	return Result{Status: r.Status, Err: fmt.Errorf("JSM request failed: %s", clip(v.Data.Status, 200))}
}

// RCA forwards firing alerts to the SRE agent's analyze endpoint.
type RCA struct {
	URL          string
	Organization string
	HTTP         *http.Client
}

// RCAPath is the SRE agent analyze route.
const RCAPath = "/api/v1alpha1/rca-agent/analyze"

// Send posts the Observer payload as received, or one built from the group.
func (a *RCA) Send(ctx context.Context, _ string, g *Group, _ *Delivery, _ string) Result {
	var body any = g.Sample.Analyze
	if len(g.Sample.Analyze) == 0 {
		body = map[string]any{
			"namespace": a.Organization, "project": g.Sample.Project, "component": g.Sample.Component, "environment": g.Sample.Environment,
			"alert": map[string]any{"id": g.Sample.Occurrence, "value": 1, "timestamp": g.Sample.StartsAt.UTC().Format(time.RFC3339), "rule": map[string]any{"name": g.Sample.Rule, "severity": g.Severity, "description": g.Summary}},
			"meta":  map[string]any{"dedupKey": g.DedupKey, "tier": g.Sample.Tier, "source": g.Sample.Source},
		}
	}
	r, _ := call(ctx, a.HTTP, http.MethodPost, strings.TrimRight(a.URL, "/")+RCAPath, nil, body)
	return r
}

// Confirm is never needed.
func (a *RCA) Confirm(context.Context, string, *Group, *Delivery, string) Result {
	return Result{Done: true}
}
