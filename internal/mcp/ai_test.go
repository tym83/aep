package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tym83/aep/internal/authn"
)

func TestAIToolsScopeAndProjection(t *testing.T) {
	s := fixture(t)
	calls := 0
	mode := "ok"
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer caller" || r.URL.Query().Get("tier") != "prod" {
			t.Error("invalid request")
		}
		if mode == "redirect" {
			http.Redirect(w, r, "https://foreign.example", http.StatusFound)
			return
		}
		org := "acme"
		if mode == "foreign" {
			org = "other"
		}
		data := []any{map[string]any{"name": "llama", "status": map[string]any{"phase": "Ready", "key": "secret-material"}, "spec": "private"}}
		if strings.HasSuffix(r.URL.Path, "/usage") {
			data = []any{map[string]any{"model": "llama", "inputTokens": 9223372036854775807, "outputTokens": 2, "secret": "private"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "organization": org, "tier": "prod", "data": data})
	}))
	defer up.Close()
	s.config.AIAPIURL = up.URL
	s.aiClient = up.Client()
	ctx := context.WithValue(context.Background(), contextKey{}, scope{org: "acme", tiers: []string{"prod"}, token: "caller"})
	for _, name := range []string{"ai_usage", "model_status"} {
		for _, args := range []Args{{Org: "other", Tier: "prod"}, {Org: "acme", Tier: "../prod"}, {Org: "acme"}} {
			before := calls
			if _, err := s.query(ctx, name, args); err == nil || calls != before {
				t.Fatal("invalid scope accessed upstream")
			}
		}
		out, err := s.query(ctx, name, Args{Org: "acme", Tier: "prod"})
		if err != nil || len(out.Rows) != 1 {
			t.Fatalf("%+v %v", out, err)
		}
		b, _ := json.Marshal(out)
		if strings.Contains(string(b), "private") || strings.Contains(string(b), "secret-material") {
			t.Fatal(string(b))
		}
		if name == "ai_usage" && !strings.Contains(string(b), "9223372036854775807") {
			t.Fatal("lost integer precision")
		}
		out, err = s.query(ctx, name, Args{Org: "acme", Tier: "prod", Service: "other"})
		if err != nil || len(out.Rows) != 0 {
			t.Fatal("model filter failed")
		}
	}
	for _, m := range []string{"redirect", "foreign"} {
		mode = m
		if _, err := s.query(ctx, "model_status", Args{Org: "acme", Tier: "prod"}); err == nil {
			t.Fatal(m)
		}
	}
	s.config.AIAPIURL = "http://insecure"
	if _, err := s.query(ctx, "model_status", Args{Org: "acme", Tier: "prod"}); err == nil {
		t.Fatal("HTTP accepted")
	}
}

func TestAIMembershipsDoNotGrantInfrastructureReads(t *testing.T) {
	s := fixture(t)
	for _, role := range []string{"finance", "approver"} {
		sc, err := s.resolve(context.Background(), &authn.Identity{Groups: []string{"/aep-acme-" + role}})
		if err != nil || !sc.aiOnly {
			t.Fatalf("%s: %+v %v", role, sc, err)
		}
		ctx := context.WithValue(context.Background(), contextKey{}, sc)
		if _, err := s.query(ctx, "cluster_health", Args{Org: "acme", Tier: "prod"}); err == nil {
			t.Fatal("AI membership granted infrastructure access")
		}
	}
}
