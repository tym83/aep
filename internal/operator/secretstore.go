package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ExternalSecretsNamespace is where External Secrets Operator runs in tier clusters.
const ExternalSecretsNamespace = "external-secrets"

// DefaultSecretStore is the ClusterSecretStore that OpenChoreo resolves
// SecretReferences through in a data plane.
const DefaultSecretStore = "default"

const esoAPI = "external-secrets.io/v1"

// errNoSecretBackend reports an aep-cp without an operator-managed OpenBao.
var errNoSecretBackend = errors.New("the legacy aep-cp has no operator-managed OpenBao: External Secrets Operator is installed in every tier cluster, but ClusterSecretStore default must be created by hand")

// secretStoreReason names the failures of SecretStoreReady that are a fact
// of the installation rather than a transient state.
func secretStoreReason(err error) string {
	if errors.Is(err, errNoSecretBackend) {
		return "NoSecretBackend"
	}
	return ""
}

// secretStoreHolds keeps the Organization Pending on secret store failures,
// except on a legacy aep-cp, where nothing will provision the store.
func secretStoreHolds(err error) bool { return !errors.Is(err, errNoSecretBackend) }

// serviceAccountIssuer returns the service account token issuer of cluster c
// and its signing keys as a JSON Web Key Set.
func serviceAccountIssuer(ctx context.Context, c *Cluster) (string, []byte, error) {
	rc := c.Kube.Discovery().RESTClient()
	raw, err := rc.Get().AbsPath("/.well-known/openid-configuration").DoRaw(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("service account issuer discovery: %w", err)
	}
	var doc struct {
		Issuer string `json:"issuer"`
	}
	if err = json.Unmarshal(raw, &doc); err != nil || doc.Issuer == "" {
		return "", nil, fmt.Errorf("service account issuer discovery returned no issuer: %v", err)
	}
	jwks, err := rc.Get().AbsPath("/openid/v1/jwks").DoRaw(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("service account signing keys: %w", err)
	}
	return doc.Issuer, jwks, nil
}

func (s *session) issuer(ctx context.Context, c *Cluster) (string, []string, error) {
	get := s.r.ServiceAccountIssuer
	if get == nil {
		get = serviceAccountIssuer
	}
	issuer, jwks, err := get(ctx, c)
	if err != nil {
		return "", nil, err
	}
	keys, err := jwksPublicKeys(jwks)
	return issuer, keys, err
}

// openBaoAddress is the operator's address of the OpenBao in control plane
// tenant namespace ns.
func (s *session) openBaoAddress(ns string) string {
	if s.r.OpenBaoURL != nil {
		return s.r.OpenBaoURL(ns)
	}
	return openBaoURL(ns)
}

// esoRelease is the tier HelmRelease of External Secrets Operator. It
// depends on no other release: nothing in the tier chart chain needs it.
func (s *session) esoRelease(ctx context.Context, tier string) error {
	ns := TenantNamespace(s.o.Name, tier)
	ch := externalSecretsChart
	source := obj("source.toolkit.fluxcd.io/v1", "OCIRepository", ns, "aep-"+ch.Name, M{"interval": "5m", "url": ch.URL, "ref": M{"tag": ch.Version}})
	if err := s.r.Options.chartSource(source); err != nil {
		return err
	}
	if err := s.r.Management.apply(ctx, s.o, "ocirepositories", source); err != nil {
		return err
	}
	return s.r.Management.apply(ctx, s.o, "helmreleases", deliveryRelease(ns, ch, "", s.chartValues(ch.Name, ch.Namespace, M{})))
}

// secretStoreNetwork lets the Organization's tier clusters reach the
// OpenBao of its control plane in tenant namespace cpNamespace.
func secretStoreNetwork(org, cpNamespace string, tiers M) []*unstructured.Unstructured {
	bao := openBaoPods(cpNamespace)
	p := ports(strconv.Itoa(OpenBaoPort))
	prefix := "aep-" + org + "-"
	return []*unstructured.Unstructured{
		obj("cilium.io/v2", "CiliumClusterwideNetworkPolicy", "", prefix+"secrets-egress", M{"endpointSelector": tiers, "egress": []any{M{"toEndpoints": []any{bao}, "toPorts": p}}}),
		obj("cilium.io/v2", "CiliumClusterwideNetworkPolicy", "", prefix+"secrets-ingress", M{"endpointSelector": bao, "ingress": []any{M{"fromEndpoints": []any{tiers}, "toPorts": p}}}),
	}
}

// DefaultSecretStoreObject is ClusterSecretStore default of one organization
// tier: the tier's KV mount in OpenBao at server, read with JWT auth by a
// token of ServiceAccount external-secrets/aep-secret-store.
func DefaultSecretStoreObject(org, tier, server string) *unstructured.Unstructured {
	path := tierSecretPath(org, tier)
	return obj(esoAPI, "ClusterSecretStore", "", DefaultSecretStore, M{"provider": M{"vault": M{
		"server": server, "path": path, "version": "v2",
		"auth": M{"jwt": M{"path": path, "role": SecretStoreRole, "kubernetesServiceAccountToken": M{
			"serviceAccountRef": M{"name": SecretStoreAccount, "namespace": ExternalSecretsNamespace},
			"audiences":         []any{SecretStoreAudience}}}}}}})
}

// storeReady reports the Ready condition of a ClusterSecretStore, which
// External Secrets sets after authenticating to the provider.
func storeReady(u *unstructured.Unstructured) (bool, string) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" {
			msg, _ := m["message"].(string)
			return m["status"] == "True", msg
		}
	}
	return false, ""
}

// secretStore installs External Secrets Operator in every tier cluster and,
// on an operator-managed control plane, ClusterSecretStore default backed by
// the control plane's OpenBao: one KV mount per tier, readable only through
// a JWT role bound to the tier cluster's store ServiceAccount.
func (s *session) secretStore(ctx context.Context) error {
	tiers := Tiers(s.o)
	for _, tier := range tiers {
		if err := s.esoRelease(ctx, tier); err != nil {
			return err
		}
	}
	for _, tier := range tiers {
		hr, err := s.r.Management.get(ctx, helmAPI, "helmreleases", TenantNamespace(s.o.Name, tier), "aep-"+ExternalSecretsChart)
		if err != nil {
			return err
		}
		if !ready(hr) {
			if msg := failureMessage(hr); msg != "" {
				return pending("%s External Secrets Operator is not Ready: %s", tier, msg)
			}
			return pending("waiting for %s External Secrets Operator Ready", tier)
		}
	}
	t, err := s.target(ctx)
	if err != nil {
		return err
	}
	if !t.managed() {
		return errNoSecretBackend
	}
	if c := meta.FindStatusCondition(t.cp.Status.Conditions, "SecretsReady"); c == nil || c.Status != metav1.ConditionTrue {
		message := "not reported"
		if c != nil {
			message = c.Message
		}
		return pending("waiting for ControlPlane %s SecretsReady: %s", t.cp.Name, message)
	}
	keys, err := openBaoKeys(ctx, s.r.Management, s.r.Options.Namespace, t.cp.Name, controlPlaneOwner(t.cp))
	if err != nil {
		return err
	}
	if keys == nil || len(keys["root-token"]) == 0 {
		return pending("waiting for the OpenBao keys of ControlPlane %s", t.cp.Name)
	}
	svc, err := s.r.Management.Kube.CoreV1().Services(t.namespace).Get(ctx, OpenBaoService, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return pending("waiting for Service %s/%s", t.namespace, OpenBaoService)
	}
	if err != nil {
		return err
	}
	if net.ParseIP(svc.Spec.ClusterIP) == nil {
		return fmt.Errorf("OpenBao Service %s/%s has no routable ClusterIP", t.namespace, OpenBaoService)
	}
	// Tier pods cannot resolve management Service names.
	server := "http://" + net.JoinHostPort(svc.Spec.ClusterIP, strconv.Itoa(OpenBaoPort))
	for _, u := range secretStoreNetwork(s.o.Name, t.namespace, tierSelector(s.o)) {
		if err = s.r.Management.apply(ctx, s.o, "ciliumclusterwidenetworkpolicies", u); err != nil {
			return err
		}
	}
	bao := newOpenBao(s.openBaoAddress(t.namespace), string(keys["root-token"]))
	// People sign in with OIDC once the ControlPlane has configured it
	// (SecretsAccessReady); its status change requeues the Organization.
	if _, err = bao.configurePeople(ctx, s.o.Name, tiers, controlPlanePeopleAccess(t.cp)); err != nil {
		return err
	}
	for _, tier := range tiers {
		c, err := s.bootstrap(ctx, tier)
		if err != nil {
			return err
		}
		issuer, jwks, err := s.issuer(ctx, c)
		if err != nil {
			return s.contractDrift(ctx, tier, err)
		}
		if err = bao.configureTier(ctx, s.o.Name, tier, issuer, jwks); err != nil {
			return err
		}
		if err = c.apply(ctx, s.o, "serviceaccounts", obj("v1", "ServiceAccount", ExternalSecretsNamespace, SecretStoreAccount, nil)); err != nil {
			return s.contractDrift(ctx, tier, err)
		}
		if err = c.apply(ctx, s.o, "clustersecretstores", DefaultSecretStoreObject(s.o.Name, tier, server)); err != nil {
			return s.contractDrift(ctx, tier, err)
		}
		got, err := c.get(ctx, esoAPI, "clustersecretstores", "", DefaultSecretStore)
		if err != nil {
			return s.contractDrift(ctx, tier, err)
		}
		if ok, msg := storeReady(got); !ok {
			if msg != "" {
				return pending("%s ClusterSecretStore %s is not Ready: %s", tier, DefaultSecretStore, msg)
			}
			return pending("waiting for %s ClusterSecretStore %s Ready", tier, DefaultSecretStore)
		}
	}
	return nil
}

// deleteSecretBackend removes the OpenBao mounts, auth methods and policies
// of the Organization's tiers, with the secrets stored in them. Without a
// managed OpenBao, or without its keys, there is nothing to remove.
func (s *session) deleteSecretBackend(ctx context.Context) error {
	t, err := s.target(ctx)
	if err != nil || !t.managed() {
		return err
	}
	keys, err := openBaoKeys(ctx, s.r.Management, s.r.Options.Namespace, t.cp.Name, controlPlaneOwner(t.cp))
	if err != nil || keys == nil || len(keys["root-token"]) == 0 {
		return err
	}
	bao := newOpenBao(s.openBaoAddress(t.namespace), string(keys["root-token"]))
	if err = bao.removePeople(ctx, s.o.Name); err != nil {
		return pending("removing the OpenBao OIDC roles: %v", err)
	}
	for _, tier := range Tiers(s.o) {
		if err = bao.removeTier(ctx, s.o.Name, tier); err != nil {
			return pending("removing the OpenBao secrets of %s: %v", tier, err)
		}
	}
	return nil
}
