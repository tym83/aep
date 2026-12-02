package changegitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Identity is an identity provider user as the decision API sees it: the
// username claim and the groups claim of the user's token.
type Identity struct {
	Username string
	Groups   []string
}

var (
	// ErrUnmapped means no enabled identity provider user matches.
	ErrUnmapped = errors.New("no identity provider user matches")
	// ErrAmbiguous means more than one user matches; none is chosen.
	ErrAmbiguous = errors.New("more than one identity provider user matches")
)

// Directory looks up identity provider users.
type Directory interface {
	ByUsername(ctx context.Context, username string) (Identity, error)
	// ByEmail matches only users whose email the identity provider verified.
	ByEmail(ctx context.Context, email string) (Identity, error)
}

// Keycloak reads users and their groups through the admin REST API with a
// confidential client's service account. The account needs the
// realm-management roles view-users and query-groups only.
type Keycloak struct {
	URL, Realm, ClientID, ClientSecret string
	HTTP                               *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

func (k *Keycloak) accessToken(ctx context.Context) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.token != "" && time.Now().Before(k.expires) {
		return k.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {k.ClientID}, "client_secret": {k.ClientSecret}}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(k.URL, "/")+"/realms/"+url.PathEscape(k.Realm)+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if e != nil {
		return "", e
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, e := k.HTTP.Do(req)
	if e != nil {
		return "", fmt.Errorf("identity provider token request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("identity provider token request: HTTP %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if e = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); e != nil || out.AccessToken == "" {
		return "", fmt.Errorf("invalid identity provider token response")
	}
	k.token = out.AccessToken
	k.expires = time.Now().Add(time.Duration(out.ExpiresIn)*time.Second - 30*time.Second)
	return k.token, nil
}

func (k *Keycloak) get(ctx context.Context, path string, out any) error {
	token, e := k.accessToken(ctx)
	if e != nil {
		return e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(k.URL, "/")+"/admin/realms/"+url.PathEscape(k.Realm)+path, nil)
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, e := k.HTTP.Do(req)
	if e != nil {
		return fmt.Errorf("identity provider request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("identity provider admin API: HTTP %d", resp.StatusCode)
	}
	if e = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); e != nil {
		return fmt.Errorf("invalid identity provider response")
	}
	return nil
}

type kcUser struct {
	ID            string `json:"id"`
	Username      string `json:"username"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"emailVerified"`
	Enabled       bool   `json:"enabled"`
}

func (k *Keycloak) find(ctx context.Context, field, value string, match func(kcUser) bool) (Identity, error) {
	var users []kcUser
	q := url.Values{field: {value}, "exact": {"true"}, "briefRepresentation": {"true"}, "max": {"5"}}
	if e := k.get(ctx, "/users?"+q.Encode(), &users); e != nil {
		return Identity{}, e
	}
	var found []kcUser
	for _, u := range users {
		if u.Enabled && match(u) {
			found = append(found, u)
		}
	}
	switch len(found) {
	case 0:
		return Identity{}, ErrUnmapped
	case 1:
	default:
		return Identity{}, ErrAmbiguous
	}
	var groups []struct {
		Path string `json:"path"`
	}
	if e := k.get(ctx, "/users/"+url.PathEscape(found[0].ID)+"/groups?briefRepresentation=true&max=1000", &groups); e != nil {
		return Identity{}, e
	}
	id := Identity{Username: found[0].Username}
	for _, g := range groups {
		id.Groups = append(id.Groups, g.Path)
	}
	return id, nil
}

func (k *Keycloak) ByUsername(ctx context.Context, username string) (Identity, error) {
	return k.find(ctx, "username", username, func(u kcUser) bool { return strings.EqualFold(u.Username, username) })
}

func (k *Keycloak) ByEmail(ctx context.Context, email string) (Identity, error) {
	return k.find(ctx, "email", email, func(u kcUser) bool { return u.EmailVerified && strings.EqualFold(u.Email, email) })
}
