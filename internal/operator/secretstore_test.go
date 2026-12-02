package operator

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// setStatus replaces the status of an object in a fake cluster.
func setStatus(t *testing.T, d *dynamicfake.FakeDynamicClient, av, resource, ns, name string, status M) {
	t.Helper()
	ri := d.Resource(gvr(av, resource)).Namespace(ns)
	u, err := ri.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u.Object["status"] = status
	if _, err = ri.Update(t.Context(), u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func readyStatus(ok bool, message string) M {
	status := "False"
	if ok {
		status = "True"
	}
	return M{"conditions": []any{M{"type": "Ready", "status": status, "message": message}}}
}

type storeFixture struct {
	t       *testing.T
	s       *session
	cp      *api.ControlPlane
	mgmtDyn *dynamicfake.FakeDynamicClient
	tiers   map[string]*dynamicfake.FakeDynamicClient
	bao     *fakeOpenBao
}

// newStoreFixture is an Organization on ControlPlane default with a ready,
// unsealed OpenBao and two tier clusters.
func newStoreFixture(t *testing.T) *storeFixture {
	t.Helper()
	f := &storeFixture{t: t, tiers: map[string]*dynamicfake.FakeDynamicClient{}}
	f.cp = servingControlPlane("default")
	setControlPlaneCondition(f.cp, "SecretsReady", true, "Reconciled", "OpenBao tenant-default/openbao-secrets is unsealed")
	cpNamespace := ControlPlaneNamespace(f.cp)
	mgmt, mgmtDyn, mgmtKube := fakeCluster()
	f.mgmtDyn = mgmtDyn
	f.bao = newFakeOpenBao(t)
	f.bao.initialized, f.bao.sealed = true, false
	keys := secretObject("aep-system", openBaoKeysSecret("default"), map[string][]byte{"unseal-key": []byte(f.bao.unsealKey), "root-token": []byte(f.bao.rootToken)})
	keys.SetLabels(map[string]string{ControlPlaneLabel: string(f.cp.UID)})
	if _, err := mgmtDyn.Resource(gvr("v1", "secrets")).Namespace("aep-system").Create(t.Context(), keys, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgmtKube.CoreV1().Services(cpNamespace).Create(t.Context(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: OpenBaoService, Namespace: cpNamespace}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.30.40"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	jwks, _, _ := jwk(t)
	issuers := map[*Cluster]string{}
	clusters := map[string]*Cluster{}
	for _, tier := range []string{"nonprod", "prod"} {
		c, d, _ := fakeCluster()
		clusters[tier], f.tiers[tier], issuers[c] = c, d, "https://kubernetes-"+tier+".svc"
	}
	r := &Reconciler{Management: mgmt, Options: Options{Namespace: "aep-system"},
		OpenBaoURL: func(ns string) string {
			if ns != cpNamespace {
				t.Errorf("OpenBao requested in %s", ns)
			}
			return f.bao.URL
		},
		ServiceAccountIssuer: func(_ context.Context, c *Cluster) (string, []byte, error) { return issuers[c], jwks, nil }}
	f.s = &session{r: r, o: organization(), tiers: clusters, resolved: &controlPlaneTarget{cp: f.cp, namespace: cpNamespace, cluster: "aepcp"}}
	return f
}

func (f *storeFixture) expect(want string) {
	f.t.Helper()
	err := f.s.secretStore(f.t.Context())
	var waiting *pendingError
	if want == "" {
		if err != nil {
			f.t.Fatal(err)
		}
		return
	}
	if !errors.As(err, &waiting) || !strings.Contains(err.Error(), want) {
		f.t.Fatalf("got %v, want pending %q", err, want)
	}
}

func (f *storeFixture) markESO() {
	for _, tier := range []string{"nonprod", "prod"} {
		setStatus(f.t, f.mgmtDyn, helmAPI, "helmreleases", TenantNamespace("acme", tier), "aep-external-secrets", readyStatus(true, ""))
	}
}

func TestSecretStoreProvisionsEveryTier(t *testing.T) {
	f := newStoreFixture(t)
	ctx := t.Context()
	f.expect("waiting for nonprod External Secrets Operator Ready")
	// ESO comes from the pinned, mirrored chart and depends on nothing else.
	for _, tier := range []string{"nonprod", "prod"} {
		ns := TenantNamespace("acme", tier)
		hr, err := f.s.r.Management.get(ctx, helmAPI, "helmreleases", ns, "aep-external-secrets")
		if err != nil {
			t.Fatal(err)
		}
		spec := hr.Object["spec"].(map[string]any)
		if spec["targetNamespace"] != ExternalSecretsNamespace || spec["releaseName"] != ExternalSecretsChart || spec["dependsOn"] != nil || hr.GetLabels()[OwnerLabel] != "org-uid" {
			t.Fatal(spec)
		}
		if tag, _, _ := unstructured.NestedString(spec, "values", "image", "tag"); !strings.HasPrefix(tag, "v2.0.1@sha256:") {
			t.Fatal("unpinned External Secrets image", tag)
		}
		source, err := f.s.r.Management.get(ctx, "source.toolkit.fluxcd.io/v1", "ocirepositories", ns, "aep-external-secrets")
		if err != nil {
			t.Fatal(err)
		}
		if digest, _, _ := unstructured.NestedString(source.Object, "spec", "ref", "digest"); !strings.HasPrefix(digest, "sha256:") {
			t.Fatal(source.Object["spec"])
		}
		if _, found, _ := unstructured.NestedMap(source.Object, "spec", "layerSelector"); !found {
			t.Fatal("the external-secrets artifact needs its chart layer selected")
		}
	}
	f.markESO()
	f.expect("waiting for nonprod ClusterSecretStore default Ready")
	store, err := f.s.tiers["nonprod"].get(ctx, esoAPI, "clustersecretstores", "", DefaultSecretStore)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(store.Object["spec"], DefaultSecretStoreObject("acme", "nonprod", "http://10.96.30.40:8200").Object["spec"]) || store.GetLabels()[OwnerLabel] != "org-uid" {
		t.Fatal(store.Object)
	}
	vault, _, _ := unstructured.NestedMap(store.Object, "spec", "provider", "vault")
	if vault["path"] != "aep/acme/nonprod" || vault["version"] != "v2" {
		t.Fatal(vault)
	}
	if _, err = f.s.tiers["nonprod"].get(ctx, "v1", "serviceaccounts", ExternalSecretsNamespace, SecretStoreAccount); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"aep-acme-secrets-egress", "aep-acme-secrets-ingress"} {
		policy, err := f.s.r.Management.get(ctx, "cilium.io/v2", "ciliumclusterwidenetworkpolicies", "", name)
		if err != nil || policy.GetLabels()[OwnerLabel] != "org-uid" {
			t.Fatal(name, err)
		}
	}
	egress, _ := f.s.r.Management.get(ctx, "cilium.io/v2", "ciliumclusterwidenetworkpolicies", "", "aep-acme-secrets-egress")
	if want := secretStoreNetwork("acme", "tenant-default", tierSelector(f.s.o))[0].Object["spec"]; !reflect.DeepEqual(egress.Object["spec"], want) {
		t.Fatal(egress.Object["spec"])
	}
	setStatus(t, f.tiers["nonprod"], esoAPI, "clustersecretstores", "", DefaultSecretStore, readyStatus(false, "could not get provider client: permission denied"))
	f.expect("nonprod ClusterSecretStore default is not Ready: could not get provider client: permission denied")
	setStatus(t, f.tiers["nonprod"], esoAPI, "clustersecretstores", "", DefaultSecretStore, readyStatus(true, "store validated"))
	f.expect("waiting for prod ClusterSecretStore default Ready")
	setStatus(t, f.tiers["prod"], esoAPI, "clustersecretstores", "", DefaultSecretStore, readyStatus(true, "store validated"))
	f.expect("")
	f.expect("")
	mounts, auths, policies, writes := f.bao.state()
	for _, tier := range []string{"nonprod", "prod"} {
		path := "aep/acme/" + tier
		if mounts[path+"/"]["type"] != "kv" || auths[path+"/"]["type"] != "jwt" || policies["aep-acme-"+tier+"-read"] == "" || policies["aep-acme-"+tier+"-write"] == "" {
			t.Fatal(tier, mounts, auths, policies)
		}
		config := writes["auth/"+path+"/config"]
		if config["bound_issuer"] != "https://kubernetes-"+tier+".svc" || len(config["jwt_validation_pubkeys"].([]any)) != 2 {
			t.Fatal(tier, config)
		}
	}
	t.Run("deletion removes the tier paths", func(t *testing.T) {
		if err := f.s.deleteSecretBackend(ctx); err != nil {
			t.Fatal(err)
		}
		mounts, auths, policies, _ := f.bao.state()
		for _, tier := range []string{"nonprod", "prod"} {
			if _, ok := mounts["aep/acme/"+tier+"/"]; ok {
				t.Fatal(mounts)
			}
			if _, ok := auths["aep/acme/"+tier+"/"]; ok {
				t.Fatal(auths)
			}
		}
		if len(policies) != 0 {
			t.Fatal(policies)
		}
	})
}

func TestSecretStoreWaitsForControlPlaneBackend(t *testing.T) {
	f := newStoreFixture(t)
	setControlPlaneCondition(f.cp, "SecretsReady", false, "Pending", "waiting for OpenBAO tenant-default/secrets Ready")
	f.expect("waiting for nonprod External Secrets Operator Ready")
	f.markESO()
	f.expect("waiting for ControlPlane default SecretsReady: waiting for OpenBAO tenant-default/secrets Ready")
	if _, err := f.s.tiers["nonprod"].get(t.Context(), esoAPI, "clustersecretstores", "", DefaultSecretStore); err == nil {
		t.Fatal("store created before the backend was ready")
	}
}

// A keys Secret without the ControlPlane's label is never trusted.
func TestSecretStoreRefusesForeignKeys(t *testing.T) {
	f := newStoreFixture(t)
	f.markESOAfterFirstPass()
	keys, _ := f.s.r.Management.get(t.Context(), "v1", "secrets", "aep-system", openBaoKeysSecret("default"))
	keys.SetLabels(map[string]string{OwnerLabel: "org-uid"})
	if _, err := f.mgmtDyn.Resource(gvr("v1", "secrets")).Namespace("aep-system").Update(t.Context(), keys, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.secretStore(t.Context()); err == nil || !strings.Contains(err.Error(), "without control plane ownership") {
		t.Fatal(err)
	}
}

func (f *storeFixture) markESOAfterFirstPass() {
	f.t.Helper()
	f.expect("waiting for nonprod External Secrets Operator Ready")
	f.markESO()
}

// On a legacy aep-cp, External Secrets is installed and the missing store
// is reported, without holding the Organization's Ready phase.
func TestSecretStoreLegacyControlPlane(t *testing.T) {
	f := newStoreFixture(t)
	f.s.resolved = &controlPlaneTarget{namespace: "tenant-aep-cp", cluster: "aepcp"}
	f.markESOAfterFirstPass()
	err := f.s.secretStore(t.Context())
	if !errors.Is(err, errNoSecretBackend) {
		t.Fatal(err)
	}
	if err := f.s.deleteSecretBackend(t.Context()); err != nil {
		t.Fatal(err)
	}
	o := organization()
	for _, tc := range []struct {
		err   error
		phase string
	}{{errNoSecretBackend, "Ready"}, {pending("waiting for prod ClusterSecretStore default Ready"), "Pending"}} {
		st := &fakeStatus{types: []string{"SecretStoreReady"}, gen: 1, ready: "Ready"}
		steps := organizationStepPolicy(o, []reconcileStep{{name: "SecretStoreReady", run: func(context.Context) error { return tc.err }}, {name: "VCSReady", run: func(context.Context) error { return nil }}})
		if _, err := runReconcileSteps(t.Context(), st, steps); err != nil {
			t.Fatal(err)
		}
		c := meta.FindStatusCondition(st.conds, "SecretStoreReady")
		if st.phase != tc.phase || c == nil || c.Status != metav1.ConditionFalse {
			t.Fatal(tc.err, st.phase, st.conds)
		}
		if tc.phase == "Ready" && c.Reason != "NoSecretBackend" {
			t.Fatal(c)
		}
		if reason(st, "VCSReady") != "True/Reconciled" {
			t.Fatal("SecretStoreReady blocked later steps", st.conds)
		}
	}
}

// The tier identity may manage only the store and its ServiceAccount, and
// read the service account issuer keys.
func TestSecretStoreContract(t *testing.T) {
	rules := operatorRules()
	want := []any{
		rule("external-secrets.io", []string{"clustersecretstores"}, []string{"get", "create", "patch"}),
		M{"nonResourceURLs": []any{"/.well-known/openid-configuration", "/openid/v1/jwks"}, "verbs": []any{"get"}},
	}
	for _, w := range want {
		found := false
		for _, r := range rules {
			found = found || reflect.DeepEqual(r, w)
		}
		if !found {
			t.Fatal("missing tier rule", w)
		}
	}
	scoped := roleScopes("acme")[ExternalSecretsNamespace]
	if !reflect.DeepEqual(scoped, []any{rule("", []string{"serviceaccounts"}, []string{"create"}),
		M{"apiGroups": []any{""}, "resources": []any{"serviceaccounts"}, "resourceNames": []any{SecretStoreAccount}, "verbs": []any{"get", "patch"}}}) {
		t.Fatal(scoped)
	}
}

// Once the ControlPlane has configured OIDC sign-in, the Organization binds
// its Keycloak groups to its tier policies, before the stores are Ready, and
// removes the roles with its secret backend.
func TestSecretStorePeopleRoles(t *testing.T) {
	f := newStoreFixture(t)
	ctx := t.Context()
	f.markESOAfterFirstPass()
	f.expect("waiting for nonprod ClusterSecretStore default Ready")
	if _, _, _, writes := f.bao.state(); writes["auth/oidc/role/aep-acme-developer"] != nil {
		t.Fatal("roles created without the OIDC auth method")
	}
	f.bao.mu.Lock()
	f.bao.auths["oidc/"] = M{"type": "oidc"}
	f.bao.mu.Unlock()
	f.expect("waiting for nonprod ClusterSecretStore default Ready")
	_, _, _, writes := f.bao.state()
	developer := writes["auth/oidc/role/aep-acme-developer"]
	if !reflect.DeepEqual(developer["token_policies"], []any{"aep-acme-nonprod-write"}) ||
		!reflect.DeepEqual(developer["bound_audiences"], []any{"aep-openbao-default"}) ||
		!slices.Contains(developer["allowed_redirect_uris"].([]any), any("https://secrets.cp.example.com/ui/vault/auth/oidc/oidc/callback")) {
		t.Fatal(developer)
	}
	if !reflect.DeepEqual(writes["auth/oidc/role/aep-acme-admin"]["token_policies"], []any{"aep-acme-nonprod-write", "aep-acme-prod-write"}) {
		t.Fatal(writes["auth/oidc/role/aep-acme-admin"])
	}
	if err := f.s.deleteSecretBackend(ctx); err != nil {
		t.Fatal(err)
	}
	_, auths, _, writes := f.bao.state()
	for path := range writes {
		if strings.HasPrefix(path, "auth/oidc/role/aep-acme-") {
			t.Fatal("role left behind:", path)
		}
	}
	if auths["oidc/"] == nil {
		t.Fatal("deleting an Organization removed the control plane's OIDC auth method")
	}
}
