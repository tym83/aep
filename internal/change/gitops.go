package change

import (
	"context"
	"encoding/json"
	"slices"

	api "github.com/tym83/aep/api/v1alpha1"
	errors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GitOpsPolicyName names the ValidatingAdmissionPolicy and its binding, rendered
// by the operator chart, that admit GitOps-sourced ExternalClusters only from
// the configured GitOps identities.
const GitOpsPolicyName = "aep-externalcluster-gitops"

// GitOpsWritersVariable is the policy variable listing the admitted identities.
const GitOpsWritersVariable = "writers"

// GitOpsWriters returns the identities the live GitOps admission policy admits.
// A Git-driven assignment carries no approval evidence in the cluster: its
// authority is that only these identities, applying reviewed commits, can
// write it. A missing, unready or narrowed policy is an approval mismatch.
func GitOpsWriters(ctx context.Context, c client.Reader) ([]string, error) {
	policy, e := getAdmission(ctx, c, "ValidatingAdmissionPolicy")
	if e != nil {
		return nil, e
	}
	if p, _, _ := unstructured.NestedString(policy.Object, "spec", "failurePolicy"); p != "Fail" {
		return nil, approvalMismatch("GitOps admission policy must fail closed")
	}
	if observed, _, _ := unstructured.NestedInt64(policy.Object, "status", "observedGeneration"); observed < policy.GetGeneration() {
		return nil, approvalMismatch("GitOps admission policy is not type-checked yet")
	}
	if warnings, _, _ := unstructured.NestedSlice(policy.Object, "status", "typeChecking", "expressionWarnings"); len(warnings) > 0 {
		return nil, approvalMismatch("GitOps admission policy has type-checking warnings")
	}
	constraints, _, _ := unstructured.NestedMap(policy.Object, "spec", "matchConstraints")
	if !coversExternalClusters(constraints) {
		return nil, approvalMismatch("GitOps admission policy does not cover ExternalCluster writes")
	}
	var writers []string
	variables, _, _ := unstructured.NestedSlice(policy.Object, "spec", "variables")
	for _, raw := range variables {
		v, _ := raw.(map[string]any)
		if v["name"] != GitOpsWritersVariable {
			continue
		}
		expression, _ := v["expression"].(string)
		if json.Unmarshal([]byte(expression), &writers) != nil {
			return nil, approvalMismatch("GitOps admission policy writers are not a literal list")
		}
	}
	if len(writers) == 0 {
		return nil, approvalMismatch("GitOps admission policy admits no writers")
	}
	binding, e := getAdmission(ctx, c, "ValidatingAdmissionPolicyBinding")
	if e != nil {
		return nil, e
	}
	name, _, _ := unstructured.NestedString(binding.Object, "spec", "policyName")
	actions, _, _ := unstructured.NestedStringSlice(binding.Object, "spec", "validationActions")
	if name != GitOpsPolicyName || !slices.Contains(actions, "Deny") {
		return nil, approvalMismatch("GitOps admission binding must deny with %s", GitOpsPolicyName)
	}
	resources, _, _ := unstructured.NestedMap(binding.Object, "spec", "matchResources")
	if !unrestricted(resources) {
		return nil, approvalMismatch("GitOps admission binding must not narrow its scope")
	}
	slices.Sort(writers)
	return slices.Compact(writers), nil
}

func getAdmission(ctx context.Context, c client.Reader, kind string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("admissionregistration.k8s.io/v1")
	u.SetKind(kind)
	e := c.Get(ctx, client.ObjectKey{Name: GitOpsPolicyName}, u)
	if errors.IsNotFound(e) {
		return nil, approvalMismatch("GitOps admission %s %s is not installed", kind, GitOpsPolicyName)
	}
	return u, e
}

// coversExternalClusters requires one rule matching creates and updates of
// every ExternalCluster, without selectors that could exempt some of them.
func coversExternalClusters(constraints map[string]any) bool {
	if !unrestricted(map[string]any{"namespaceSelector": constraints["namespaceSelector"], "objectSelector": constraints["objectSelector"], "excludeResourceRules": constraints["excludeResourceRules"]}) {
		return false
	}
	rules, _ := constraints["resourceRules"].([]any)
	for _, raw := range rules {
		r, _ := raw.(map[string]any)
		if names, _ := r["resourceNames"].([]any); len(names) > 0 {
			continue
		}
		if has(r["apiGroups"], "aep.aenix.io") && has(r["resources"], "externalclusters") && has(r["operations"], "CREATE") && has(r["operations"], "UPDATE") && has(r["operations"], "DELETE") {
			return true
		}
	}
	return false
}

func unrestricted(m map[string]any) bool {
	for _, key := range []string{"namespaceSelector", "objectSelector"} {
		selector, _ := m[key].(map[string]any)
		labels, _ := selector["matchLabels"].(map[string]any)
		if len(labels) > 0 || len(asSlice(selector["matchExpressions"])) > 0 {
			return false
		}
	}
	return len(asSlice(m["resourceRules"])) == 0 && len(asSlice(m["excludeResourceRules"])) == 0
}

func asSlice(v any) []any { s, _ := v.([]any); return s }

func has(list any, want string) bool {
	for _, v := range asSlice(list) {
		if v == want || v == "*" {
			return true
		}
	}
	return false
}

// verifyGitOpsAssignment applies the shape an approved cluster-attach change
// would produce, so a Git-driven assignment cannot claim more than one could.
func verifyGitOpsAssignment(ctx context.Context, c client.Reader, ec *api.ExternalCluster) error {
	if _, e := GitOpsWriters(ctx, c); e != nil {
		return e
	}
	s := ec.Spec
	if s.ChangeRequestRef != "" {
		return approvalMismatch("GitOps assignment must not reference a change")
	}
	if len(ec.Name) > 40 {
		return approvalMismatch("cluster name must contain 1..40 characters")
	}
	if s.Tier == "prod" && s.TrustLevel == "untrusted" {
		return approvalMismatch("untrusted clusters cannot host prod")
	}
	if s.ClusterProfileRef.Namespace != "aep-"+s.Organization || s.ClusterProfileRef.Name != ec.Name {
		return approvalMismatch("cluster profile must be aep-%s/%s", s.Organization, ec.Name)
	}
	return ValidateFleetEnvironment(ctx, c, s, ec.Name)
}
