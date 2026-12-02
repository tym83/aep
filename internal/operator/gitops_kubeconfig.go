package operator

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
)

// gitOpsKubeconfigKey is the key of the derived kubeconfig Secret.
const gitOpsKubeconfigKey = "value"

// GitOpsKubeconfigName names the kubeconfig Secret the organization's
// Kustomization uses to reach the control plane.
func GitOpsKubeconfigName(org string) string { return GitOpsName(org) + "-kubeconfig" }

// gitOpsKubeconfig derives the kubeconfig for kustomize-controller from the
// cluster's super-admin.svc kubeconfig. Cozystack runs kustomize-controller
// on the host network with ClusterFirst DNS, so it cannot resolve Service
// names; the derived copy dials the Service ClusterIP and keeps verifying
// the API server certificate against the original Service host name.
func (s *session) gitOpsKubeconfig(ctx context.Context, t controlPlaneTarget) error {
	src, err := s.r.Management.get(ctx, "v1", "secrets", t.namespace, "kubernetes-"+t.cluster+"-admin-kubeconfig")
	if err != nil {
		return err
	}
	encoded, _, _ := unstructured.NestedString(src.Object, "data", "super-admin.svc")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return err
	}
	data, err := rewriteKubeconfigToClusterIP(raw, func(host string) (string, error) {
		svc, e := s.r.Management.get(ctx, "v1", "services", t.namespace, "kubernetes-"+t.cluster)
		if e != nil {
			return "", e
		}
		if ip, _, _ := unstructured.NestedString(svc.Object, "spec", "clusterIP"); ip != "" && ip != "None" {
			return ip, nil
		}
		return "", fmt.Errorf("service %s/kubernetes-%s has no ClusterIP", t.namespace, t.cluster)
	})
	if err != nil {
		return fmt.Errorf("deriving the GitOps kubeconfig: %w", err)
	}
	return s.r.Management.apply(ctx, s.o, "secrets", secretObject(t.namespace, GitOpsKubeconfigName(s.o.Name), map[string][]byte{gitOpsKubeconfigKey: data}))
}

// rewriteKubeconfigToClusterIP points every cluster of raw at the address
// resolve returns for its host and pins TLS verification to that host.
func rewriteKubeconfigToClusterIP(raw []byte, resolve func(host string) (string, error)) ([]byte, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("source kubeconfig is empty")
	}
	cfg, err := clientcmd.Load(raw)
	if err != nil {
		return nil, err
	}
	for name, c := range cfg.Clusters {
		u, e := url.Parse(c.Server)
		if e != nil || u.Hostname() == "" {
			return nil, fmt.Errorf("cluster %s has an invalid server", name)
		}
		host := u.Hostname()
		if net.ParseIP(host) != nil {
			continue
		}
		ip, e := resolve(host)
		if e != nil {
			return nil, e
		}
		if c.TLSServerName == "" {
			c.TLSServerName = host
		}
		u.Host = net.JoinHostPort(ip, u.Port())
		if u.Port() == "" {
			u.Host = ip
		}
		c.Server = u.String()
	}
	return clientcmd.Write(*cfg)
}
