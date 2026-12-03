package operator

import (
	"context"
	stderrors "errors"
	"fmt"
	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/kinds"
	errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
	"time"
)

func (r *Reconciler) finalize(ctx context.Context, o *api.Organization) (ctrl.Result, error) {
	if !slices.Contains(o.Finalizers, finalizer) {
		return ctrl.Result{}, nil
	}
	s := &session{r: r, o: o, tiers: map[string]*Cluster{}}
	err := s.delete(ctx)
	if err != nil {
		o.Status.Phase = "DeletionBlocked"
		setCondition(o, "TenantsReady", false, "DeletionBlocked", err.Error())
		if e := r.Status().Update(ctx, o); e != nil {
			return ctrl.Result{}, e
		}
		var waiting *pendingError
		if stderrors.As(err, &waiting) {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	base := o.DeepCopy()
	o.Finalizers = slices.DeleteFunc(o.Finalizers, func(v string) bool { return v == finalizer })
	return ctrl.Result{}, r.Patch(ctx, o, client.MergeFrom(base))
}
func (s *session) delete(ctx context.Context) error {
	if s.o.Annotations["aep.aenix.io/confirm-delete"] != s.o.Name {
		return pending("set aep.aenix.io/confirm-delete=%s after removing all ServiceClaims, Components and Projects", s.o.Name)
	}
	if e := s.controlPlane(ctx); e != nil {
		return e
	}
	// Stop the organization repository first, orphaning its objects: Flux
	// would otherwise recreate the Components and Projects that must be
	// removed before teardown.
	if t, e := s.target(ctx); e != nil {
		return e
	} else if e = s.cleanupGitOps(ctx, t); e != nil {
		return e
	}
	// Flux uninstalls the ITSM bridge while its Roles in the tenant
	// namespaces still exist; its Keycloak client goes with the others.
	if e := s.cleanupSREAgent(ctx); e != nil {
		return e
	}
	if e := s.cleanupITSM(ctx); e != nil {
		return e
	}
	if e := s.cleanupAlerting(ctx); e != nil {
		return e
	}
	if e := s.cleanupAudit(ctx); e != nil {
		return e
	}
	if !s.o.Status.DeletionStarted {
		// OpenChoreo keeps a DeploymentPipeline while any Project references it, so
		// Projects must be gone before teardown starts, not only Components.
		for _, kind := range []struct{ resource, name string }{{"components", "Component"}, {"projects", "Project"}} {
			items, e := s.cp.list(ctx, ocAPI, kind.resource, s.o.Name)
			if e != nil && !errors.IsNotFound(e) {
				return e
			}
			if len(items) > 0 {
				return pending("%s %s/%s blocks deletion", kind.name, s.o.Name, items[0].GetName())
			}
		}
		for _, t := range Tiers(s.o) {
			if err := s.retainedAIDataServices(ctx, t); err != nil {
				return err
			}
			ns := TenantNamespace(s.o.Name, t)
			_, e := s.r.Management.get(ctx, appsAPI, "kuberneteses", ns, "apps")
			if errors.IsNotFound(e) {
				continue
			}
			if e != nil {
				return e
			}
			sec, e := s.r.Management.Kube.CoreV1().Secrets(s.r.Options.Namespace).Get(ctx, "operator-access-"+s.o.Name+"-"+t, metav1.GetOptions{})
			if e != nil {
				return fmt.Errorf("cannot verify claims in %s: %w", ns, e)
			}
			cfg, e := clientcmd.RESTConfigFromKubeConfig(sec.Data["kubeconfig"])
			if e != nil {
				return e
			}
			c, e := NewCluster(cfg)
			if e != nil {
				return e
			}
			claims, e := c.list(ctx, "aep.aenix.io/v1alpha1", "serviceclaims", "")
			if e != nil {
				return e
			}
			if len(claims) > 0 {
				return pending("ServiceClaim %s/%s in %s blocks deletion", claims[0].GetNamespace(), claims[0].GetName(), t)
			}
			// Retained managed applications must never disappear with their tenant.
			for _, kind := range []string{"postgreses", "redises"} {
				items, e := s.r.Management.list(ctx, appsAPI, kind, ns)
				if e != nil {
					return e
				}
				if len(items) > 0 {
					return pending("managed service %s/%s blocks tenant deletion", ns, items[0].GetName())
				}
			}
			if e = retainedKafka(ctx, c, t); e != nil {
				return e
			}
		}
		s.o.Status.DeletionStarted = true
		if e := s.r.Status().Update(ctx, s.o); e != nil {
			return e
		}
	}
	if err := s.cleanupAI(ctx); err != nil {
		return err
	}
	// Organizations created by older releases carry admission rules that block finalizer release.
	if _, e := s.cp.get(ctx, "v1", "namespaces", "", s.o.Name); e == nil {
		if e = s.admission(ctx); e != nil {
			return e
		}
	} else if !errors.IsNotFound(e) {
		return e
	}
	var external api.ExternalClusterList
	if err := s.r.List(ctx, &external, client.InNamespace("tenant-"+s.o.Name)); err != nil {
		return err
	}
	for i := range external.Items {
		ec := &external.Items[i]
		if ec.Spec.Organization != s.o.Name {
			continue
		}
		if err := s.r.Delete(ctx, ec); client.IgnoreNotFound(err) != nil {
			return err
		}
		return pending("waiting for ExternalCluster %s cleanup", ec.Name)
	}
	var e error
	// Delete one dependency layer at a time; wait for finalizers before advancing.
	for _, r := range []string{"secretreferences", "authzrolebindings", "authzroles", "deploymentpipelines", "environments", "dataplanes"} {
		if e = s.deleteOwned(ctx, s.cp, ocAPI, r, s.o.Name); e != nil {
			return e
		}
	}
	if e = s.deleteSecretBackend(ctx); e != nil {
		return e
	}
	if e = s.deleteKeycloakClients(ctx); e != nil {
		return e
	}
	for i := len(Tiers(s.o)) - 1; i >= 0; i-- {
		t := Tiers(s.o)[i]
		ns := TenantNamespace(s.o.Name, t)
		if e = s.deleteOwnedReleases(ctx, ns); e != nil {
			return e
		}
		for _, r := range []string{"ocirepositories", "helmrepositories"} {
			if e = s.deleteOwned(ctx, s.r.Management, "source.toolkit.fluxcd.io/v1", r, ns); e != nil {
				return e
			}
		}
	}
	if e = s.deleteOwned(ctx, s.r.Management, "cilium.io/v2", "ciliumclusterwidenetworkpolicies", ""); e != nil {
		return e
	}
	for _, r := range []string{"deployments", "configmaps", "serviceaccounts"} {
		av := "v1"
		if r == "deployments" {
			av = "apps/v1"
		}
		if e = s.deleteOwned(ctx, s.r.Management, av, r, s.r.Options.Namespace); e != nil {
			return e
		}
	}
	for i := len(Tiers(s.o)) - 1; i >= 0; i-- {
		ns := TenantNamespace(s.o.Name, Tiers(s.o)[i])
		for _, r := range []string{"rolebindings", "roles", "kubernetesnodeses", "kuberneteses"} {
			av := appsAPI
			if r == "roles" || r == "rolebindings" {
				av = "rbac.authorization.k8s.io/v1"
			}
			if e = s.deleteOwned(ctx, s.r.Management, av, r, ns); e != nil {
				return e
			}
		}
	}
	// User access bindings outside the tier namespaces: the parent tenant and
	// the dashboard namespace, which outlives the organization.
	for _, ns := range []string{TenantNamespace(s.o.Name, ""), DashboardNamespace} {
		if e = s.deleteOwned(ctx, s.r.Management, "rbac.authorization.k8s.io/v1", "rolebindings", ns); e != nil {
			return e
		}
	}
	// The change service credential Role of the parent tenant.
	if e = s.deleteOwned(ctx, s.r.Management, "rbac.authorization.k8s.io/v1", "roles", TenantNamespace(s.o.Name, "")); e != nil {
		return e
	}
	if e = s.deleteOwned(ctx, s.r.Management, appsAPI, "tenants", TenantNamespace(s.o.Name, "")); e != nil {
		return e
	}
	if e = s.deleteNamed(ctx, s.r.Management, appsAPI, "tenants", "tenant-root", s.o.Name); e != nil {
		return e
	}
	if e = s.deleteNamed(ctx, s.cp, "v1", "namespaces", "", s.o.Name); e != nil {
		return e
	}
	for _, r := range []string{"validatingadmissionpolicybindings", "validatingadmissionpolicies"} {
		if e = s.deleteOwned(ctx, s.cp, "admissionregistration.k8s.io/v1", r, ""); e != nil {
			return e
		}
	}
	return s.deleteOwned(ctx, s.r.Management, "v1", "secrets", s.r.Options.Namespace)
}

// retainedKafka blocks deletion while a tier cluster still holds Kafka. With
// no ServiceClaims left, every remaining bridge Kafka is a retained one.
// Without the Strimzi CRDs there is none.
func retainedKafka(ctx context.Context, c *Cluster, tier string) error {
	kafkas, e := c.list(ctx, "kafka.strimzi.io/v1", "kafkas", kinds.KafkaNamespace)
	if e != nil && !errors.IsNotFound(e) {
		return e
	}
	if len(kafkas) > 0 {
		return pending("managed service %s/%s in %s blocks tenant deletion", kinds.KafkaNamespace, kafkas[0].GetName(), tier)
	}
	return nil
}
func (s *session) deleteOwned(ctx context.Context, c *Cluster, av, r, ns string) error {
	items, e := c.resource(av, r, ns).List(ctx, metav1.ListOptions{LabelSelector: OwnerLabel + "=" + string(s.o.UID)})
	if e != nil {
		return e
	}
	for _, u := range items.Items {
		if e = s.deleteObject(ctx, c, r, &u); e != nil {
			return e
		}
	}
	if len(items.Items) > 0 {
		return pending("waiting for owned %s in %s to be deleted", r, ns)
	}
	return nil
}

// deleteOwnedReleases removes the owned HelmReleases of ns in reverse
// dependency order: a release goes only after every release that depends on
// it is gone. Uninstalling a dependency first (kgateway with its CRDs before
// the data plane) leaves Helm unable to map the dependent release's objects,
// and its uninstall fails forever.
func (s *session) deleteOwnedReleases(ctx context.Context, ns string) error {
	items, e := s.r.Management.resource(helmAPI, "helmreleases", ns).List(ctx, metav1.ListOptions{LabelSelector: OwnerLabel + "=" + string(s.o.UID)})
	if e != nil {
		return e
	}
	if len(items.Items) == 0 {
		return nil
	}
	needed := map[string]bool{}
	for _, u := range items.Items {
		deps, _, _ := unstructured.NestedSlice(u.Object, "spec", "dependsOn")
		for _, d := range deps {
			m, _ := d.(map[string]any)
			name, _ := m["name"].(string)
			if depNS, _ := m["namespace"].(string); name != "" && (depNS == "" || depNS == ns) {
				needed[name] = true
			}
		}
	}
	for i := range items.Items {
		u := &items.Items[i]
		if needed[u.GetName()] {
			continue
		}
		if e = s.deleteObject(ctx, s.r.Management, "helmreleases", u); e != nil {
			return e
		}
	}
	return pending("waiting for owned helmreleases in %s to be deleted", ns)
}
func (s *session) deleteNamed(ctx context.Context, c *Cluster, av, r, ns, name string) error {
	u, e := c.get(ctx, av, r, ns, name)
	if errors.IsNotFound(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if e = s.deleteObject(ctx, c, r, u); e != nil {
		return e
	}
	return pending("waiting for %s %s deletion", r, name)
}
func (s *session) deleteObject(ctx context.Context, c *Cluster, r string, u *unstructured.Unstructured) error {
	if u.GetLabels()[OwnerLabel] != string(s.o.UID) {
		return fmt.Errorf("refusing to delete unowned %s/%s", r, u.GetName())
	}
	uid := u.GetUID()
	policy := metav1.DeletePropagationForeground
	return client.IgnoreNotFound(c.resource(u.GetAPIVersion(), r, u.GetNamespace()).Delete(ctx, u.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: &policy}))
}
