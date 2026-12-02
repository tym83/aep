//go:build e2e

package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// secretsConfig enables the OpenBao journey of an Organization on a managed
// ControlPlane. passwordsFile is a JSON object of username to password for
// the users below; it is read only to fill the identity provider's login
// form, and neither passwords nor OpenBao tokens are logged.
type secretsConfig struct {
	Organization, URL, PasswordsFile string
	// developer and auditor are required; platform, when present, removes
	// the written key if the developer cannot.
	Users map[string]string
	// The loopback redirect the OIDC role allows; default the bao CLI's.
	RedirectURI string
}

func validateSecrets(c *secretsConfig) error {
	if c == nil {
		return nil
	}
	if !dnsName.MatchString(c.Organization) || !validURL(c.URL) || c.PasswordsFile == "" {
		return fmt.Errorf("secrets.organization, secrets.url and secrets.passwordsFile required")
	}
	if c.Users["developer"] == "" || c.Users["auditor"] == "" {
		return fmt.Errorf("secrets.users.developer and secrets.users.auditor required")
	}
	if c.RedirectURI == "" {
		c.RedirectURI = "http://localhost:8250/oidc/callback"
	}
	return nil
}

func TestSecrets(t *testing.T) {
	if *configPath == "" {
		t.Skip("no config supplied; local tests make no stand requests")
	}
	c, err := loadConfig(*configPath)
	if err != nil {
		t.Fatal(err)
	}
	if c.Secrets == nil {
		t.Skip("secrets section not configured")
	}
	s := newSuite(t, c)
	t.Run("openbao-oidc-tiers", func(t *testing.T) { x := *s; x.t = t; x.openbao() })
}

// bao calls the OpenBao HTTP API and returns the status and decoded body.
func (s *suite) bao(method, route, tok string, body any) (int, map[string]any) {
	s.t.Helper()
	var reader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(s.c.Secrets.URL, "/")+"/v1/"+route, reader)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("X-Vault-Token", tok)
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		s.t.Fatalf("openbao %s %s: transport failed (details redacted)", method, strings.SplitN(route, "?", 2)[0])
	}
	defer resp.Body.Close()
	out := map[string]any{}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

var formAction = regexp.MustCompile(`action="([^"]+)"`)

// baoLogin signs in with the OIDC method without a browser: OpenBao issues
// the identity provider URL for the loopback redirect, the login form is
// submitted with the user's password, and the code and state of the
// redirect complete the callback.
func (s *suite) baoLogin(user, role string) (string, error) {
	b, err := os.ReadFile(s.c.Secrets.PasswordsFile)
	if err != nil {
		return "", fmt.Errorf("passwords file cannot be read (path redacted)")
	}
	var passwords map[string]string
	if json.Unmarshal(b, &passwords) != nil || passwords[user] == "" {
		return "", fmt.Errorf("passwords file has no password for %s", user)
	}
	code, v := s.bao("POST", "auth/oidc/oidc/auth_url", "", map[string]any{"role": role, "redirect_uri": s.c.Secrets.RedirectURI})
	authURL := str(v, "data.auth_url")
	if code != 200 || authURL == "" {
		return "", fmt.Errorf("auth_url for role %s: HTTP %d", role, code)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := browser.Get(authURL)
	if err != nil {
		return "", fmt.Errorf("identity provider unreachable (details redacted)")
	}
	page, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	m := formAction.FindSubmatch(page)
	if resp.StatusCode != 200 || m == nil {
		return "", fmt.Errorf("identity provider returned no login form (HTTP %d)", resp.StatusCode)
	}
	resp, err = browser.PostForm(html.UnescapeString(string(m[1])), url.Values{"username": {user}, "password": {passwords[user]}, "credentialId": {""}})
	if err != nil {
		return "", fmt.Errorf("login form submission failed (details redacted)")
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("code") == "" {
		return "", fmt.Errorf("login of %s did not redirect with a code (HTTP %d)", user, resp.StatusCode)
	}
	q := url.Values{"code": {loc.Query().Get("code")}, "state": {loc.Query().Get("state")}}
	code, v = s.bao("GET", "auth/oidc/oidc/callback?"+q.Encode(), "", nil)
	tok := str(v, "auth.client_token")
	if code != 200 || tok == "" {
		return "", fmt.Errorf("callback for %s: HTTP %d", user, code)
	}
	return tok, nil
}

func (s *suite) openbao() {
	c := s.c.Secrets
	role := func(r string) string { return "aep-" + c.Organization + "-" + r }
	mount := func(tier string) string { return "aep/" + c.Organization + "/" + tier }
	developer, err := s.baoLogin(c.Users["developer"], role("developer"))
	if err != nil {
		s.t.Fatal(err)
	}
	key := s.name("bao")
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		s.t.Fatal(err)
	}
	payload := map[string]any{"data": map[string]any{"value": hex.EncodeToString(value)}}
	// Registered before the write: a lost response must not strand the key.
	s.t.Cleanup(func() {
		for _, tier := range []string{"nonprod", "prod"} {
			code, _ := s.bao("DELETE", mount(tier)+"/metadata/"+key, developer, nil)
			if (code == 403 || code == 401) && c.Users["platform"] != "" {
				platform, err := s.baoLogin(c.Users["platform"], role("platform"))
				if err != nil {
					s.t.Errorf("cleanup login: %v", err)
					continue
				}
				code, _ = s.bao("DELETE", mount(tier)+"/metadata/"+key, platform, nil)
			}
			if code != 204 && code != 200 && code != 404 && !(tier == "prod" && (code == 403 || code == 401)) {
				s.t.Errorf("cleanup of %s/%s: HTTP %d", tier, key, code)
			}
		}
	})
	if code, _ := s.bao("POST", mount("nonprod")+"/data/"+key, developer, payload); code != 200 && code != 204 {
		s.t.Fatalf("developer write to nonprod: HTTP %d", code)
	}
	if code, _ := s.bao("GET", mount("nonprod")+"/data/"+key, developer, nil); code != 200 {
		s.t.Fatalf("developer read of nonprod: HTTP %d", code)
	}
	if code, _ := s.bao("POST", mount("prod")+"/data/"+key, developer, payload); code != 403 {
		s.t.Fatalf("developer write to prod: HTTP %d, want 403", code)
	}
	auditor, err := s.baoLogin(c.Users["auditor"], role("auditor"))
	if err != nil {
		s.t.Fatal(err)
	}
	code, v := s.bao("LIST", mount("nonprod")+"/metadata/", auditor, nil)
	keys, _ := field(v, "data.keys").([]any)
	if code != 200 || !contains(stringsOf(keys), key) {
		s.t.Fatalf("auditor list of nonprod: HTTP %d, written key listed: %t", code, contains(stringsOf(keys), key))
	}
	if code, _ := s.bao("GET", mount("nonprod")+"/data/"+key, auditor, nil); code != 403 {
		s.t.Fatalf("auditor read of a value: HTTP %d, want 403", code)
	}
	if code, _ := s.bao("POST", mount("nonprod")+"/data/"+key, auditor, payload); code != 403 {
		s.t.Fatalf("auditor write: HTTP %d, want 403", code)
	}
}
