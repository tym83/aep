package operator

import (
	"context"
	"slices"

	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// UserAccessLabel marks the bindings that grant organization users access to
// Cozystack tenants and tier clusters, so pruning never touches other RBAC.
const UserAccessLabel = "aep.aenix.io/user-access"

// DashboardNamespace holds the Cozystack dashboard Role that every tenant
// user needs to open the dashboard.
const DashboardNamespace = "cozy-public"

const dashboardRole = "cozy:tenant:dashboard"

// UserGrant is the access of one AEP role. Tenant columns are Cozystack
// tenant access levels (ClusterRole cozy:tenant:<level>) in the management
// namespaces tenant-<org>, tenant-<org>-nonprod and tenant-<org>-prod;
// AppCluster is the ClusterRole bound inside every tier application cluster.
type UserGrant struct {
	Role, Organization, Nonprod, Prod, AppCluster string
}

// UserGrants is the single mapping of AEP roles to rights. Developers, approvers
// and auditors only read: developers order services and deploy through
// OpenChoreo, and the Cozystack use level would expose the tenant's admin
// kubeconfig through tenantsecrets. Platform
// engineers and organization admins administer. Inside tier clusters only
// the admin level is writable, mirroring the Cozystack Kubernetes chart, whose
// oidc.users roles map admin to cluster-admin and view to view: everything else
// is delivered through OpenChoreo and GitOps. Nobody receives super-admin,
// which can create tenants.
var UserGrants = []UserGrant{
	{Role: "developer", Organization: "view", Nonprod: "view", Prod: "view", AppCluster: "view"},
	{Role: "platform", Organization: "admin", Nonprod: "admin", Prod: "admin", AppCluster: "cluster-admin"},
	{Role: "approver", Organization: "view", Nonprod: "view", Prod: "view", AppCluster: "view"},
	{Role: "auditor", Organization: "view", Nonprod: "view", Prod: "view", AppCluster: "view"},
	{Role: "admin", Organization: "admin", Nonprod: "admin", Prod: "admin", AppCluster: "cluster-admin"},
}

// level returns the Cozystack tenant level of g in a tier namespace, or in
// the organization's parent tenant for tier "".
func (g UserGrant) level(tier string) string {
	switch tier {
	case "":
		return g.Organization
	case "prod":
		return g.Prod
	default:
		return g.Nonprod
	}
}

// UserGroups returns the OIDC group names of an AEP role. Keycloak emits a
// group with or without its leading slash depending on the groups mapper's
// full-path setting, so both spellings are bound.
func UserGroups(org, role string) []string {
	g := "aep-" + org + "-" + role
	return []string{g, "/" + g}
}

func groupSubjects(org string, roles ...string) []any {
	var out []any
	for _, role := range roles {
		for _, g := range UserGroups(org, role) {
			out = append(out, M{"kind": "Group", "apiGroup": "rbac.authorization.k8s.io", "name": g})
		}
	}
	return out
}

func userBinding(kind, ns, name, roleKind, roleName string, subjects []any) *unstructured.Unstructured {
	u := obj("rbac.authorization.k8s.io/v1", kind, ns, name, nil)
	u.SetLabels(map[string]string{UserAccessLabel: "true"})
	u.Object["roleRef"] = M{"apiGroup": "rbac.authorization.k8s.io", "kind": roleKind, "name": roleName}
	u.Object["subjects"] = subjects
	return u
}

// TenantUserBindings renders the RoleBindings that grant the organization's
// AEP groups their Cozystack tenant levels, keyed by namespace. The level is
// part of the name because a RoleBinding's roleRef is immutable.
func TenantUserBindings(org string, tiers []string) map[string][]*unstructured.Unstructured {
	out := map[string][]*unstructured.Unstructured{}
	for _, tier := range append([]string{""}, tiers...) {
		ns := TenantNamespace(org, tier)
		for _, g := range UserGrants {
			level := g.level(tier)
			out[ns] = append(out[ns], userBinding("RoleBinding", ns, "aep:"+g.Role+":"+level, "ClusterRole", "cozy:tenant:"+level, groupSubjects(org, g.Role)))
		}
	}
	return out
}

// dashboardBinding lets every AEP group of the organization open the
// Cozystack dashboard, as the tenant chart does for the tenant's own groups.
func dashboardBinding(org string) *unstructured.Unstructured {
	roles := make([]string, 0, len(UserGrants))
	for _, g := range UserGrants {
		roles = append(roles, g.Role)
	}
	return userBinding("RoleBinding", DashboardNamespace, "aep:"+org+":dashboard", "Role", dashboardRole, groupSubjects(org, roles...))
}

// AppClusterUserBindings renders the ClusterRoleBindings installed in every
// tier cluster with the bootstrap contract.
func AppClusterUserBindings(org string) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, g := range UserGrants {
		out = append(out, userBinding("ClusterRoleBinding", "", "aep:user:"+g.Role+":"+g.AppCluster, "ClusterRole", g.AppCluster, groupSubjects(org, g.Role)))
	}
	return out
}

// tenantAccess grants the organization's AEP groups access to its Cozystack
// tenants and the dashboard, and removes bindings the mapping no longer
// contains. With enabled false it only removes them.
func (s *session) tenantAccess(ctx context.Context, enabled bool) error {
	desired := map[string][]*unstructured.Unstructured{}
	if enabled {
		desired = TenantUserBindings(s.o.Name, Tiers(s.o))
		// Older Cozystack releases have no dashboard Role; nothing to bind then.
		if _, e := s.r.Management.get(ctx, "rbac.authorization.k8s.io/v1", "roles", DashboardNamespace, dashboardRole); e == nil {
			desired[DashboardNamespace] = []*unstructured.Unstructured{dashboardBinding(s.o.Name)}
		} else if !errors.IsNotFound(e) {
			return e
		}
	}
	namespaces := []string{TenantNamespace(s.o.Name, ""), DashboardNamespace}
	for _, t := range Tiers(s.o) {
		namespaces = append(namespaces, TenantNamespace(s.o.Name, t))
	}
	for _, ns := range namespaces {
		var names []string
		for _, u := range desired[ns] {
			if e := s.r.Management.apply(ctx, s.o, "rolebindings", u); e != nil {
				return e
			}
			names = append(names, u.GetName())
		}
		if e := s.pruneUserBindings(ctx, s.r.Management, "rolebindings", ns, names); e != nil {
			return e
		}
	}
	return nil
}

// pruneUserBindings deletes the owned user-access bindings of ns that are not
// in keep.
func (s *session) pruneUserBindings(ctx context.Context, c *Cluster, r, ns string, keep []string) error {
	items, e := c.resource("rbac.authorization.k8s.io/v1", r, ns).List(ctx, metav1.ListOptions{LabelSelector: OwnerLabel + "=" + string(s.o.UID) + "," + UserAccessLabel + "=true"})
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
		if e = s.deleteObject(ctx, c, r, &items.Items[i]); e != nil {
			return e
		}
	}
	return nil
}

// appClusterUserAccess installs or removes the tier cluster user bindings
// with the super-admin credential of the bootstrap contract.
func (s *session) appClusterUserAccess(ctx context.Context, admin *Cluster) error {
	var names []string
	if s.r.Options.KeycloakEnabled {
		for _, u := range AppClusterUserBindings(s.o.Name) {
			if e := admin.apply(ctx, s.o, "clusterrolebindings", u); e != nil {
				return e
			}
			names = append(names, u.GetName())
		}
	}
	return s.pruneUserBindings(ctx, admin, "clusterrolebindings", "", names)
}
