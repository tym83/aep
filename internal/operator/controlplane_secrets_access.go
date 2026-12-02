package operator

import (
	"context"
	"fmt"
	"strconv"

	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// SecretsAccessCondition reports how people reach the control plane
// OpenBao: OIDC sign-in through Keycloak at the secrets host.
const SecretsAccessCondition = "SecretsAccessReady"

// SecretsIngress publishes the control plane OpenBao at the secrets host.
const SecretsIngress = "aep-cp-secrets"

// OpenBaoClientID is the Keycloak client of the OpenBao of ControlPlane cp.
func OpenBaoClientID(cp string) string { return "aep-openbao-" + cp }

// SecretsHost is the public host of the control plane OpenBao.
func SecretsHost(cp *api.ControlPlane) string { return "secrets." + cp.Spec.Domain }

// OpenBaoRedirectURIs are the OIDC callbacks of OpenBao: the bao CLI's local
// listener (port 8250, both loopback spellings) and the UI at host.
func OpenBaoRedirectURIs(host string) []string {
	return []string{
		"http://localhost:8250/oidc/callback",
		"http://127.0.0.1:8250/oidc/callback",
		"https://" + host + "/ui/vault/auth/" + OpenBaoOIDCMount + "/oidc/callback",
	}
}

// openBaoClient is the confidential Keycloak client OpenBao signs people in
// with. OpenBao redeems the authorization code itself, for the CLI as for
// the UI, so the client can hold a secret: only OpenBao can turn a code that
// leaks from a redirect into tokens.
func openBaoClient(cp *api.ControlPlane) kcClient {
	return kcClient{ClientID: OpenBaoClientID(cp.Name), Name: "OpenBao " + cp.Name, Enabled: true, Protocol: "openid-connect",
		ClientAuthenticatorType: "client-secret", StandardFlowEnabled: true, RedirectURIs: OpenBaoRedirectURIs(SecretsHost(cp))}
}

// controlPlanePeopleAccess are the OIDC role inputs that Organizations on cp
// use.
func controlPlanePeopleAccess(cp *api.ControlPlane) peopleAccess {
	return peopleAccess{clientID: OpenBaoClientID(cp.Name), usernameClaim: orDefault(cp.Spec.OIDC.UsernameClaim, "preferred_username"),
		redirectURIs: OpenBaoRedirectURIs(SecretsHost(cp))}
}

// manageSecretsAccess reports whether the operator signs people in to
// OpenBao: it needs to administer Keycloak clients.
func (o Options) manageSecretsAccess() bool { return o.KeycloakEnabled && o.KeycloakManageClients }

// secretsIngress renders the Ingress of the secrets host: TLS terminates on
// the management ingress and plain HTTP goes to OpenBao, as for the console.
// With a cluster issuer the host gets its own certificate; a TLS Secret
// from spec.ingress.tlsSecretRef must cover the host.
func secretsIngress(s ControlPlaneIngressSettings, host string) *unstructured.Unstructured {
	tlsSecret := s.TLSSecret
	annotations := map[string]string{}
	if s.ClusterIssuer != "" {
		tlsSecret = SecretsIngress + "-tls"
		annotations["cert-manager.io/cluster-issuer"] = s.ClusterIssuer
	}
	backend := M{"service": M{"name": OpenBaoService, "port": M{"number": int64(OpenBaoPort)}}}
	u := obj("networking.k8s.io/v1", "Ingress", s.Namespace, SecretsIngress, M{"ingressClassName": s.ClassName,
		"tls":   []any{M{"hosts": []any{host}, "secretName": tlsSecret}},
		"rules": []any{M{"host": host, "http": M{"paths": []any{M{"path": "/", "pathType": "Prefix", "backend": backend}}}}}})
	if len(annotations) > 0 {
		u.SetAnnotations(annotations)
	}
	return u
}

// secretsIngressPolicyName admits the ingress controller to OpenBao.
func (s *controlPlaneSession) secretsIngressPolicyName() string {
	return "aep-cp-" + s.cp.Name + "-openbao-ingress"
}

// secretsIngressPolicy admits the controller pods of the ingress class to
// the OpenBao pods on the API port. Cozystack runs the controller of
// ingress class <tenant> in namespace <tenant>.
func secretsIngressPolicy(name, ns, class string) *unstructured.Unstructured {
	controller := M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": class, "k8s:app.kubernetes.io/name": "ingress-nginx"}}
	return obj("cilium.io/v2", "CiliumClusterwideNetworkPolicy", "", name, M{"endpointSelector": openBaoPods(ns),
		"ingress": []any{M{"fromEndpoints": []any{controller}, "toPorts": ports(strconv.Itoa(OpenBaoPort))}}})
}

// secretsAccess signs people in to the control plane OpenBao with their AEP
// identity: a confidential Keycloak client owned by the ControlPlane, the
// OIDC auth method configured with it, and the secrets host on the
// management ingress. Organizations add one OIDC role per AEP role. The root
// token stays the break-glass credential.
func (s *controlPlaneSession) secretsAccess(ctx context.Context) error {
	opt := s.r.Options
	if !opt.manageSecretsAccess() {
		s.cp.Status.Endpoints.Secrets = ""
		s.secretsAccessMessage = "Keycloak client management is disabled: OpenBao has no OIDC sign-in, only the break-glass root token"
		return nil
	}
	if c := meta.FindStatusCondition(s.cp.Status.Conditions, "SecretsReady"); c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != s.cp.Generation {
		return pending("waiting for SecretsReady")
	}
	mgmt := s.r.Management
	keys, err := openBaoKeys(ctx, mgmt, opt.Namespace, s.cp.Name, s.owner)
	if err != nil {
		return err
	}
	if keys == nil || len(keys["root-token"]) == 0 {
		return pending("waiting for the OpenBao keys of ControlPlane %s", s.cp.Name)
	}
	k, err := keycloakLogin(ctx, mgmt, opt)
	if err != nil {
		return err
	}
	client, secret, err := k.ensureOwnedClient(ctx, KeycloakClientControlPlaneAttribute, s.cp.Name, openBaoClient(s.cp))
	if err != nil {
		return err
	}
	if err = k.ensureGroupsClaim(ctx, client); err != nil {
		return err
	}
	var ca []byte
	if ref := s.cp.Spec.OIDC.CABundleSecretRef; ref != nil {
		if ca, err = s.operatorSecret(ctx, ref.Name, ref.Key, "ca.crt"); err != nil {
			return err
		}
	}
	bao := newOpenBao(s.openBaoAddress(), string(keys["root-token"]))
	if err = bao.configureOIDC(ctx, s.cp.Spec.OIDC.Issuer, string(ca), client.ClientID, secret); err != nil {
		return fmt.Errorf("configuring OIDC sign-in on OpenBao %s/%s: %w", s.ns, OpenBaoService, err)
	}
	host := SecretsHost(s.cp)
	settings := ControlPlaneIngressSettings{Namespace: s.ns, ClassName: s.cp.Spec.Ingress.ClassName, ClusterIssuer: s.cp.Spec.Ingress.ClusterIssuer, TLSSecret: s.publicTLSSecret()}
	if err = mgmt.applyAs(ctx, s.owner, "ciliumclusterwidenetworkpolicies", secretsIngressPolicy(s.secretsIngressPolicyName(), s.ns, settings.ClassName)); err != nil {
		return err
	}
	if err = mgmt.applyAs(ctx, s.owner, "ingresses", secretsIngress(settings, host)); err != nil {
		return err
	}
	s.cp.Status.Endpoints.Secrets = "https://" + host
	s.secretsAccessMessage = fmt.Sprintf("OIDC sign-in at https://%s through Keycloak client %s", host, client.ClientID)
	return nil
}

// deleteSecretsAccess removes the ControlPlane's OpenBao client from
// Keycloak; the Ingress and network policy go with the owned objects.
func (s *controlPlaneSession) deleteSecretsAccess(ctx context.Context) error {
	if !s.r.Options.manageSecretsAccess() {
		return nil
	}
	k, err := keycloakLogin(ctx, s.r.Management, s.r.Options)
	if err != nil {
		return pending("removing Keycloak client %s: %v", OpenBaoClientID(s.cp.Name), err)
	}
	return k.deleteClientOwnedBy(ctx, KeycloakClientControlPlaneAttribute, s.cp.Name, OpenBaoClientID(s.cp.Name))
}
