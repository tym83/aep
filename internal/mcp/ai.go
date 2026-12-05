package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	aiStatusField             = "status"
	aiPhaseField              = "phase"
	aiGenerationField         = "generation"
	aiUsageTool               = "ai_usage"
	modelStatusTool           = "model_status"
	aiNameField               = "name"
	aiNamespaceField          = "namespace"
	aiDigestField             = "digest"
	aiObservedGenerationField = "observedGeneration"
)

// aiEvidence uses the caller's identity, never management-cluster credentials.
func (s *Server) aiEvidence(ctx context.Context, name string, a Args, sc scope) (Evidence, error) {
	e := Evidence{Rows: []map[string]any{}}
	rows, err := s.aiInventory(ctx, name, a, sc.token)
	if err != nil {
		return e, err
	}
	for _, raw := range rows {
		row, selected, err := aiProjection(raw, name)
		if err != nil {
			return e, err
		}
		if a.Service != "" && selected != a.Service {
			continue
		}
		if len(e.Rows) >= s.config.MaxRows {
			e.Truncated = true
			break
		}
		e.Rows = append(e.Rows, row)
	}
	return s.bounded(e), nil
}

func aiProjection(raw json.RawMessage, tool string) (map[string]any, string, error) {
	if tool == aiUsageTool {
		var v struct {
			Model                                        string
			Batch                                        bool
			InputTokens, OutputTokens, CachedInputTokens int64
		}
		if json.Unmarshal(raw, &v) != nil {
			return nil, "", errors.New("invalid AI usage")
		}
		// Count fields avoid the generic credential filter's token-name redaction.
		return map[string]any{"model": v.Model, "batch": v.Batch, "inputCount": v.InputTokens, "outputCount": v.OutputTokens, "cachedInputCount": v.CachedInputTokens}, v.Model, nil
	}
	var v struct {
		Name, Namespace string
		Generation      int64
		Status          struct {
			Phase, Digest      string
			ObservedGeneration int64
		}
	}
	if json.Unmarshal(raw, &v) != nil {
		return nil, "", errors.New("invalid AI model status")
	}
	return map[string]any{aiNameField: v.Name, aiNamespaceField: v.Namespace, aiGenerationField: v.Generation, aiStatusField: map[string]any{aiPhaseField: v.Status.Phase, aiDigestField: v.Status.Digest, aiObservedGenerationField: v.Status.ObservedGeneration}}, v.Name, nil
}

func (s *Server) aiInventory(ctx context.Context, tool string, a Args, token string) ([]json.RawMessage, error) {
	u, err := url.Parse(s.config.AIAPIURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || token == "" {
		return nil, errors.New("AI API HTTPS origin and caller token required")
	}
	resource := "models"
	if tool == aiUsageTool {
		resource = "usage"
	}
	u.Path = "/v1/organizations/" + url.PathEscape(a.Org) + "/ai/" + resource
	u.RawQuery = url.Values{"tier": {a.Tier}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("invalid AI request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	client := http.Client{Timeout: 15 * time.Second}
	if s.aiClient != nil {
		client = *s.aiClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("AI API unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("AI API returned status %d", resp.StatusCode)
	}
	return readAIInventory(resp.Body, a)
}

func readAIInventory(r io.Reader, a Args) ([]json.RawMessage, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 1048577))
	if err != nil || len(raw) > 1048576 {
		return nil, errors.New("AI API response exceeds limit or is unreadable")
	}
	var body struct {
		Object, Organization, Tier string
		Data                       []json.RawMessage
	}
	if json.Unmarshal(raw, &body) != nil || body.Object != "list" || body.Organization != a.Org || body.Tier != a.Tier || body.Data == nil {
		return nil, errors.New("invalid AI API scope or response")
	}
	return body.Data, nil
}
