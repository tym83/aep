package operator

import (
	"context"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// sreAgentNetworkPolicy prunes only this organization's labelled agent policies.
// Listing across namespaces also removes policies after an MCP namespace change.
func (s *session) sreAgentNetworkPolicy(ctx context.Context, enabled bool) error {
	const api = "networking.k8s.io/v1"
	opt := s.r.Options
	name := "aep-" + s.o.Name + "-sre-agent"
	if enabled {
		labels := M{}
		for k, v := range opt.MCPAgentLabels {
			labels[k] = v
		}
		if len(labels) == 0 {
			labels["app.kubernetes.io/name"] = "aep-sre-agent"
		}
		u := obj(api, "NetworkPolicy", opt.MCPNamespace, name, M{
			"podSelector": M{"matchLabels": M{"app.kubernetes.io/instance": opt.MCPRelease, "app.kubernetes.io/name": "cozystack-mcp"}},
			"policyTypes": []any{"Ingress"},
			"ingress":     []any{M{"from": []any{M{"namespaceSelector": M{"matchLabels": M{"kubernetes.io/metadata.name": opt.SREAgentNamespace(s.o.Name)}}, "podSelector": M{"matchLabels": labels}}}, "ports": []any{M{"protocol": "TCP", "port": int64(8443)}}}},
		})
		u.SetLabels(map[string]string{SREAgentNamespaceLabel: "true"})
		if err := s.r.Management.apply(ctx, s.o, "networkpolicies", u); err != nil {
			return err
		}
	}
	items, err := s.r.Management.resource(api, "networkpolicies", "").List(ctx, metav1.ListOptions{LabelSelector: OwnerLabel + "=" + string(s.o.UID) + "," + SREAgentNamespaceLabel + "=true"})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for i := range items.Items {
		u := &items.Items[i]
		if enabled && u.GetNamespace() == opt.MCPNamespace && u.GetName() == name {
			continue
		}
		if err = s.deleteObject(ctx, s.r.Management, "networkpolicies", u); err != nil {
			return err
		}
	}
	return nil
}
