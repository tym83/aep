package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/tym83/aep/internal/objectstore"
)

// SplunkHEC delivers events to a Splunk HTTP Event Collector as JSON event
// envelopes. With Ack, a batch counts as delivered only after the indexer
// acknowledged it; without, HEC's 200 means accepted, not indexed.
type SplunkHEC struct {
	URL, Token                string
	Index, Source, Sourcetype string
	Ack                       bool
	// Channel identifies the client for indexer acknowledgement.
	Channel     string
	Client      *http.Client
	DeadLetters ObjectWriter
	Category    string
	// AckTimeout bounds acknowledgement polling; default 60s.
	AckTimeout time.Duration
}

func (s SplunkHEC) endpoint(path string) string {
	base := strings.TrimRight(s.URL, "/")
	base = strings.TrimSuffix(base, "/services/collector/event")
	base = strings.TrimSuffix(base, "/services/collector")
	return base + path
}

func (s SplunkHEC) envelope(e Event) []byte {
	m := map[string]any{"event": e, "host": "aep", "sourcetype": orDefault(s.Sourcetype, "aep:audit"), "source": orDefault(s.Source, "aep:"+e.Stream)}
	if t, err := time.Parse(time.RFC3339Nano, e.Time); err == nil {
		m["time"] = float64(t.UnixMicro()) / 1e6
	}
	if s.Index != "" {
		m["index"] = s.Index
	}
	fields := map[string]any{"aep_id": e.ID, "aep_hash": e.Hash}
	if e.Organization != "" {
		fields["aep_organization"] = e.Organization
	}
	m["fields"] = fields
	b, _ := json.Marshal(m)
	return b
}

func (s SplunkHEC) post(ctx context.Context, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", s.endpoint(path), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Splunk "+s.Token)
	req.Header.Set("Content-Type", "application/json")
	if s.Ack {
		req.Header.Set("X-Splunk-Request-Channel", s.Channel)
	}
	c := s.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	return c.Do(req)
}

func (s SplunkHEC) Send(ctx context.Context, events []Event) error {
	if !strings.HasPrefix(s.URL, "https://") && !strings.HasPrefix(s.URL, "http://127.0.0.1:") {
		return &DeliveryError{Class: ClassConfig, Err: fmt.Errorf("Splunk HEC requires HTTPS")}
	}
	var body []byte
	for _, e := range events {
		body = append(body, s.envelope(e)...)
		body = append(body, '\n')
	}
	resp, err := s.post(ctx, "/services/collector/event", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var result struct {
		Code  int    `json:"code"`
		AckID *int64 `json:"ackId"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result)
	if resp.StatusCode == 400 || resp.StatusCode == 413 {
		// HEC rejects the whole request for one bad event: isolate it.
		if len(events) > 1 {
			for _, e := range events {
				if err := s.Send(ctx, []Event{e}); err != nil {
					return err
				}
			}
			return nil
		}
		return deadLetter(ctx, s.DeadLetters, orDefault(s.Category, "splunk"), events[0], "hec_rejected", fmt.Sprintf("HTTP %d code %d", resp.StatusCode, result.Code))
	}
	if resp.StatusCode/100 != 2 {
		return httpError("Splunk HEC", resp.StatusCode)
	}
	if !s.Ack {
		return nil
	}
	if result.AckID == nil {
		return &DeliveryError{Class: ClassUnacknowledged, Err: fmt.Errorf("Splunk HEC returned no ackId; enable indexer acknowledgement on the token")}
	}
	return s.waitAck(ctx, *result.AckID)
}

func (s SplunkHEC) waitAck(ctx context.Context, id int64) error {
	timeout := s.AckTimeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	deadline := time.Now().Add(timeout)
	body, _ := json.Marshal(map[string]any{"acks": []int64{id}})
	for {
		resp, err := s.post(ctx, "/services/collector/ack", body)
		if err != nil {
			return err
		}
		var result struct {
			Acks map[string]bool `json:"acks"`
		}
		status := resp.StatusCode
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result)
		resp.Body.Close()
		if status/100 != 2 {
			return httpError("Splunk HEC ack", status)
		}
		if result.Acks[fmt.Sprint(id)] {
			return nil
		}
		if time.Now().After(deadline) {
			return &DeliveryError{Class: ClassUnacknowledged, Err: fmt.Errorf("Splunk HEC ack %d not confirmed within %s", id, timeout)}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Elastic delivers ECS documents to an Elasticsearch data stream with the
// bulk create operation; the sealed hash is the document ID, so a retried
// event is a 409 conflict and counts as delivered.
type Elastic struct {
	URL, DataStream, Pipeline  string
	APIKey, Username, Password string
	Client                     *http.Client
	DeadLetters                ObjectWriter
	Category                   string
}

func (s Elastic) Send(ctx context.Context, events []Event) error {
	return bulk(ctx, bulkRequest{
		system: "Elasticsearch", url: s.URL, action: "create", index: s.DataStream, pipeline: s.Pipeline,
		client: s.Client, deadLetters: s.DeadLetters, category: orDefault(s.Category, "elastic"),
		authorize: func(r *http.Request) {
			switch {
			case s.APIKey != "":
				r.Header.Set("Authorization", "ApiKey "+s.APIKey)
			case s.Username != "":
				r.SetBasicAuth(s.Username, s.Password)
			}
		},
		document: func(e Event) any { return ECS(e) },
	}, events)
}

// tlsConfig trusts the system roots plus an optional PEM bundle and
// presents an optional client certificate.
func tlsConfig(ca []byte, certPEM, keyPEM []byte, serverName string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName}
	if len(ca) > 0 {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("CA bundle contains no PEM certificate")
		}
		cfg.RootCAs = pool
	}
	if len(certPEM) > 0 || len(keyPEM) > 0 {
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			return nil, fmt.Errorf("client certificate: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

func httpClient(cfg *tls.Config) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = cfg
	t.Proxy = nil
	return &http.Client{Timeout: 30 * time.Second, Transport: t}
}

// BuildSink builds the sink of one organization destination from its
// configuration, credential Secret data and CA bundle.
func BuildSink(org string, d DestinationConfig, credentials map[string][]byte, ca []byte, deadLetters ObjectWriter) (Sink, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	if d.CredentialsSecret != "" {
		if missing := d.MissingKeys(credentials); len(missing) > 0 && d.Type != TypeSyslog && d.Type != TypeOpenSearch {
			return nil, fmt.Errorf("credentials Secret lacks %s", strings.Join(missing, ", "))
		}
	}
	host := d.Endpoint
	if d.Type == TypeSyslog {
		host, _, _ = net.SplitHostPort(d.Endpoint)
	} else if i := strings.Index(strings.TrimPrefix(host, "https://"), "/"); i >= 0 {
		host = strings.TrimPrefix(host, "https://")[:i]
	} else {
		host = strings.TrimPrefix(host, "https://")
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	var cert, key []byte
	if d.Type == TypeSyslog {
		cert, key = credentials["tls.crt"], credentials["tls.key"]
	}
	cfg, err := tlsConfig(ca, cert, key, host)
	if err != nil {
		return nil, err
	}
	category := "org/" + org + "/" + d.Name
	str := func(k string) string { return strings.TrimSpace(string(credentials[k])) }
	switch d.Type {
	case TypeSplunkHEC:
		o := SplunkOptions{}
		if d.Splunk != nil {
			o = *d.Splunk
		}
		sum := sha256.Sum256([]byte(org + "/" + d.Name))
		channel := fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
		return SplunkHEC{URL: d.Endpoint, Token: str("token"), Index: o.Index, Source: o.Source, Sourcetype: o.Sourcetype, Ack: o.Ack, Channel: channel, Client: httpClient(cfg), DeadLetters: deadLetters, Category: category}, nil
	case TypeElastic:
		stream := "logs-aep.audit-" + org
		pipeline := ""
		if d.Elastic != nil {
			stream = orDefault(d.Elastic.DataStream, stream)
			pipeline = d.Elastic.Pipeline
		}
		return Elastic{URL: d.Endpoint, DataStream: stream, Pipeline: pipeline, APIKey: str("apiKey"), Username: str("username"), Password: str("password"), Client: httpClient(cfg), DeadLetters: deadLetters, Category: category}, nil
	case TypeOpenSearch:
		index := "aep-audit-" + org
		if d.OpenSearch != nil {
			index = orDefault(d.OpenSearch.Index, index)
		}
		return OpenSearch{URL: d.Endpoint, Index: index, Username: str("username"), Password: str("password"), Client: httpClient(cfg), DeadLetters: deadLetters, Category: category}, nil
	case TypeSyslog:
		return Syslog{Address: d.Endpoint, TLS: cfg, Format: orDefault(d.Format, "json")}, nil
	case TypeS3:
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.TLSClientConfig = cfg
		store, err := objectstore.NewStatic(d.Endpoint, d.S3.Bucket, orDefault(d.S3.Prefix, "aep-audit/"+org), d.S3.Region, str("accessKeyID"), str("secretAccessKey"), str("sessionToken"), t)
		if err != nil {
			return nil, err
		}
		return S3{Store: store}, nil
	}
	return nil, fmt.Errorf("unsupported destination type %s", d.Type)
}
