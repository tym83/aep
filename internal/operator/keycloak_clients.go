package operator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// KeycloakClientsCondition reports the organization's Keycloak clients and
// the Secrets that carry their credentials.
const KeycloakClientsCondition = "KeycloakClientsReady"

// KeycloakClientOwnerAttribute is the client attribute that marks a Keycloak
// client as owned by the organization it names. The operator updates and
// deletes only clients carrying its organization's name there.
const KeycloakClientOwnerAttribute = "aep.aenix.io/organization"

// KeycloakClientControlPlaneAttribute marks a Keycloak client as owned by
// the ControlPlane it names, such as the client of its OpenBao.
const KeycloakClientControlPlaneAttribute = "aep.aenix.io/control-plane"

// KeycloakClientLabel names, on a Secret the operator writes, the Keycloak
// client whose credentials it holds.
const KeycloakClientLabel = "aep.aenix.io/keycloak-client"

// PublisherStoreSecret is the Secret in aep-system of the nonprod cluster
// that the build workflow store reads the publisher credential from: the
// aep-builds chart's default storeSecrets.publisher.
const PublisherStoreSecret = "workload-publisher"

// kcProtocolMapper is a Keycloak protocol mapper representation.
type kcProtocolMapper struct {
	ID             string            `json:"id,omitempty"`
	Name           string            `json:"name"`
	Protocol       string            `json:"protocol"`
	ProtocolMapper string            `json:"protocolMapper"`
	Config         map[string]string `json:"config"`
}

// kcClient is the part of a Keycloak client representation the operator
// manages. It never carries the secret: Keycloak generates it once and the
// operator only reads it.
type kcClient struct {
	ID                        string             `json:"id,omitempty"`
	ClientID                  string             `json:"clientId"`
	Name                      string             `json:"name,omitempty"`
	Enabled                   bool               `json:"enabled"`
	Protocol                  string             `json:"protocol"`
	PublicClient              bool               `json:"publicClient"`
	BearerOnly                bool               `json:"bearerOnly"`
	ClientAuthenticatorType   string             `json:"clientAuthenticatorType"`
	StandardFlowEnabled       bool               `json:"standardFlowEnabled"`
	ImplicitFlowEnabled       bool               `json:"implicitFlowEnabled"`
	DirectAccessGrantsEnabled bool               `json:"directAccessGrantsEnabled"`
	ServiceAccountsEnabled    bool               `json:"serviceAccountsEnabled"`
	RedirectURIs              []string           `json:"redirectUris,omitempty"`
	Attributes                map[string]string  `json:"attributes,omitempty"`
	ProtocolMappers           []kcProtocolMapper `json:"protocolMappers,omitempty"`
}

// kcClientScope is a Keycloak client scope representation.
type kcClientScope struct {
	ID              string             `json:"id,omitempty"`
	Name            string             `json:"name"`
	Description     string             `json:"description,omitempty"`
	Protocol        string             `json:"protocol"`
	Attributes      map[string]string  `json:"attributes,omitempty"`
	ProtocolMappers []kcProtocolMapper `json:"protocolMappers,omitempty"`
}

// KeycloakClient is one per-organization client: its desired Keycloak
// representation and whether the organization uses it.
type KeycloakClient struct {
	Client  kcClient
	Enabled bool
	// GroupsScope gives the client the realm client scope "groups", which
	// Argo CD requests, and through it the groups claim.
	GroupsScope bool
	// Audience, when set, is added to the client's access tokens with an
	// audience mapper.
	Audience string
	// MemberOf names a realm group the client's service account joins.
	MemberOf string
}

// serviceClient is a confidential client that only obtains tokens with the
// client credentials grant, as the stand provisions the OpenChoreo API
// clients: the OpenChoreo API authorizes it by its client_id claim.
func serviceClient(id, name string) kcClient {
	return kcClient{ClientID: id, Name: name, Enabled: true, Protocol: "openid-connect", ClientAuthenticatorType: "client-secret", ServiceAccountsEnabled: true}
}

// ArgoCDClientID, ChangeClientID and PublisherClientID are the client IDs
// the organization's OpenChoreo authorization and Argo CD expect.
func ArgoCDClientID(org string) string    { return "aep-" + org + "-argocd" }
func ChangeClientID(org string) string    { return "aep-change-" + org }
func PublisherClientID(org string) string { return "aep-" + org + "-publisher" }

// KeycloakClients renders the organization's per-organization Keycloak
// clients, enabled or not, so that disabled ones can be removed:
//   - aep-<org>-argocd, the Argo CD sign-in client, with Argo CD enabled;
//   - aep-change-<org>, the change controller's OpenChoreo client, with the
//     change service configured;
//   - aep-<org>-publisher, the build workflow's OpenChoreo client, for
//     organizations with a corporate VCS (the build organizations);
//   - aep-itsm-<org>, the ITSM bridge's change service client, with
//     spec.itsm. The change service reads the groups claim: its service
//     account joins aep-<org>-itsm, which lets it read the organization's
//     changes and add notes, and nothing else.
func KeycloakClients(o organizationView, opt Options) ([]KeycloakClient, error) {
	argo := kcClient{ClientID: ArgoCDClientID(o.name), Name: "Argo CD " + o.name, Enabled: true, Protocol: "openid-connect",
		ClientAuthenticatorType: "client-secret", StandardFlowEnabled: true}
	if o.argo {
		host, err := argoHost(opt.ArgoCDHostTemplate, o.name)
		if err != nil {
			return nil, err
		}
		argo.RedirectURIs = []string{"https://" + host + "/auth/callback"}
	}
	return []KeycloakClient{
		{Client: argo, Enabled: o.argo, GroupsScope: true},
		{Client: serviceClient(ChangeClientID(o.name), "AEP change controller "+o.name), Enabled: opt.ChangeRelease != ""},
		{Client: serviceClient(PublisherClientID(o.name), "AEP workload publisher "+o.name), Enabled: o.builds},
		{Client: serviceClient(SREAgentClientID(o.name), "AEP SRE agent "+o.name), Enabled: o.sreAgent, Audience: "aep-mcp"},
		{Client: serviceClient(ITSMClientID(o.name), "AEP ITSM bridge "+o.name), Enabled: o.itsm, GroupsScope: true, Audience: opt.ITSMAEPAudience, MemberOf: ITSMGroup(o.name)},
	}, nil
}

// organizationView is what KeycloakClients needs from an Organization.
type organizationView struct {
	name                         string
	argo, builds, itsm, sreAgent bool
}

func (s *session) organizationView() organizationView {
	return organizationView{name: s.o.Name, argo: argoEnabled(s.o), builds: s.o.Spec.VCS != nil, itsm: s.o.Spec.ITSM != nil, sreAgent: s.o.Spec.SREAgent != nil}
}

// manageKeycloakClients reports whether the operator administers clients.
func (s *session) manageKeycloakClients() bool {
	return s.r.Options.KeycloakEnabled && s.r.Options.KeycloakManageClients
}

func (s *session) keycloakClientsMessage() string {
	if !s.manageKeycloakClients() {
		return "Keycloak client management disabled"
	}
	clients, err := KeycloakClients(s.organizationView(), s.r.Options)
	if err != nil {
		return "Desired state verified"
	}
	var names []string
	for _, c := range clients {
		if c.Enabled {
			names = append(names, c.Client.ClientID)
		}
	}
	if len(names) == 0 {
		return "No Keycloak clients needed"
	}
	return "Keycloak clients " + strings.Join(names, ", ")
}

// keycloakClients creates, adopts and updates the clients the organization
// uses, writes their credentials where the consumers read them and removes
// the owned clients of features that are switched off.
func (s *session) keycloakClients(ctx context.Context) error {
	if !s.manageKeycloakClients() {
		return nil
	}
	clients, err := KeycloakClients(s.organizationView(), s.r.Options)
	if err != nil {
		return err
	}
	k, err := s.keycloakLogin(ctx)
	if err != nil {
		return err
	}
	for _, c := range clients {
		if !c.Enabled {
			if err = k.deleteOwnedClient(ctx, s.o.Name, c.Client.ClientID); err != nil {
				return err
			}
			if err = s.removeClientSecret(ctx, c.Client.ClientID); err != nil {
				return err
			}
			continue
		}
		live, secret, err := k.ensureClient(ctx, s.o.Name, c.Client)
		if err != nil {
			return err
		}
		if c.Client.ClientID == SREAgentClientID(s.o.Name) {
			if err = k.ensureMapper(ctx, live, kcProtocolMapper{Name: "aep-client-id", Protocol: "openid-connect", ProtocolMapper: "oidc-hardcoded-claim-mapper", Config: map[string]string{"claim.name": "client_id", "claim.value": c.Client.ClientID, "jsonType.label": "String", "access.token.claim": "true", "id.token.claim": "false"}}); err != nil {
				return err
			}
		}
		if c.GroupsScope {
			if err = k.ensureGroupsClaim(ctx, live); err != nil {
				return err
			}
		}
		if c.Audience != "" {
			if err = k.ensureMapper(ctx, live, audienceMapper(c.Audience)); err != nil {
				return err
			}
		}
		if c.MemberOf != "" {
			if err = k.ensureServiceAccountGroup(ctx, live, c.MemberOf); err != nil {
				return err
			}
		}
		if err = s.storeClientSecret(ctx, c.Client.ClientID, secret); err != nil {
			return err
		}
	}
	return nil
}

// deleteKeycloakClients removes the organization's owned clients when the
// Organization is deleted. Their Secrets go with the namespaces and the
// operator's owned Secrets.
func (s *session) deleteKeycloakClients(ctx context.Context) error {
	if !s.manageKeycloakClients() {
		return nil
	}
	k, err := s.keycloakLogin(ctx)
	if err != nil {
		return pending("removing the Keycloak clients: %v", err)
	}
	for _, id := range []string{ArgoCDClientID(s.o.Name), ChangeClientID(s.o.Name), PublisherClientID(s.o.Name), ITSMClientID(s.o.Name), SREAgentClientID(s.o.Name)} {
		if err = k.deleteOwnedClient(ctx, s.o.Name, id); err != nil {
			return err
		}
	}
	return nil
}

// tokenURL is the realm's token endpoint.
func (s *session) tokenURL() string {
	opt := s.r.Options
	return strings.TrimRight(opt.KeycloakURL, "/") + "/realms/" + url.PathEscape(opt.KeycloakRealm) + "/protocol/openid-connect/token"
}

// clientSecretTarget is where the credentials of one client go: the Secret
// its consumer reads, with the keys it expects.
func (s *session) clientSecretTarget(ctx context.Context, clientID, secret string) (*Cluster, string, string, map[string][]byte, error) {
	opt := s.r.Options
	switch clientID {
	case ArgoCDClientID(s.o.Name):
		// Argo CD reads clientSecret (and an optional rootCA an
		// administrator adds) from the operator namespace.
		return s.r.Management, opt.Namespace, "argocd-" + s.o.Name + "-oidc", map[string][]byte{"clientSecret": []byte(secret)}, nil
	case ChangeClientID(s.o.Name):
		if opt.ChangeSecretNameTemplate == "" {
			return nil, "", "", nil, nil
		}
		name := strings.ReplaceAll(opt.ChangeSecretNameTemplate, "{org}", s.o.Name)
		return s.r.Management, TenantNamespace(s.o.Name, ""), name, map[string][]byte{"client-id": []byte(clientID), "client-secret": []byte(secret), "token-url": []byte(s.tokenURL())}, nil
	case PublisherClientID(s.o.Name):
		// The workflow plane's store reads Secrets in aep-system of the
		// nonprod cluster, like the build VCS credential.
		c, err := s.bootstrap(ctx, "nonprod")
		if err != nil {
			return nil, "", "", nil, err
		}
		return c, "aep-system", PublisherStoreSecret, map[string][]byte{"client-id": []byte(clientID), "client-secret": []byte(secret)}, nil
	case SREAgentClientID(s.o.Name):
		if secret != "" {
			if err := validateSREAgent(s.o); err != nil {
				return nil, "", "", nil, err
			}
		}
		// The bridge pod reads it from its own namespace, which exists
		// before the Secret is written; removal never creates it.
		ns := opt.SREAgentNamespace(s.o.Name)
		if secret != "" {
			if _, err := s.ensureSREAgentNamespace(ctx); err != nil {
				return nil, "", "", nil, err
			}
		}
		return s.r.Management, ns, SREAgentClientSecretName(s.o.Name), map[string][]byte{"client-id": []byte(clientID), "client-secret": []byte(secret), "token-url": []byte(s.sreAgentTokenURL())}, nil
	case ITSMClientID(s.o.Name):
		// The bridge pod reads it from its own namespace, which exists
		// before the Secret is written; removal never creates it.
		ns := opt.ITSMNamespace(s.o.Name)
		if secret != "" {
			if _, err := s.ensureITSMNamespace(ctx); err != nil {
				return nil, "", "", nil, err
			}
		}
		return s.r.Management, ns, ITSMClientSecretName(s.o.Name), map[string][]byte{"client-id": []byte(clientID), "client-secret": []byte(secret), "token-url": []byte(s.itsmTokenURL())}, nil
	}
	return nil, "", "", nil, fmt.Errorf("unknown Keycloak client %s", clientID)
}

// storeClientSecret writes the client's credentials. A Secret made by hand
// before the operator managed the client carries no owner label; it is
// adopted, keeping keys the operator does not write (such as rootCA).
func (s *session) storeClientSecret(ctx context.Context, clientID, secret string) error {
	c, ns, name, data, err := s.clientSecretTarget(ctx, clientID, secret)
	if err != nil || c == nil {
		return err
	}
	live, err := c.get(ctx, "v1", "secrets", ns, name)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	// Hand-made input Secrets carry the organization name in the owner
	// label (the input contract); the operator's own objects carry its UID.
	case (live.GetLabels()[OwnerLabel] == "" || live.GetLabels()[OwnerLabel] == s.o.Name) && !organizationOwner(s.o).foreign(live.GetLabels()):
		// Apply the owner label alone: tier-cluster Roles grant patch, not
		// update, on the Secrets the operator writes there. A separate field
		// manager keeps this partial apply from releasing fields that the
		// operator's main manager may already own.
		patch, _ := json.Marshal(M{"apiVersion": "v1", "kind": "Secret", "metadata": M{"name": name, "namespace": ns, "labels": M{OwnerLabel: string(s.o.UID)}}})
		force := true
		if _, err = c.resource("v1", "secrets", ns).Patch(ctx, name, types.ApplyPatchType, patch, metav1.PatchOptions{FieldManager: "aep-operator-adopt", Force: &force}); err != nil {
			return fmt.Errorf("adopting Secret %s/%s: %w", ns, name, err)
		}
	}
	if err == nil {
		// Keep the keys others maintain, such as an administrator's rootCA.
		existing, _, _ := unstructured.NestedStringMap(live.Object, "data")
		for key, v := range existing {
			if _, ours := data[key]; !ours {
				if b, e := base64.StdEncoding.DecodeString(v); e == nil {
					data[key] = b
				}
			}
		}
	}
	u := secretObject(ns, name, data)
	u.SetLabels(map[string]string{KeycloakClientLabel: clientID})
	return c.apply(ctx, s.o, "secrets", u)
}

// removeClientSecret deletes the owned credential Secret of a removed
// client. Secrets of other owners, or of none, stay.
func (s *session) removeClientSecret(ctx context.Context, clientID string) error {
	c, ns, name, _, err := s.clientSecretTarget(ctx, clientID, "")
	if err != nil {
		// Without a reachable nonprod cluster there is no copy to remove.
		if clientID == PublisherClientID(s.o.Name) {
			return nil
		}
		return err
	}
	if c == nil {
		return nil
	}
	live, err := c.get(ctx, "v1", "secrets", ns, name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if live.GetLabels()[OwnerLabel] != string(s.o.UID) {
		return nil
	}
	return s.deleteObject(ctx, c, "secrets", live)
}

// findClient returns the client with clientID, or nil.
func (k *keycloakAdmin) findClient(ctx context.Context, clientID string) (*kcClient, error) {
	var found []kcClient
	code, err := k.do(ctx, "GET", "/clients?clientId="+url.QueryEscape(clientID), nil, &found)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("Keycloak client %s: HTTP %d", clientID, code)
	}
	for i := range found {
		if found[i].ClientID == clientID {
			return &found[i], nil
		}
	}
	return nil, nil
}

// clientMatches reports whether a live client has the desired settings.
// Attributes and redirect URIs Keycloak or an administrator added are kept,
// except that redirect URIs, when desired, must be exactly these.
func clientMatches(got, want kcClient) bool {
	if got.Enabled != want.Enabled || got.PublicClient != want.PublicClient || got.BearerOnly != want.BearerOnly ||
		got.StandardFlowEnabled != want.StandardFlowEnabled || got.ImplicitFlowEnabled != want.ImplicitFlowEnabled ||
		got.DirectAccessGrantsEnabled != want.DirectAccessGrantsEnabled || got.ServiceAccountsEnabled != want.ServiceAccountsEnabled ||
		got.Protocol != want.Protocol || got.ClientAuthenticatorType != want.ClientAuthenticatorType {
		return false
	}
	if want.RedirectURIs != nil {
		a, b := slices.Clone(got.RedirectURIs), slices.Clone(want.RedirectURIs)
		slices.Sort(a)
		slices.Sort(b)
		if !slices.Equal(a, b) {
			return false
		}
	}
	return configContains(got.Attributes, want.Attributes)
}

// ensureClient creates the client or brings an existing one to the desired
// settings, and returns it with its secret. An existing client without an
// owner, such as one an administrator made by hand, is adopted; its secret
// is kept. A client owned by another organization is refused.
func (k *keycloakAdmin) ensureClient(ctx context.Context, org string, want kcClient) (*kcClient, string, error) {
	return k.ensureOwnedClient(ctx, KeycloakClientOwnerAttribute, org, want)
}

// keycloakOwnerAttributes are the client attributes that name an owner: an
// organization or a ControlPlane.
var keycloakOwnerAttributes = []string{KeycloakClientOwnerAttribute, KeycloakClientControlPlaneAttribute}

// clientOwnerConflict names the owner of a client that belongs to someone
// other than attribute=owner, or returns "".
func clientOwnerConflict(c *kcClient, attribute, owner string) string {
	for _, a := range keycloakOwnerAttributes {
		if v := c.Attributes[a]; v != "" && (a != attribute || v != owner) {
			if a == KeycloakClientControlPlaneAttribute {
				return "control plane " + v
			}
			return "organization " + v
		}
	}
	return ""
}

// ensureOwnedClient is ensureClient for the owner named by attribute.
func (k *keycloakAdmin) ensureOwnedClient(ctx context.Context, attribute, owner string, want kcClient) (*kcClient, string, error) {
	want.Attributes = map[string]string{attribute: owner}
	got, err := k.findClient(ctx, want.ClientID)
	if err != nil {
		return nil, "", err
	}
	if got == nil {
		code, err := k.do(ctx, "POST", "/clients", want, nil)
		if err != nil {
			return nil, "", err
		}
		if code != 201 && code != 409 {
			return nil, "", fmt.Errorf("Keycloak client %s: HTTP %d", want.ClientID, code)
		}
		if got, err = k.findClient(ctx, want.ClientID); err != nil {
			return nil, "", err
		}
		if got == nil {
			return nil, "", fmt.Errorf("Keycloak client %s not found after creation", want.ClientID)
		}
	}
	if other := clientOwnerConflict(got, attribute, owner); other != "" {
		return nil, "", fmt.Errorf("Keycloak client %s belongs to %s", want.ClientID, other)
	}
	if !clientMatches(*got, want) {
		update := want
		update.ID = got.ID
		update.Attributes = map[string]string{}
		for key, v := range got.Attributes {
			update.Attributes[key] = v
		}
		for key, v := range want.Attributes {
			update.Attributes[key] = v
		}
		code, err := k.do(ctx, "PUT", "/clients/"+url.PathEscape(got.ID), update, nil)
		if err != nil {
			return nil, "", err
		}
		if code != 204 && code != 200 {
			return nil, "", fmt.Errorf("Keycloak client %s: HTTP %d", want.ClientID, code)
		}
		got.Attributes = update.Attributes
	}
	secret, err := k.clientSecret(ctx, got)
	return got, secret, err
}

// clientSecret reads the client's secret and generates one only when the
// client has none; an existing secret is never regenerated.
func (k *keycloakAdmin) clientSecret(ctx context.Context, c *kcClient) (string, error) {
	path := "/clients/" + url.PathEscape(c.ID) + "/client-secret"
	var cred struct {
		Value string `json:"value"`
	}
	code, err := k.do(ctx, "GET", path, nil, &cred)
	if err != nil {
		return "", err
	}
	if code != 200 {
		return "", fmt.Errorf("Keycloak client %s secret: HTTP %d", c.ClientID, code)
	}
	if cred.Value != "" {
		return cred.Value, nil
	}
	if code, err = k.do(ctx, "POST", path, nil, &cred); err != nil {
		return "", err
	}
	if code != 200 && code != 201 || cred.Value == "" {
		return "", fmt.Errorf("Keycloak client %s secret generation: HTTP %d", c.ClientID, code)
	}
	return cred.Value, nil
}

// deleteOwnedClient deletes the client when the organization owns it; a
// client of another owner, or of none, is never deleted.
func (k *keycloakAdmin) deleteOwnedClient(ctx context.Context, org, clientID string) error {
	return k.deleteClientOwnedBy(ctx, KeycloakClientOwnerAttribute, org, clientID)
}

// deleteClientOwnedBy deletes the client when attribute names owner.
func (k *keycloakAdmin) deleteClientOwnedBy(ctx context.Context, attribute, owner, clientID string) error {
	got, err := k.findClient(ctx, clientID)
	if err != nil || got == nil || got.Attributes[attribute] != owner {
		return err
	}
	code, err := k.do(ctx, "DELETE", "/clients/"+url.PathEscape(got.ID), nil, nil)
	if err != nil {
		return err
	}
	if code != 204 && code != 404 {
		return fmt.Errorf("Keycloak client %s deletion: HTTP %d", clientID, code)
	}
	return nil
}

// GroupsScope is the realm client scope Argo CD requests for the groups claim.
const GroupsScope = "groups"

// groupsMapper emits the user's group names in the groups claim.
func groupsMapper() kcProtocolMapper {
	return kcProtocolMapper{Name: "groups", Protocol: "openid-connect", ProtocolMapper: "oidc-group-membership-mapper", Config: map[string]string{
		"claim.name": "groups", "full.path": "false", "id.token.claim": "true", "access.token.claim": "true", "userinfo.token.claim": "true"}}
}

func emitsGroups(mappers []kcProtocolMapper) bool {
	return slices.ContainsFunc(mappers, func(m kcProtocolMapper) bool {
		return m.ProtocolMapper == "oidc-group-membership-mapper" && m.Config["claim.name"] == "groups"
	})
}

// ensureGroupsClaim gives the client the realm client scope "groups":
// Keycloak rejects authorization requests for scopes the client does not
// have, and Argo CD requests it. A missing scope is created with a group
// membership mapper and kept, since other clients of the realm may use it.
// When an existing scope does not emit the groups claim, the client gets its
// own mapper.
func (k *keycloakAdmin) ensureGroupsClaim(ctx context.Context, c *kcClient) error {
	scope, err := k.findScope(ctx, GroupsScope)
	if err != nil {
		return err
	}
	if scope == nil {
		code, err := k.do(ctx, "POST", "/client-scopes", kcClientScope{Name: GroupsScope, Protocol: "openid-connect",
			Description:     "Group names in the groups claim",
			Attributes:      map[string]string{"include.in.token.scope": "true", "display.on.consent.screen": "false"},
			ProtocolMappers: []kcProtocolMapper{groupsMapper()}}, nil)
		if err != nil {
			return err
		}
		if code != 201 && code != 409 {
			return fmt.Errorf("Keycloak client scope %s: HTTP %d", GroupsScope, code)
		}
		if scope, err = k.findScope(ctx, GroupsScope); err != nil {
			return err
		}
		if scope == nil {
			return fmt.Errorf("Keycloak client scope %s not found after creation", GroupsScope)
		}
	}
	base := "/clients/" + url.PathEscape(c.ID)
	code, err := k.do(ctx, "PUT", base+"/default-client-scopes/"+url.PathEscape(scope.ID), nil, nil)
	if err != nil {
		return err
	}
	if code != 204 && code != 200 && code != 409 {
		return fmt.Errorf("Keycloak client %s scope %s: HTTP %d", c.ClientID, GroupsScope, code)
	}
	if emitsGroups(scope.ProtocolMappers) || emitsGroups(c.ProtocolMappers) {
		return nil
	}
	code, err = k.do(ctx, "POST", base+"/protocol-mappers/models", groupsMapper(), nil)
	if err != nil {
		return err
	}
	if code != 201 && code != 409 {
		return fmt.Errorf("Keycloak client %s groups mapper: HTTP %d", c.ClientID, code)
	}
	return nil
}

func (k *keycloakAdmin) findScope(ctx context.Context, name string) (*kcClientScope, error) {
	var scopes []kcClientScope
	code, err := k.do(ctx, "GET", "/client-scopes", nil, &scopes)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("Keycloak client scopes: HTTP %d", code)
	}
	for i := range scopes {
		if scopes[i].Name == name {
			return &scopes[i], nil
		}
	}
	return nil, nil
}

// audienceMapperName names the audience mapper the operator manages.
const audienceMapperName = "aep-audience"

// audienceMapper adds audience to the client's access tokens, which the
// change service checks when its oidc.audience is set.
func audienceMapper(audience string) kcProtocolMapper {
	return kcProtocolMapper{Name: audienceMapperName, Protocol: "openid-connect", ProtocolMapper: "oidc-audience-mapper", Config: map[string]string{
		"included.custom.audience": audience, "access.token.claim": "true", "id.token.claim": "false"}}
}

// ensureMapper creates the client's protocol mapper named like want, or
// corrects it when its type or settings differ.
func (k *keycloakAdmin) ensureMapper(ctx context.Context, c *kcClient, want kcProtocolMapper) error {
	base := "/clients/" + url.PathEscape(c.ID) + "/protocol-mappers/models"
	for _, got := range c.ProtocolMappers {
		if got.Name != want.Name {
			continue
		}
		if got.ProtocolMapper == want.ProtocolMapper && configContains(got.Config, want.Config) {
			return nil
		}
		want.ID = got.ID
		code, err := k.do(ctx, "PUT", base+"/"+url.PathEscape(got.ID), want, nil)
		if err != nil {
			return err
		}
		if code != 204 && code != 200 {
			return fmt.Errorf("Keycloak client %s mapper %s: HTTP %d", c.ClientID, want.Name, code)
		}
		return nil
	}
	code, err := k.do(ctx, "POST", base, want, nil)
	if err != nil {
		return err
	}
	if code != 201 && code != 409 {
		return fmt.Errorf("Keycloak client %s mapper %s: HTTP %d", c.ClientID, want.Name, code)
	}
	return nil
}

// kcGroup is a Keycloak group representation.
type kcGroup struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

// findGroup returns the top-level group named name, or nil.
func (k *keycloakAdmin) findGroup(ctx context.Context, name string) (*kcGroup, error) {
	var groups []kcGroup
	code, err := k.do(ctx, "GET", "/groups?exact=true&search="+url.QueryEscape(name), nil, &groups)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("Keycloak group %s: HTTP %d", name, code)
	}
	for i := range groups {
		if groups[i].Name == name {
			return &groups[i], nil
		}
	}
	return nil, nil
}

// ensureServiceAccountGroup creates the realm group when missing and makes
// the client's service account user its member. Other memberships, such as
// one an administrator gave a hand-made client, are kept.
func (k *keycloakAdmin) ensureServiceAccountGroup(ctx context.Context, c *kcClient, name string) error {
	group, err := k.findGroup(ctx, name)
	if err != nil {
		return err
	}
	if group == nil {
		code, err := k.do(ctx, "POST", "/groups", kcGroup{Name: name}, nil)
		if err != nil {
			return err
		}
		if code != 201 && code != 409 {
			return fmt.Errorf("Keycloak group %s: HTTP %d", name, code)
		}
		if group, err = k.findGroup(ctx, name); err != nil {
			return err
		}
		if group == nil {
			return fmt.Errorf("Keycloak group %s not found after creation", name)
		}
	}
	var user struct {
		ID string `json:"id"`
	}
	code, err := k.do(ctx, "GET", "/clients/"+url.PathEscape(c.ID)+"/service-account-user", nil, &user)
	if err != nil {
		return err
	}
	if code != 200 || user.ID == "" {
		return fmt.Errorf("Keycloak client %s service account: HTTP %d", c.ClientID, code)
	}
	var member []kcGroup
	base := "/users/" + url.PathEscape(user.ID) + "/groups"
	if code, err = k.do(ctx, "GET", base, nil, &member); err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("Keycloak client %s service account groups: HTTP %d", c.ClientID, code)
	}
	if slices.ContainsFunc(member, func(g kcGroup) bool { return g.ID == group.ID }) {
		return nil
	}
	if code, err = k.do(ctx, "PUT", base+"/"+url.PathEscape(group.ID), nil, nil); err != nil {
		return err
	}
	if code != 204 && code != 200 {
		return fmt.Errorf("Keycloak client %s service account group %s: HTTP %d", c.ClientID, name, code)
	}
	return nil
}
