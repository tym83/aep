package charts

import (
	"context"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/tym83/aep/internal/change"
	"github.com/tym83/aep/internal/crdcheck"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

const (
	gitopsWriter = "system:serviceaccount:aep-gitops:aep-fleet-gitops"
	changeCtl    = "system:serviceaccount:aep-system:aep-change-controller"
	operatorSA   = "system:serviceaccount:default:aep-operator" // helm template renders into default
)

func gitopsValues(accounts ...string) []string {
	v := []string{"aepcpKubeconfigSecret=cp/access", "fleet.enabled=true", "fleet.gatewayURL=wss://gw.invalid", "fleet.chartsPVC=charts"}
	for i, a := range accounts {
		ns, name, _ := strings.Cut(a, "/")
		v = append(v, "fleet.gitops.serviceAccounts["+string(rune('0'+i))+"].namespace="+ns, "fleet.gitops.serviceAccounts["+string(rune('0'+i))+"].name="+name)
	}
	return v
}

func renderedObjects(t *testing.T, out string) []map[string]any {
	t.Helper()
	var objs []map[string]any
	for _, doc := range strings.Split(out, "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
			t.Fatal(err)
		}
		if m != nil {
			objs = append(objs, m)
		}
	}
	return objs
}

func find(objs []map[string]any, kind, name string) map[string]any {
	for _, o := range objs {
		if meta, _ := o["metadata"].(map[string]any); o["kind"] == kind && meta["name"] == name {
			return o
		}
	}
	return nil
}

// policyDecision evaluates the rendered policy as the API server does:
// matchConditions, then variables in order, then every validation.
func policyDecision(t *testing.T, policy map[string]any, user, op string, obj, old map[string]any) (matched, allowed bool) {
	t.Helper()
	env, err := cel.NewEnv(cel.Variable("request", cel.DynType), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType), cel.Variable("variables", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]any{}
	eval := func(expr string) any {
		ast, issues := env.Compile(expr)
		if issues != nil && issues.Err() != nil {
			t.Fatalf("%s: %v", expr, issues.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		var o, oo any
		if obj != nil {
			o = obj
		}
		if old != nil {
			oo = old
		}
		out, _, err := prg.Eval(map[string]any{"request": map[string]any{"operation": op, "userInfo": map[string]any{"username": user}}, "object": o, "oldObject": oo, "variables": vars})
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		return out.Value()
	}
	spec := policy["spec"].(map[string]any)
	conditions, _ := spec["matchConditions"].([]any)
	for _, c := range conditions {
		if eval(c.(map[string]any)["expression"].(string)) != true {
			return false, true
		}
	}
	for _, v := range spec["variables"].([]any) {
		m := v.(map[string]any)
		vars[m["name"].(string)] = eval(m["expression"].(string))
	}
	for _, v := range spec["validations"].([]any) {
		if eval(v.(map[string]any)["expression"].(string)) != true {
			return true, false
		}
	}
	return true, true
}

func cluster(source string) map[string]any {
	spec := map[string]any{"organization": "acme"}
	if source != "" {
		spec["source"] = source
	} else {
		spec["changeRequestRef"] = "attach"
	}
	return map[string]any{"metadata": map[string]any{"name": "aws-east"}, "spec": spec}
}

func TestGitOpsExternalClusterAdmission(t *testing.T) {
	out, err := render(t, "aep-operator", gitopsValues("aep-gitops/aep-fleet-gitops")...)
	if err != nil {
		t.Fatal(out, err)
	}
	objs := renderedObjects(t, out)
	policy := find(objs, "ValidatingAdmissionPolicy", change.GitOpsPolicyName)
	binding := find(objs, "ValidatingAdmissionPolicyBinding", change.GitOpsPolicyName)
	crb := find(objs, "ClusterRoleBinding", "aep-fleet-gitops")
	if policy == nil || binding == nil || crb == nil {
		t.Fatal("GitOps admission, binding or RBAC not rendered")
	}
	if !strings.Contains(out, `"--fleet-gitops-identities=`+gitopsWriter+`"`) {
		t.Fatal("operator flag does not list the GitOps identity")
	}
	gitops, changed := cluster("GitOps"), cluster("")
	for _, tc := range []struct {
		name, user, op string
		obj, old       map[string]any
		allowed        bool
	}{
		{"writer creates GitOps assignment", gitopsWriter, "CREATE", gitops, nil, true},
		{"writer updates GitOps assignment", gitopsWriter, "UPDATE", gitops, gitops, true},
		{"writer prunes GitOps assignment", gitopsWriter, "DELETE", nil, gitops, true},
		{"writer cannot create a change-backed assignment", gitopsWriter, "CREATE", changed, nil, false},
		{"writer cannot delete a change-backed assignment", gitopsWriter, "DELETE", nil, changed, false},
		{"conversion of a change-backed assignment is left to the CRD", gitopsWriter, "UPDATE", gitops, changed, true}, // the CRD keeps source immutable
		{"change controller creates its assignment", changeCtl, "CREATE", changed, nil, true},
		{"change controller cannot create a GitOps assignment", changeCtl, "CREATE", gitops, nil, false},
		{"change controller detaches a GitOps assignment", changeCtl, "DELETE", nil, gitops, true},
		{"flux controller identity cannot write GitOps assignments", "system:serviceaccount:cozy-fluxcd:kustomize-controller", "UPDATE", gitops, gitops, false},
		{"admin cannot forge a GitOps assignment", "kubernetes-admin", "CREATE", gitops, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, allowed := policyDecision(t, policy, tc.user, tc.op, tc.obj, tc.old); allowed != tc.allowed {
				t.Fatalf("allowed = %v, want %v", allowed, tc.allowed)
			}
		})
	}
	if matched, _ := policyDecision(t, policy, operatorSA, "UPDATE", gitops, gitops); matched {
		t.Fatal("operator finalizer updates are not exempt")
	}

	// The operator accepts the policy as rendered, once the API server has type-checked it.
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	policy["metadata"].(map[string]any)["generation"] = int64(1)
	policy["status"] = map[string]any{"observedGeneration": int64(1)}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&unstructured.Unstructured{Object: policy}, &unstructured.Unstructured{Object: binding}).Build()
	writers, err := change.GitOpsWriters(context.Background(), c)
	if err != nil || len(writers) != 1 || writers[0] != gitopsWriter {
		t.Fatalf("writers %v: %v", writers, err)
	}

	out, err = render(t, "aep-operator", gitopsValues()...)
	if err != nil {
		t.Fatal(out, err)
	}
	if strings.Contains(out, change.GitOpsPolicyName+"\nspec:") || !strings.Contains(out, `"--fleet-gitops-identities="`) {
		t.Fatal("GitOps admission rendered without service accounts")
	}
}

func TestExternalClusterSourceSchema(t *testing.T) {
	v, err := crdcheck.Load("aep-operator/crds/aep.aenix.io_externalclusters.yaml")
	if err != nil {
		t.Fatal(err)
	}
	obj := func(mutate func(spec map[string]any)) map[string]any {
		spec := map[string]any{"organization": "acme", "tier": "prod", "environment": "prod", "trustLevel": "standard", "provider": "aws", "distro": "eks", "gatewayHost": "edge.example.org", "clusterProfileRef": map[string]any{"apiVersion": "multicluster.x-k8s.io/v1alpha1", "namespace": "aep-acme", "name": "aws-east"}}
		mutate(spec)
		return map[string]any{"apiVersion": "aep.aenix.io/v1alpha1", "kind": "ExternalCluster", "metadata": map[string]any{"name": "aws-east", "namespace": "tenant-acme"}, "spec": spec}
	}
	viaChange := obj(func(s map[string]any) { s["changeRequestRef"] = "attach" })
	viaGit := obj(func(s map[string]any) { s["source"] = "GitOps" })
	for _, tc := range []struct {
		name     string
		obj, old map[string]any
		ok       bool
	}{
		{"change-backed", viaChange, nil, true},
		{"GitOps", viaGit, nil, true},
		{"neither", obj(func(map[string]any) {}), nil, false},
		{"both", obj(func(s map[string]any) { s["changeRequestRef"] = "attach"; s["source"] = "GitOps" }), nil, false},
		{"unknown source", obj(func(s map[string]any) { s["source"] = "Manual" }), nil, false},
		{"GitOps suspension", obj(func(s map[string]any) { s["source"] = "GitOps"; s["suspended"] = true }), viaGit, true},
		{"change-backed to GitOps", viaGit, viaChange, false},
		{"GitOps to change-backed", viaChange, viaGit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := v.Validate(tc.obj, tc.old); (err == nil) != tc.ok {
				t.Fatalf("valid = %v, want %v: %v", err == nil, tc.ok, err)
			}
		})
	}
}
