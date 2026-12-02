package changegitops

import (
	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/change"
	"strings"
	"testing"
)

const aiKeyDeclaration = `apiVersion: ai.aenix.io/v1alpha1
kind: APIKey
metadata:
  name: inference-key
  namespace: tenant-acme-prod
  annotations: {ai.aenix.io/managed-by: gitops}
spec:
  owner: {kind: service, name: shop}
  project: shop
  component: web
  allowedModels: [model]
  budget: {amount: "10.00", period: month}
  secretTarget: {cluster: workload, namespace: dp-shop, name: llm-conn, key: api_key}
`

func TestAIGitOpsPlan(t *testing.T) {
	for _, tc := range []struct {
		name, head, merged, reason string
		op                         api.ChangeOperation
	}{
		{name: "issue", head: aiKeyDeclaration, op: api.OperationAPIKeyIssue},
		{name: "cross organization", head: strings.ReplaceAll(aiKeyDeclaration, "tenant-acme-prod", "tenant-other-prod"), reason: "namespace"},
		{name: "nonprod", head: strings.ReplaceAll(aiKeyDeclaration, "tenant-acme-prod", "tenant-acme-nonprod"), reason: "namespace"},
		{name: "head tampering", head: aiKeyDeclaration, merged: strings.ReplaceAll(aiKeyDeclaration, "10.00", "100.00"), reason: "reviewed head"},
		{name: "foreign target", head: strings.ReplaceAll(aiKeyDeclaration, "cluster: workload", "cluster: management"), reason: "workload"},
		{name: "material input", head: aiKeyDeclaration + "  material: secret\n", reason: "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged := tc.merged
			if merged == "" {
				merged = tc.head
			}
			planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(tc.head), Merged: []byte(merged)}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason != "" {
				if len(planned) != 0 || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, tc.reason) {
					t.Fatalf("planned=%v skipped=%v", planned, skipped)
				}
				return
			}
			if len(planned) != 1 || len(skipped) != 0 || planned[0].Spec.Operation != tc.op {
				t.Fatalf("%v %v", planned, skipped)
			}
			s := planned[0].Spec
			s.Requester = "developer"
			s.Justification = "Reviewed production declaration"
			if err := change.ValidateSpec(s, testNow); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAIGitOpsRejectsUntrustedDeclarations(t *testing.T) {
	for _, doc := range []string{
		strings.ReplaceAll(aiKeyDeclaration, "managed-by: gitops", "managed-by: api"),
		aiKeyDeclaration + "status: {keyID: forged}\n",
		strings.ReplaceAll(aiKeyDeclaration, "kind: APIKey", "kind: Secret"),
	} {
		if _, err := Parse("production/ai/key.yaml", []byte(doc)); err == nil {
			t.Fatal("untrusted document accepted")
		}
	}
	if _, err := Parse("production/key.yaml", []byte(aiKeyDeclaration)); err == nil {
		t.Fatal("AI outside production/ai accepted")
	}
	doc := `apiVersion: ai.aenix.io/v1alpha1
kind: ModelApproval
metadata:
  name: reviewed-model
  namespace: tenant-acme-prod
  annotations: {ai.aenix.io/managed-by: gitops}
spec:
  model: {kind: Model, name: model}
  digest: sha256:` + strings.Repeat("a", 64) + "\n  trustRemoteCode: false\n"
	p, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/model.yaml", Head: []byte(doc), Merged: []byte(doc)}})
	if err != nil || len(p) != 1 || len(skipped) != 0 || p[0].Spec.Operation != api.OperationModelApprove || p[0].Spec.Target.Name != "model" {
		t.Fatalf("%v %v %v", p, skipped, err)
	}
	if _, err := Parse("production/ai/model.yaml", []byte(doc+"  approvedBy: forged\n")); err == nil {
		t.Fatal("forged approval accepted")
	}
	p, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Base: []byte(aiKeyDeclaration)}})
	if err != nil || len(p) != 0 || len(skipped) != 1 {
		t.Fatal("deletion must not revoke a production key")
	}
}

func TestAIEndpointGitOps(t *testing.T) {
	doc := `apiVersion: ai.aenix.io/v1alpha1
kind: InferenceEndpoint
metadata:
  name: endpoint
  namespace: tenant-acme-prod
  annotations:
    ai.aenix.io/managed-by: gitops
    aep.aenix.io/operation: model-promote
    aep.aenix.io/revision: candidate
    aep.aenix.io/evaluation: candidate-eval
    aep.aenix.io/safetyEvaluation: safety-eval
    aep.aenix.io/baselineEvaluation: baseline-eval
spec:
  revisions:
    - name: candidate
      model: {kind: Model, name: model}
      digest: sha256:` + strings.Repeat("a", 64) + `
      weight: 10
    - name: stable
      model: {kind: Model, name: model}
      digest: sha256:` + strings.Repeat("b", 64) + `
      weight: 90
`
	p, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/endpoint.yaml", Head: []byte(doc), Merged: []byte(doc)}})
	if err != nil || len(p) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", p, skipped, err)
	}
	s := p[0].Spec
	s.Requester = "developer"
	s.Justification = "Reviewed canary"
	if err := change.ValidateSpec(s, testNow); err != nil {
		t.Fatal(err)
	}
	d, err := change.DesiredMap(s)
	if err != nil {
		t.Fatal(err)
	}
	if d["evaluation"] != "candidate-eval" || d["weight"] != float64(10) || d["endpointSpec"] == nil {
		t.Fatal(d)
	}
	altered := strings.ReplaceAll(doc, "weight: 10", "weight: 20")
	p, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/endpoint.yaml", Head: []byte(doc), Merged: []byte(altered)}})
	if err != nil || len(p) != 0 || len(skipped) != 1 {
		t.Fatal("unreviewed weights accepted")
	}
}
