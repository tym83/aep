package operator

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// secretsStep runs the SecretsReady step of a fresh control plane session.
func (f *cpFixture) secretsStep() error {
	return f.r.session(f.cp).secrets(f.ctx)
}

func TestControlPlaneSecretBackend(t *testing.T) {
	f := newCPFixture(t)
	var waiting *pendingError
	if err := f.secretsStep(); !errors.As(err, &waiting) || !strings.Contains(err.Error(), "waiting for OpenBAO tenant-aepcp/secrets Ready") {
		t.Fatal(err)
	}
	app, err := f.mgmt.get(f.ctx, appsAPI, "openbaos", cpNS, OpenBaoApplication)
	if err != nil || app.GetLabels()[ControlPlaneLabel] != "cp-uid" || !reflect.DeepEqual(app.Object["spec"], M{"external": false, "ui": false}) {
		t.Fatal(err, app)
	}
	// Only the operator namespace may reach OpenBao through this policy.
	policy, err := f.mgmt.get(f.ctx, "cilium.io/v2", "ciliumclusterwidenetworkpolicies", "", "aep-cp-default-openbao")
	if err != nil || !reflect.DeepEqual(policy.Object["spec"], M{"endpointSelector": M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": cpNS, "k8s:app.kubernetes.io/name": "openbao"}},
		"ingress": []any{M{"fromEndpoints": []any{M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": "aep-system"}}}, "toPorts": []any{M{"ports": []any{M{"port": "8200", "protocol": "TCP"}}}}}}}) {
		t.Fatal(err, policy)
	}
	f.markReady(f.mgmtDyn, appsAPI, "openbaos", cpNS, OpenBaoApplication)
	if err := f.secretsStep(); err != nil {
		t.Fatal(err)
	}
	keys, err := f.mgmt.get(f.ctx, "v1", "secrets", "aep-system", "openbao-cp-default")
	if err != nil || keys.GetLabels()[ControlPlaneLabel] != "cp-uid" || dataValue(t, keys, "unseal-key") != f.bao.unsealKey || dataValue(t, keys, "root-token") != f.bao.rootToken {
		t.Fatal(err, keys)
	}
	if f.bao.inits != 1 || f.bao.sealed {
		t.Fatal("OpenBao must be initialized once and unsealed", f.bao.inits, f.bao.sealed)
	}
	// A restarted OpenBao comes back sealed and is unsealed with the stored key.
	f.bao.sealed = true
	if err := f.secretsStep(); err != nil {
		t.Fatal(err)
	}
	if f.bao.inits != 1 || f.bao.sealed || f.bao.unseals != 2 {
		t.Fatal(f.bao.inits, f.bao.sealed, f.bao.unseals)
	}
	if err := f.secretsStep(); err != nil || f.bao.unseals != 2 {
		t.Fatal("an unsealed OpenBao was unsealed again", err)
	}
	// A rotated root token that the Secret does not hold is reported.
	f.bao.rootToken = "rotated"
	if err := f.secretsStep(); err == nil || !strings.Contains(err.Error(), "rejects the stored root token") {
		t.Fatal(err)
	}
}

func TestControlPlaneSecretBackendWithoutKeys(t *testing.T) {
	f := newCPFixture(t)
	f.bao.initialized = true
	_ = f.secretsStep()
	f.markReady(f.mgmtDyn, appsAPI, "openbaos", cpNS, OpenBaoApplication)
	if err := f.secretsStep(); err == nil || !strings.Contains(err.Error(), "does not hold its unseal key and root token") {
		t.Fatal(err)
	}
	if f.bao.inits != 0 {
		t.Fatal("an initialized OpenBao was initialized again")
	}
}

func TestControlPlaneSecretBackendRefusesForeignKeys(t *testing.T) {
	f := newCPFixture(t)
	foreign := secretObject("aep-system", "openbao-cp-default", map[string][]byte{"unseal-key": []byte("k"), "root-token": []byte("t")})
	foreign.SetLabels(map[string]string{OwnerLabel: "org-uid"})
	f.create(f.mgmtDyn, "secrets", foreign)
	_ = f.secretsStep()
	f.markReady(f.mgmtDyn, appsAPI, "openbaos", cpNS, OpenBaoApplication)
	if err := f.secretsStep(); err == nil || !strings.Contains(err.Error(), "without control plane ownership") {
		t.Fatal(err)
	}
	if f.bao.inits != 0 {
		t.Fatal("OpenBao was initialized next to foreign keys")
	}
}
