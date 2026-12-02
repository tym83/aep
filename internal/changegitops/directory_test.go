package changegitops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestKeycloakDirectory(t *testing.T) {
	users := map[string][]map[string]any{
		"username=bob":           {{"id": "1", "username": "bob", "enabled": true}},
		"username=gone":          {{"id": "2", "username": "gone", "enabled": false}},
		"email=bob@example.org":  {{"id": "1", "username": "bob", "email": "bob@example.org", "emailVerified": true, "enabled": true}},
		"email=eve@example.org":  {{"id": "3", "username": "eve", "email": "eve@example.org", "emailVerified": false, "enabled": true}},
		"email=twin@example.org": {{"id": "4", "username": "a", "email": "twin@example.org", "emailVerified": true, "enabled": true}, {"id": "5", "username": "b", "email": "twin@example.org", "emailVerified": true, "enabled": true}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/aep/protocol/openid-connect/token":
			if r.FormValue("client_secret") != "s3cret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "expires_in": 300})
		case "/admin/realms/aep/users":
			q := r.URL.Query()
			if r.Header.Get("Authorization") != "Bearer t" || q.Get("exact") != "true" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			key := "username=" + q.Get("username")
			if q.Get("email") != "" {
				key = "email=" + q.Get("email")
			}
			_ = json.NewEncoder(w).Encode(users[key])
		case "/admin/realms/aep/users/1/groups":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"path": "/aep-acme-approver"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	k := &Keycloak{URL: srv.URL, Realm: "aep", ClientID: "aep-change-gitops", ClientSecret: "s3cret", HTTP: srv.Client()}
	ctx := context.Background()
	if id, e := k.ByUsername(ctx, "bob"); e != nil || id.Username != "bob" || len(id.Groups) != 1 || id.Groups[0] != "/aep-acme-approver" {
		t.Fatalf("%+v %v", id, e)
	}
	if id, e := k.ByEmail(ctx, "bob@example.org"); e != nil || id.Username != "bob" {
		t.Fatalf("%+v %v", id, e)
	}
	for _, tc := range []struct {
		lookup func() error
		want   error
	}{
		{func() error { _, e := k.ByUsername(ctx, "gone"); return e }, ErrUnmapped},
		{func() error { _, e := k.ByUsername(ctx, "nobody"); return e }, ErrUnmapped},
		{func() error { _, e := k.ByEmail(ctx, "eve@example.org"); return e }, ErrUnmapped},
		{func() error { _, e := k.ByEmail(ctx, "twin@example.org"); return e }, ErrAmbiguous},
	} {
		if e := tc.lookup(); !errors.Is(e, tc.want) {
			t.Fatalf("got %v, want %v", e, tc.want)
		}
	}
}
