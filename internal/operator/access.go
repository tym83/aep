package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

func (s *session) access(ctx context.Context) error {
	if e := s.admission(ctx); e != nil {
		return e
	}
	for _, u := range RenderAuthz(s.o) {
		r := "authzroles"
		if u.GetKind() == "AuthzRoleBinding" {
			r = "authzrolebindings"
		}
		if e := s.cp.apply(ctx, s.o, r, u); e != nil {
			return e
		}
	}
	// Tenant user access follows the AEP groups, which exist only with the
	// Keycloak integration; without it the bindings are removed.
	if e := s.tenantAccess(ctx, s.r.Options.KeycloakEnabled); e != nil {
		return e
	}
	if !s.r.Options.KeycloakEnabled {
		return nil
	}
	return s.keycloak(ctx)
}

// keycloakAdmin is an authenticated client of the Keycloak admin REST API
// for one realm.
type keycloakAdmin struct {
	base, realm, token string
	client             *http.Client
}

// do sends a JSON request to path below the realm's admin API, decodes a
// JSON response into out when given and returns the status code.
func (k *keycloakAdmin) do(ctx context.Context, method, path string, body, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		data, e := json.Marshal(body)
		if e != nil {
			return 0, e
		}
		reader = strings.NewReader(string(data))
	}
	req, e := http.NewRequestWithContext(ctx, method, k.base+"/admin/realms/"+url.PathEscape(k.realm)+path, reader)
	if e != nil {
		return 0, e
	}
	req.Header.Set("Authorization", "Bearer "+k.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, e := k.client.Do(req)
	if e != nil {
		return 0, e
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode/100 == 2 {
		if e = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); e != nil {
			return resp.StatusCode, fmt.Errorf("Keycloak %s %s: %w", method, path, e)
		}
	}
	return resp.StatusCode, nil
}

func (s *session) keycloakLogin(ctx context.Context) (*keycloakAdmin, error) {
	return keycloakLogin(ctx, s.r.Management, s.r.Options)
}

// keycloakLogin authenticates to the Keycloak admin API with the credentials
// Secret on the management cluster.
func keycloakLogin(ctx context.Context, mgmt *Cluster, opt Options) (*keycloakAdmin, error) {
	ns, name, ok := strings.Cut(opt.KeycloakCredentialsSecret, "/")
	if !ok {
		return nil, fmt.Errorf("keycloak credentials require namespace/name")
	}
	secret, e := mgmt.Kube.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if e != nil {
		return nil, e
	}
	k := &keycloakAdmin{base: strings.TrimRight(opt.KeycloakURL, "/"), realm: opt.KeycloakRealm, client: &http.Client{Timeout: 30 * time.Second}}
	form := url.Values{"grant_type": {"password"}, "client_id": {"admin-cli"}, "username": {string(secret.Data["username"])}, "password": {string(secret.Data["password"])}}
	req, e := http.NewRequestWithContext(ctx, "POST", k.base+"/realms/master/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if e != nil {
		return nil, e
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, e := k.client.Do(req)
	if e != nil {
		return nil, e
	}
	var token struct {
		AccessToken string `json:"access_token"`
	}
	e = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&token)
	resp.Body.Close()
	if resp.StatusCode != 200 || e != nil || token.AccessToken == "" {
		return nil, fmt.Errorf("Keycloak authentication failed (HTTP %d)", resp.StatusCode)
	}
	k.token = token.AccessToken
	return k, nil
}

func (s *session) keycloak(ctx context.Context) error {
	k, e := s.keycloakLogin(ctx)
	if e != nil {
		return e
	}
	groupRoles := append(append([]string{}, roles...), "finance")
	if argoEnabled(s.o) {
		projects, err := s.cp.list(ctx, ocAPI, "projects", s.o.Name)
		if err != nil {
			return err
		}
		for _, p := range projects {
			groupRoles = append(groupRoles, p.GetName()+"-developer")
		}
	}
	for _, role := range groupRoles {
		code, e := k.do(ctx, "POST", "/groups", M{"name": "aep-" + s.o.Name + "-" + role}, nil)
		if e != nil {
			return e
		}
		if code != 201 && code != 409 {
			return fmt.Errorf("Keycloak group %s: HTTP %d", role, code)
		}
	}
	if s.r.Options.KeycloakIdPAlias == "" {
		return nil
	}
	return s.federationMappers(ctx, k)
}

// idpMapper is a Keycloak identity provider mapper representation.
type idpMapper struct {
	ID                     string            `json:"id,omitempty"`
	Name                   string            `json:"name"`
	IdentityProviderAlias  string            `json:"identityProviderAlias"`
	IdentityProviderMapper string            `json:"identityProviderMapper"`
	Config                 map[string]string `json:"config"`
}

// federationMapperPrefix starts the names of the mappers owned by an
// organization. Colons cannot occur in organization names, so the prefix of
// one organization is never a prefix of another's.
func federationMapperPrefix(org string) string { return "aep:" + org + ":" }

// FederationMappers renders one identity provider mapper per external group
// of spec.access: a user whose groups claim (OIDC) or attribute (SAML)
// contains the external group becomes a member of the AEP group of the role.
// Sync mode FORCE re-evaluates membership at every login, so removing the
// user from the external group revokes the AEP group too.
func FederationMappers(org string, access map[string][]string, alias, providerID, claim string) ([]idpMapper, error) {
	mapperType, listKey, regexKey := "oidc-advanced-group-idp-mapper", "claims", "are.claim.values.regex"
	switch providerID {
	case "oidc", "keycloak-oidc":
	case "saml":
		mapperType, listKey, regexKey = "saml-advanced-group-idp-mapper", "attributes", "are.attribute.values.regex"
	default:
		return nil, fmt.Errorf("Keycloak identity provider %s has type %q; group mapping supports oidc, keycloak-oidc and saml", alias, providerID)
	}
	var out []idpMapper
	for _, role := range roles {
		external := append([]string(nil), access[role]...)
		sort.Strings(external)
		for _, group := range external {
			match, e := json.Marshal([]map[string]string{{"key": claim, "value": group}})
			if e != nil {
				return nil, e
			}
			out = append(out, idpMapper{
				Name:                   federationMapperPrefix(org) + role + ":" + group,
				IdentityProviderAlias:  alias,
				IdentityProviderMapper: mapperType,
				Config:                 map[string]string{listKey: string(match), regexKey: "false", "group": "/aep-" + org + "-" + role, "syncMode": "FORCE"},
			})
		}
	}
	return out, nil
}

// federationMappers reconciles the organization's mappers on the configured
// identity provider: creates missing ones, corrects changed ones and deletes
// those whose external group left spec.access. Mappers of other owners are
// never touched.
func (s *session) federationMappers(ctx context.Context, k *keycloakAdmin) error {
	alias := s.r.Options.KeycloakIdPAlias
	base := "/identity-provider/instances/" + url.PathEscape(alias)
	var provider struct {
		ProviderID string `json:"providerId"`
	}
	code, e := k.do(ctx, "GET", base, nil, &provider)
	if e != nil {
		return e
	}
	if code != 200 {
		return fmt.Errorf("Keycloak identity provider %s: HTTP %d", alias, code)
	}
	desired, e := FederationMappers(s.o.Name, s.o.Spec.Access, alias, provider.ProviderID, s.r.Options.KeycloakIdPGroupsClaim)
	if e != nil {
		return e
	}
	var existing []idpMapper
	if code, e = k.do(ctx, "GET", base+"/mappers", nil, &existing); e != nil {
		return e
	}
	if code != 200 {
		return fmt.Errorf("Keycloak identity provider %s mappers: HTTP %d", alias, code)
	}
	byName := map[string]idpMapper{}
	for _, m := range existing {
		if strings.HasPrefix(m.Name, federationMapperPrefix(s.o.Name)) {
			byName[m.Name] = m
		}
	}
	for _, want := range desired {
		got, found := byName[want.Name]
		delete(byName, want.Name)
		switch {
		case !found:
			code, e = k.do(ctx, "POST", base+"/mappers", want, nil)
			if e == nil && code != 201 && code != 409 {
				e = fmt.Errorf("Keycloak mapper %s: HTTP %d", want.Name, code)
			}
		case got.IdentityProviderMapper != want.IdentityProviderMapper || !configContains(got.Config, want.Config):
			want.ID = got.ID
			code, e = k.do(ctx, "PUT", base+"/mappers/"+url.PathEscape(got.ID), want, nil)
			if e == nil && code != 204 && code != 200 {
				e = fmt.Errorf("Keycloak mapper %s: HTTP %d", want.Name, code)
			}
		}
		if e != nil {
			return e
		}
	}
	for _, stale := range byName {
		code, e = k.do(ctx, "DELETE", base+"/mappers/"+url.PathEscape(stale.ID), nil, nil)
		if e != nil {
			return e
		}
		if code != 204 && code != 404 {
			return fmt.Errorf("Keycloak mapper %s: HTTP %d", stale.Name, code)
		}
	}
	return nil
}

// configContains reports whether got carries every value of want; Keycloak
// may add keys of its own to a stored mapper.
func configContains(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}
