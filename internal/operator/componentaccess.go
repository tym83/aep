package operator

import (
	"context"
	"slices"
	"strings"

	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ComponentAccessLabel marks the Roles and RoleBindings that grant AEP
// component service accounts (change service, MCP) access to an
// organization's namespaces, so pruning never touches other RBAC.
const ComponentAccessLabel = "aep.aenix.io/component-access"

// ComponentAccessCondition reports the component access of an Organization.
const ComponentAccessCondition = "ComponentAccessReady"

// ChangeClusterRole names the ClusterRole that the aep-change chart ships for
// one component ("api" or "controller") and that the operator binds in every
// organization namespace.
func ChangeClusterRole(namespace, release, component string) string {
	return namespace + "-" + release + "-org-" + component
}

// MCPClusterRole names the ClusterRole that the aep-mcp chart ships for
// reading tier namespaces.
func MCPClusterRole(namespace, release string) string {
	return namespace + "-" + release + "-tenant"
}

// componentBinding names the binding after its role, which already starts
// with "aep:" for a Role the operator owns.
func componentBinding(ns, roleKind, roleName, saNamespace, sa string) *unstructured.Unstructured {
	name := roleName
	if roleKind == "ClusterRole" {
		name = "aep:" + roleName
	}
	u := obj("rbac.authorization.k8s.io/v1", "RoleBinding", ns, name, nil)
	u.SetLabels(map[string]string{ComponentAccessLabel: "true"})
	u.Object["roleRef"] = M{"apiGroup": "rbac.authorization.k8s.io", "kind": roleKind, "name": roleName}
	u.Object["subjects"] = []any{M{"kind": "ServiceAccount", "name": sa, "namespace": saNamespace}}
	return u
}

// ComponentAccess renders the Roles and RoleBindings that give the component
// service accounts access to the organization's namespaces, keyed by
// namespace. Bindings to chart ClusterRoles are named after the ClusterRole,
// because a RoleBinding's roleRef is immutable: a changed release name yields
// a new binding and the old one is pruned.
func ComponentAccess(opt Options, org string, tiers []string) (roles, bindings map[string][]*unstructured.Unstructured) {
	roles, bindings = map[string][]*unstructured.Unstructured{}, map[string][]*unstructured.Unstructured{}
	if opt.ChangeRelease != "" {
		for _, tier := range tiers {
			ns := TenantNamespace(org, tier)
			bindings[ns] = append(bindings[ns], componentBinding(ns, "ClusterRole", opt.ChangeNamespace+"-"+opt.ChangeRelease+"-ai-controller", opt.ChangeNamespace, opt.ChangeRelease+"-controller"))
		}
		ns := TenantNamespace(org, "")
		components := []string{"api", "controller"}
		if opt.ChangeGitOps {
			components = append(components, "gitops")
		}
		for _, component := range components {
			bindings[ns] = append(bindings[ns], componentBinding(ns, "ClusterRole", ChangeClusterRole(opt.ChangeNamespace, opt.ChangeRelease, component), opt.ChangeNamespace, opt.ChangeRelease+"-"+component))
		}
		// The organization's OpenChoreo credential: a per-organization name,
		// so it cannot live in the chart's ClusterRole.
		name := opt.ChangeNamespace + "-" + opt.ChangeRelease + "-credentials"
		role := obj("rbac.authorization.k8s.io/v1", "Role", ns, "aep:"+name, nil)
		role.SetLabels(map[string]string{ComponentAccessLabel: "true"})
		role.Object["rules"] = []any{M{"apiGroups": []any{""}, "resources": []any{"secrets"}, "resourceNames": []any{strings.ReplaceAll(opt.ChangeSecretNameTemplate, "{org}", org)}, "verbs": []any{"get"}}}
		roles[ns] = append(roles[ns], role)
		bindings[ns] = append(bindings[ns], componentBinding(ns, "Role", role.GetName(), opt.ChangeNamespace, opt.ChangeRelease+"-controller"))
	}
	if opt.MCPRelease != "" {
		for _, tier := range tiers {
			ns := TenantNamespace(org, tier)
			bindings[ns] = append(bindings[ns], componentBinding(ns, "ClusterRole", MCPClusterRole(opt.MCPNamespace, opt.MCPRelease), opt.MCPNamespace, opt.MCPRelease))
		}
	}
	return roles, bindings
}

// componentAccess grants the component service accounts access to the
// organization's namespaces and removes owned grants that are no longer
// desired, including all of them when the components are disabled.
func (s *session) componentAccess(ctx context.Context) error {
	roles, bindings := ComponentAccess(s.r.Options, s.o.Name, Tiers(s.o))
	namespaces := []string{TenantNamespace(s.o.Name, "")}
	for _, t := range Tiers(s.o) {
		namespaces = append(namespaces, TenantNamespace(s.o.Name, t))
	}
	for _, ns := range namespaces {
		// Roles before the bindings that reference them; stale bindings go
		// before their Roles.
		var keepRoles, keepBindings []string
		for _, u := range roles[ns] {
			if e := s.r.Management.apply(ctx, s.o, "roles", u); e != nil {
				return e
			}
			keepRoles = append(keepRoles, u.GetName())
		}
		for _, u := range bindings[ns] {
			if e := s.r.Management.apply(ctx, s.o, "rolebindings", u); e != nil {
				return e
			}
			keepBindings = append(keepBindings, u.GetName())
		}
		if e := s.pruneComponentAccess(ctx, "rolebindings", ns, keepBindings); e != nil {
			return e
		}
		if e := s.pruneComponentAccess(ctx, "roles", ns, keepRoles); e != nil {
			return e
		}
	}
	return nil
}

// pruneComponentAccess deletes the owned component access objects of ns that
// are not in keep.
func (s *session) pruneComponentAccess(ctx context.Context, r, ns string, keep []string) error {
	items, e := s.r.Management.resource("rbac.authorization.k8s.io/v1", r, ns).List(ctx, metav1.ListOptions{LabelSelector: OwnerLabel + "=" + string(s.o.UID) + "," + ComponentAccessLabel + "=true"})
	if errors.IsNotFound(e) {
		return nil
	}
	if e != nil {
		return e
	}
	for i := range items.Items {
		if slices.Contains(keep, items.Items[i].GetName()) {
			continue
		}
		if e = s.deleteObject(ctx, s.r.Management, r, &items.Items[i]); e != nil {
			return e
		}
	}
	return nil
}
