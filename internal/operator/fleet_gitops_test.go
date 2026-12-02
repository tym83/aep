package operator

import (
	"context"
	"errors"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The operator honours a GitOps assignment only while the live admission
// policy admits exactly the identities its chart configured.
func TestFleetGitOpsIdentitiesMustMatchPolicy(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)
	writer := "system:serviceaccount:aep-gitops:aep-fleet-gitops"
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicy",
		"metadata": map[string]any{"name": change.GitOpsPolicyName, "generation": int64(1)},
		"spec": map[string]any{
			"failurePolicy":    "Fail",
			"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{"apiGroups": []any{"aep.aenix.io"}, "apiVersions": []any{"v1alpha1"}, "operations": []any{"CREATE", "UPDATE", "DELETE"}, "resources": []any{"externalclusters"}}}},
			"variables":        []any{map[string]any{"name": change.GitOpsWritersVariable, "expression": `["` + writer + `"]`}},
			"validations":      []any{map[string]any{"expression": "true"}},
		},
		"status": map[string]any{"observedGeneration": int64(1)},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicyBinding",
		"metadata": map[string]any{"name": change.GitOpsPolicyName},
		"spec":     map[string]any{"policyName": change.GitOpsPolicyName, "validationActions": []any{"Deny"}},
	}}
	o := &api.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: api.OrganizationSpec{Environments: []api.Environment{{Name: "prod", Tier: "prod", DataPlane: api.EnvironmentDataPlane{External: "aws-east"}}}}}
	ec := &api.ExternalCluster{ObjectMeta: metav1.ObjectMeta{Name: "aws-east", Namespace: "tenant-acme"}, Spec: api.ExternalClusterSpec{Source: api.ExternalClusterSourceGitOps, Organization: "acme", Environment: "prod", Tier: "prod", TrustLevel: "standard", Provider: "aws", Distro: "eks", GatewayHost: "edge.example.org", ClusterProfileRef: api.ClusterProfileReference{APIVersion: "multicluster.x-k8s.io/v1alpha1", Namespace: "aep-acme", Name: "aws-east"}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, binding, o).Build()
	for _, tc := range []struct {
		name       string
		identities []string
		ok         bool
	}{
		{"matching", []string{writer}, true},
		{"matching with duplicates", []string{writer, writer}, true},
		{"disabled in the operator", nil, false},
		{"policy admits fewer", []string{writer, "system:serviceaccount:b:c"}, false},
		{"policy admits another", []string{"system:serviceaccount:b:c"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &FleetReconciler{Reconciler: &Reconciler{Client: c}, GitOpsIdentities: tc.identities}
			err := f.verifyAssignment(context.Background(), ec)
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var mismatch *change.ApprovalMismatchError
			if !errors.As(err, &mismatch) {
				t.Fatalf("want approval mismatch, got %v", err)
			}
		})
	}
}
