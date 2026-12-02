package policy

import (
	api "github.com/tym83/aep/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
)

func TestOrganizationAICredentialsRequireCurrentReadiness(t *testing.T) {
	o := &api.Organization{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Spec: api.OrganizationSpec{AI: &api.AISpec{}}}
	if OrganizationAIReady(o) {
		t.Fatal("missing readiness admitted")
	}
	o.Status.Conditions = []metav1.Condition{{Type: "AIReady", Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	if OrganizationAIReady(o) {
		t.Fatal("stale readiness admitted")
	}
	o.Status.Conditions[0].ObservedGeneration = 2
	if !OrganizationAIReady(o) {
		t.Fatal("current readiness rejected")
	}
	o.Status.Conditions[0].Status = metav1.ConditionFalse
	if OrganizationAIReady(o) {
		t.Fatal("pending policy admitted")
	}
}
