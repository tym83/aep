package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// aiEvidence uses the caller's identity, never management-cluster credentials.
func (s *Server) aiEvidence(ctx context.Context, name string, a Args, sc scope) (Evidence, error) {
	e := Evidence{Rows: []map[string]any{}}
	u, err := url.Parse(s.config.AIAPIURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || sc.token == "" {
		return e, fmt.Errorf("AI API HTTPS origin and caller token required")
	}
	resource := "models"
	if name == "ai_usage" {
		resource = "usage"
	}
	u.Path = "/v1/organizations/" + url.PathEscape(a.Org) + "/ai/" + resource
	u.RawQuery = url.Values{"tier": {a.Tier}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return e, fmt.Errorf("invalid AI request")
	}
	req.Header.Set("Authorization", "Bearer "+sc.token)
	req.Header.Set("Accept", "application/json")
	client := http.Client{Timeout: 15 * time.Second}
	if s.aiClient != nil {
		client = *s.aiClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return e, fmt.Errorf("AI API unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return e, fmt.Errorf("AI API returned status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1048577))
	if err != nil || len(raw) > 1048576 {
		return e, fmt.Errorf("AI API response exceeds limit or is unreadable")
	}
	var body struct {
		Object, Organization, Tier string
		Data                       []map[string]json.RawMessage
	}
	if json.Unmarshal(raw, &body) != nil || body.Object != "list" || body.Organization != a.Org || body.Tier != a.Tier || body.Data == nil {
		return e, fmt.Errorf("invalid AI API scope or response")
	}
	for _, item := range body.Data {
		row := map[string]any{}
		field := "name"
		fields := []string{"name", "namespace", "generation"}
		if name == "ai_usage" {
			field = "model"
			fields = []string{"model", "batch", "inputTokens", "outputTokens", "cachedInputTokens"}
		}
		var selected string
		_ = json.Unmarshal(item[field], &selected)
		if a.Service != "" && selected != a.Service {
			continue
		}
		if len(e.Rows) >= s.config.MaxRows {
			e.Truncated = true
			break
		}
		for _, key := range fields {
			if v, ok := item[key]; ok {
				var x any
				decoder := json.NewDecoder(strings.NewReader(string(v)))
				decoder.UseNumber()
				if decoder.Decode(&x) != nil {
					return e, fmt.Errorf("invalid AI field")
				}
				outputKey := key
				if name == "ai_usage" {
					outputKey = strings.ReplaceAll(strings.ReplaceAll(key, "Tokens", "Count"), "tokens", "count")
				}
				row[outputKey] = x
			}
		}
		if name == "model_status" {
			status := map[string]json.RawMessage{}
			_ = json.Unmarshal(item["status"], &status)
			safe := map[string]any{}
			for _, key := range []string{"phase", "digest", "observedGeneration"} {
				if v, ok := status[key]; ok {
					var x any
					decoder := json.NewDecoder(strings.NewReader(string(v)))
					decoder.UseNumber()
					if decoder.Decode(&x) != nil {
						return e, fmt.Errorf("invalid model status")
					}
					safe[key] = x
				}
			}
			row["status"] = safe
		}
		e.Rows = append(e.Rows, row)
	}
	return s.bounded(e), nil
}
