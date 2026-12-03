package policy

import (
	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// OrganizationAIReady gates new credentials on enforcement of the current
// policy, including gateway restrictions, rather than on stored desired state.
func OrganizationAIReady(o *api.Organization) bool {
	condition := meta.FindStatusCondition(o.Status.Conditions, "AIReady")
	return o.Spec.AI != nil && condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == o.Generation
}
