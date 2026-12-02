package audit

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCozyAIReceiver(t *testing.T) {
	s := openTest(t)
	c := Credential{Token: strings.Repeat("c", 32), Source: "cozyai-gateway", Path: "/cozyai"}
	if err := ValidateCredentials([]Credential{c}); err != nil {
		t.Fatal(err)
	}
	r := Receiver{Spool: s, Credentials: []Credential{c}}
	e := Event{Version: Version, ID: "request-1", Time: "2026-12-02T10:00:00Z", Source: "forged", Actor: "service", Organization: "acme", Resource: "model/test", Action: "model.invoke", Hash: "forged", Details: map[string]any{"prompt": "private", "api_key": "secret", "requestID": "r1"}}
	send := func(path, token string, events []Event) int {
		body, _ := json.Marshal(events)
		q := httptest.NewRequest("POST", path, bytes.NewReader(body))
		q.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, q)
		return w.Code
	}
	if send("/cozyai", "wrong", []Event{e}) != 401 || send("/openchoreo", c.Token, []Event{e}) != 401 {
		t.Fatal("source isolation failed")
	}
	bad := e
	bad.Version = "other/v1"
	if send("/cozyai", c.Token, []Event{e, bad}) != 400 || len(s.Pending()) != 0 {
		t.Fatal("invalid batch partially accepted")
	}
	if send("/cozyai", c.Token, []Event{e}) != 204 {
		t.Fatal("valid batch rejected")
	}
	got := s.Pending()
	if len(got) != 1 || got[0].Source != c.Source || len(got[0].Details) != 1 || got[0].Details["requestID"] != "r1" {
		t.Fatalf("unsafe event: %+v", got)
	}
	if _, err := Verify(bytes.NewReader(JSONL(got)), "", got[0].Hash); err != nil {
		t.Fatal(err)
	}
}
