package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func (in *Organization) DeepCopyInto(out *Organization) {
	*out = *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec.AI = in.Spec.AI.DeepCopy()
	if in.Spec.VCS != nil {
		v := *in.Spec.VCS
		out.Spec.VCS = &v
		if v.CABundleSecretRef != nil {
			ref := *v.CABundleSecretRef
			out.Spec.VCS.CABundleSecretRef = &ref
		}
	}
	if in.Spec.GitOps != nil {
		g := *in.Spec.GitOps
		out.Spec.GitOps = &g
	}
	if in.Spec.SREAgent != nil {
		v := *in.Spec.SREAgent
		out.Spec.SREAgent = &v
	}
	if in.Spec.ITSM != nil {
		out.Spec.ITSM = in.Spec.ITSM.DeepCopy()
	}
	out.Spec.Audit = in.Spec.Audit.DeepCopy()
	out.Spec.Compliance = in.Spec.Compliance.DeepCopy()
	out.Spec.Alerting = in.Spec.Alerting.DeepCopy()
	if in.Spec.Policy.RegistryPullSecretRef != nil {
		ref := *in.Spec.Policy.RegistryPullSecretRef
		out.Spec.Policy.RegistryPullSecretRef = &ref
	}
	out.Spec.Policy.Registries = append([]string(nil), in.Spec.Policy.Registries...)
	out.Spec.Policy.PlatformNamespaces = append([]string(nil), in.Spec.Policy.PlatformNamespaces...)
	out.Spec.Policy.PlatformImageTrust.VendorPublicKeys = append([]string(nil), in.Spec.Policy.PlatformImageTrust.VendorPublicKeys...)
	out.Spec.Policy.PlatformImageTrust.AllowedImages = append([]string(nil), in.Spec.Policy.PlatformImageTrust.AllowedImages...)
	out.Spec.Quotas = make(Quotas, len(in.Spec.Quotas))
	for k, v := range in.Spec.Quotas {
		out.Spec.Quotas[k] = v
	}
	out.Spec.Environments = append([]Environment(nil), in.Spec.Environments...)
	out.Spec.Tiers = make(map[string]TierSpec, len(in.Spec.Tiers))
	for k, v := range in.Spec.Tiers {
		n := v
		if v.ArgoCD != nil {
			a := *v.ArgoCD
			n.ArgoCD = &a
		}
		n.Cluster.NodeGroups = make(map[string]NodeGroup, len(v.Cluster.NodeGroups))
		for a, b := range v.Cluster.NodeGroups {
			n.Cluster.NodeGroups[a] = b
		}
		n.Services.AllowedKinds = append([]string(nil), v.Services.AllowedKinds...)
		out.Spec.Tiers[k] = n
	}
	out.Spec.Access = make(map[string][]string, len(in.Spec.Access))
	for k, v := range in.Spec.Access {
		out.Spec.Access[k] = append([]string(nil), v...)
	}
	out.Status.Conditions = append([]metav1.Condition(nil), in.Status.Conditions...)
	out.Status.Remediations = append([]Remediation(nil), in.Status.Remediations...)
	out.Status.ControlPlaneReadySince = make(map[string]metav1.Time, len(in.Status.ControlPlaneReadySince))
	for k, v := range in.Status.ControlPlaneReadySince {
		out.Status.ControlPlaneReadySince[k] = v
	}
}
func (in *ITSMSpec) DeepCopyInto(out *ITSMSpec) {
	*out = *in
	if in.Config != nil {
		out.Config = make(map[string]apiextensionsv1.JSON, len(in.Config))
		for k, v := range in.Config {
			out.Config[k] = apiextensionsv1.JSON{Raw: append([]byte(nil), v.Raw...)}
		}
	}
	out.Tiers = append([]string(nil), in.Tiers...)
}
func (in *ITSMSpec) DeepCopy() *ITSMSpec {
	if in == nil {
		return nil
	}
	out := new(ITSMSpec)
	in.DeepCopyInto(out)
	return out
}
func (in *Organization) DeepCopy() *Organization {
	if in == nil {
		return nil
	}
	out := new(Organization)
	in.DeepCopyInto(out)
	return out
}
func (in *Organization) DeepCopyObject() runtime.Object { return in.DeepCopy() }
func (in *OrganizationList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := new(OrganizationList)
	*out = *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]Organization, len(in.Items))
	for i := range in.Items {
		in.Items[i].DeepCopyInto(&out.Items[i])
	}
	return out
}
