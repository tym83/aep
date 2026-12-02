package change

import (
	"context"
	"errors"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// GitOpsAdmission returns a type-checked policy and binding like the operator chart renders.
func gitOpsAdmission(writers string) (*unstructured.Unstructured, *unstructured.Unstructured) {
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicy",
		"metadata": map[string]any{"name": GitOpsPolicyName, "generation": int64(1)},
		"spec": map[string]any{
			"failurePolicy":    "Fail",
			"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{"apiGroups": []any{"aep.aenix.io"}, "apiVersions": []any{"v1alpha1"}, "operations": []any{"CREATE", "UPDATE", "DELETE"}, "resources": []any{"externalclusters"}}}},
			"variables":        []any{map[string]any{"name": "writers", "expression": writers}},
			"validations":      []any{map[string]any{"expression": "true"}},
		},
		"status": map[string]any{"observedGeneration": int64(1)},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicyBinding",
		"metadata": map[string]any{"name": GitOpsPolicyName},
		"spec":     map[string]any{"policyName": GitOpsPolicyName, "validationActions": []any{"Deny"}, "matchResources": map[string]any{"namespaceSelector": map[string]any{}, "objectSelector": map[string]any{}, "matchPolicy": "Equivalent"}},
	}}
	return policy, binding
}

func gitOpsCluster() *api.ExternalCluster {
	return &api.ExternalCluster{ObjectMeta: metav1.ObjectMeta{Name: "aws-east", Namespace: "tenant-acme"}, Spec: api.ExternalClusterSpec{Source: api.ExternalClusterSourceGitOps, Organization: "acme", Environment: "prod", Tier: "prod", TrustLevel: "regulated", Provider: "aws", Distro: "eks", GatewayHost: "edge.example.org", ClusterProfileRef: api.ClusterProfileReference{APIVersion: "multicluster.x-k8s.io/v1alpha1", Namespace: "aep-acme", Name: "aws-east"}}}
}

func TestVerifyGitOpsAssignment(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)
	o := &api.Organization{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: api.OrganizationSpec{Environments: []api.Environment{{Name: "prod", Tier: "prod", DataPlane: api.EnvironmentDataPlane{External: "aws-east"}}}}}
	build := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, o)...).Build()
	}
	mismatch := func(t *testing.T, e error) {
		t.Helper()
		var m *ApprovalMismatchError
		if !errors.As(e, &m) {
			t.Fatalf("want approval mismatch, got %v", e)
		}
	}
	policy, binding := gitOpsAdmission(`["system:serviceaccount:aep-gitops:aep-fleet-gitops"]`)
	if e := VerifyExternalApproval(ctx, build(policy, binding), gitOpsCluster()); e != nil {
		t.Fatal(e)
	}
	writers, e := GitOpsWriters(ctx, build(policy, binding))
	if e != nil || len(writers) != 1 || writers[0] != "system:serviceaccount:aep-gitops:aep-fleet-gitops" {
		t.Fatalf("%v %v", writers, e)
	}
	// Without an enforced policy a GitOps marker is only a claim.
	mismatch(t, VerifyExternalApproval(ctx, build(), gitOpsCluster()))
	mismatch(t, VerifyExternalApproval(ctx, build(policy), gitOpsCluster()))
	for name, mutate := range map[string]func(p, b *unstructured.Unstructured){
		"fail open": func(p, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(p.Object, "Ignore", "spec", "failurePolicy")
		},
		"not type-checked": func(p, _ *unstructured.Unstructured) { p.SetGeneration(2) },
		"type warnings": func(p, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(p.Object, []any{map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "x"}}, "status", "typeChecking", "expressionWarnings")
		},
		"no writers": func(p, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(p.Object, []any{}, "spec", "variables")
		},
		"empty writers": func(p, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(p.Object, []any{map[string]any{"name": "writers", "expression": "[]"}}, "spec", "variables")
		},
		"computed writers": func(p, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(p.Object, []any{map[string]any{"name": "writers", "expression": "params.writers"}}, "spec", "variables")
		},
		"narrow scope": func(p, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(p.Object, map[string]any{"matchLabels": map[string]any{"a": "b"}}, "spec", "matchConstraints", "objectSelector")
		},
		"no deletes": func(p, _ *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(p.Object, []any{map[string]any{"apiGroups": []any{"aep.aenix.io"}, "operations": []any{"CREATE", "UPDATE"}, "resources": []any{"externalclusters"}}}, "spec", "matchConstraints", "resourceRules")
		},
		"audit only": func(_, b *unstructured.Unstructured) {
			_ = unstructured.SetNestedStringSlice(b.Object, []string{"Audit"}, "spec", "validationActions")
		},
		"narrow binding": func(_, b *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(b.Object, map[string]any{"matchLabels": map[string]any{"a": "b"}}, "spec", "matchResources", "namespaceSelector")
		},
		"foreign binding": func(_, b *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(b.Object, "other", "spec", "policyName")
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, b := gitOpsAdmission(`["system:serviceaccount:aep-gitops:aep-fleet-gitops"]`)
			mutate(p, b)
			mismatch(t, VerifyExternalApproval(ctx, build(p, b), gitOpsCluster()))
		})
	}
	// The assignment itself must have the shape an approved change would produce.
	for name, mutate := range map[string]func(ec *api.ExternalCluster){
		"foreign namespace": func(ec *api.ExternalCluster) { ec.Namespace = "tenant-other" },
		"change reference":  func(ec *api.ExternalCluster) { ec.Spec.ChangeRequestRef = "attach" },
		"unknown source":    func(ec *api.ExternalCluster) { ec.Spec.Source = "Manual" },
		"profile namespace": func(ec *api.ExternalCluster) { ec.Spec.ClusterProfileRef.Namespace = "aep-other" },
		"profile name":      func(ec *api.ExternalCluster) { ec.Spec.ClusterProfileRef.Name = "other" },
		"undeclared tier":   func(ec *api.ExternalCluster) { ec.Spec.Tier = "nonprod" },
		"undeclared env":    func(ec *api.ExternalCluster) { ec.Spec.Environment = "stage" },
		"untrusted prod":    func(ec *api.ExternalCluster) { ec.Spec.TrustLevel = "untrusted" },
	} {
		t.Run(name, func(t *testing.T) {
			ec := gitOpsCluster()
			mutate(ec)
			mismatch(t, VerifyExternalApproval(ctx, build(policy, binding), ec))
		})
	}
}
