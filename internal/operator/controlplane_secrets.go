package operator

import (
	"context"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// openBaoKeysSecret is the operator namespace Secret holding the unseal key
// and root token of the OpenBao of ControlPlane cp.
func openBaoKeysSecret(cp string) string { return "openbao-cp-" + cp }

// openBaoPods selects the server pods of the control plane OpenBao in ns.
func openBaoPods(ns string) M {
	return M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": ns, "k8s:app.kubernetes.io/name": "openbao"}}
}

func (s *controlPlaneSession) openBaoPolicyName() string { return "aep-cp-" + s.cp.Name + "-openbao" }

// openBaoAddress is the operator's address of this control plane's OpenBao.
func (s *controlPlaneSession) openBaoAddress() string {
	if s.r.OpenBaoURL != nil {
		return s.r.OpenBaoURL(s.ns)
	}
	return openBaoURL(s.ns)
}

// secrets installs the secret backend of the data planes: a Cozystack OpenBAO
// application in the control plane tenant, reachable by the operator,
// initialized once with its keys kept in the operator namespace and unsealed
// whenever it restarts sealed.
func (s *controlPlaneSession) secrets(ctx context.Context) error {
	mgmt := s.r.Management
	// The UI is served only with OIDC sign-in, at the secrets host.
	app := obj(appsAPI, "OpenBAO", s.ns, OpenBaoApplication, M{"external": false, "ui": s.r.Options.manageSecretsAccess()})
	if e := mgmt.applyAs(ctx, s.owner, "openbaos", app); e != nil {
		return e
	}
	policy := obj("cilium.io/v2", "CiliumClusterwideNetworkPolicy", "", s.openBaoPolicyName(), M{"endpointSelector": openBaoPods(s.ns),
		"ingress": []any{M{"fromEndpoints": []any{M{"matchLabels": M{"k8s:io.kubernetes.pod.namespace": s.r.Options.Namespace}}}, "toPorts": ports(strconv.Itoa(OpenBaoPort))}}})
	if e := mgmt.applyAs(ctx, s.owner, "ciliumclusterwidenetworkpolicies", policy); e != nil {
		return e
	}
	got, e := mgmt.get(ctx, appsAPI, "openbaos", s.ns, OpenBaoApplication)
	if e != nil {
		return e
	}
	if !ready(got) {
		if msg := failureMessage(got); msg != "" {
			return pending("OpenBAO %s/%s is not Ready: %s", s.ns, OpenBaoApplication, msg)
		}
		return pending("waiting for OpenBAO %s/%s Ready", s.ns, OpenBaoApplication)
	}
	bao := newOpenBao(s.openBaoAddress(), "")
	status, e := bao.sealStatus(ctx)
	if e != nil {
		return pending("waiting for OpenBao %s/%s to answer: %v", s.ns, OpenBaoService, e)
	}
	name := openBaoKeysSecret(s.cp.Name)
	stored, e := openBaoKeys(ctx, mgmt, s.r.Options.Namespace, s.cp.Name, s.owner)
	if e != nil {
		return e
	}
	if !status.Initialized {
		if stored != nil {
			return fmt.Errorf("OpenBao %s/%s is not initialized but Secret %s/%s already holds keys; delete the Secret only if they belong to no other OpenBao", s.ns, OpenBaoService, s.r.Options.Namespace, name)
		}
		key, root, e := bao.initialize(ctx)
		if e != nil {
			return e
		}
		stored = map[string][]byte{"unseal-key": []byte(key), "root-token": []byte(root)}
		// The keys exist only in this response: retry the write before giving up.
		for attempt := 0; attempt < 3; attempt++ {
			if e = mgmt.applyAs(ctx, s.owner, "secrets", secretObject(s.r.Options.Namespace, name, stored)); e == nil {
				break
			}
		}
		if e != nil {
			return fmt.Errorf("OpenBao %s/%s was initialized but its keys could not be stored in Secret %s/%s: %w; delete OpenBAO %s/%s to start over", s.ns, OpenBaoService, s.r.Options.Namespace, name, e, s.ns, OpenBaoApplication)
		}
		status.Sealed = true
	}
	if len(stored["unseal-key"]) == 0 || len(stored["root-token"]) == 0 {
		return fmt.Errorf("OpenBao %s/%s is initialized but Secret %s/%s does not hold its unseal key and root token; restore the Secret or delete OpenBAO %s/%s to start over", s.ns, OpenBaoService, s.r.Options.Namespace, name, s.ns, OpenBaoApplication)
	}
	if status.Sealed {
		if e = bao.unseal(ctx, string(stored["unseal-key"])); e != nil {
			return e
		}
	}
	bao.token = string(stored["root-token"])
	if _, e = bao.mounted(ctx, "mounts"); e != nil {
		return fmt.Errorf("OpenBao %s/%s rejects the stored root token: %w", s.ns, OpenBaoService, e)
	}
	s.secretsMessage = fmt.Sprintf("OpenBao %s/%s is unsealed", s.ns, OpenBaoService)
	return nil
}

// openBaoKeys reads the OpenBao keys Secret of ControlPlane cp from the
// operator namespace ns; nil means there is none. A Secret without the
// control plane's label is refused.
func openBaoKeys(ctx context.Context, mgmt *Cluster, ns, cp string, owner ownerKey) (map[string][]byte, error) {
	u, e := mgmt.get(ctx, "v1", "secrets", ns, openBaoKeysSecret(cp))
	if apierrors.IsNotFound(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if u.GetLabels()[owner.label] != owner.value {
		return nil, fmt.Errorf("refusing to use Secret %s/%s without %s ownership", ns, u.GetName(), owner.kind)
	}
	return map[string][]byte{"unseal-key": secretValue(u, "unseal-key"), "root-token": secretValue(u, "root-token")}, nil
}
