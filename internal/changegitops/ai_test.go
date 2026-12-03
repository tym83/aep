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
	exported := doc + "  approvedBy: forged\n  changeRequest: old/request\n  reason: old approval\n  expiresAt: '2099-01-01T00:00:00Z'\n"
	imported, _, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/model.yaml", Head: []byte(exported), Merged: []byte(exported)}})
	if err != nil || len(imported) != 1 {
		t.Fatalf("export: %v %v", imported, err)
	}
	desired, _ := change.DesiredMap(imported[0].Spec)
	if desired["approvedBy"] != nil || desired["changeRequest"] != nil || desired["reason"] != nil || desired["expiresAt"] != "2099-01-01T00:00:00Z" || imported[0].Spec.Requester != "" {
		t.Fatal("exported identity became authority or expiry was dropped")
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

func TestAIKeyGitOpsRevocationAndRotation(t *testing.T) {
	for _, operation := range []string{"apikey-revoke", "credential-rotate"} {
		doc := strings.Replace(aiKeyDeclaration, "annotations: {ai.aenix.io/managed-by: gitops}", "annotations: {ai.aenix.io/managed-by: gitops, aep.aenix.io/operation: "+operation+", aep.aenix.io/target-uid: key-uid}", 1)
		planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(doc), Merged: []byte(doc)}})
		if err != nil || len(planned) != 1 || len(skipped) != 0 || planned[0].Spec.Operation != api.ChangeOperation(operation) {
			t.Fatalf("%v %v %v", planned, skipped, err)
		}
		desired, _ := change.DesiredMap(planned[0].Spec)
		if len(desired) != 1 || desired["uid"] != "key-uid" {
			t.Fatal(desired)
		}
		spec := planned[0].Spec
		spec.Requester = "developer"
		spec.Justification = "Reviewed key lifecycle"
		if err := change.ValidateSpec(spec, testNow); err != nil {
			t.Fatal(err)
		}
	}
}

func TestModelRetirementGitOps(t *testing.T) {
	doc := `apiVersion: ai.aenix.io/v1alpha1
kind: Model
metadata:
  name: retiring-model
  namespace: tenant-acme-prod
  annotations:
    ai.aenix.io/managed-by: gitops
    aep.aenix.io/operation: model-retire
    aep.aenix.io/target-uid: model-uid
    aep.aenix.io/migrations: '{}'
spec:
  source: {s3: {url: 's3://models/retiring'}}
  format: safetensors
`
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/model.yaml", Head: []byte(doc), Merged: []byte(doc)}})
	if err != nil || len(planned) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	spec := planned[0].Spec
	spec.Requester = "developer"
	spec.Justification = "Retire reviewed model"
	if spec.Operation != api.OperationModelRetire || spec.Target.Name != "retiring-model" {
		t.Fatal(spec)
	}
	if err := change.ValidateSpec(spec, testNow); err != nil {
		t.Fatal(err)
	}
	desired, _ := change.DesiredMap(spec)
	if desired["uid"] != "model-uid" || desired["modelSpec"] == nil {
		t.Fatal(desired)
	}
	for _, bad := range []string{
		strings.ReplaceAll(doc, "model-retire", "model-approve"),
		strings.ReplaceAll(doc, "target-uid: model-uid", "target-uid: ''"),
		strings.ReplaceAll(doc, "migrations: '{}'", "migrations: null"),
	} {
		p, s, e := Plan(testOrg(), []FileVersions{{Path: "production/ai/model.yaml", Head: []byte(bad), Merged: []byte(bad)}})
		if e == nil && (len(p) != 0 || len(s) != 1) {
			t.Fatal("invalid retirement intent accepted")
		}
	}
	changed := strings.ReplaceAll(doc, "s3://models/retiring", "s3://models/other")
	p, s, e := Plan(testOrg(), []FileVersions{{Path: "production/ai/model.yaml", Head: []byte(doc), Merged: []byte(changed)}})
	if e != nil || len(p) != 0 || len(s) != 1 {
		t.Fatal("unreviewed model accepted")
	}
}

func TestUsagePolicyGitOpsBudget(t *testing.T) {
	doc := `apiVersion: ai.aenix.io/v1alpha1
kind: UsagePolicy
metadata:
  name: default
  namespace: tenant-acme-prod
  annotations: {ai.aenix.io/managed-by: gitops}
spec:
  currency: USD
  prepaid: false
  budget: {amount: '12.50', period: month}
  thresholds: [{name: monthly-budget, budgetPercent: 100, action: block-new}]
`
	p, s, e := Plan(testOrg(), []FileVersions{{Path: "production/ai/budget.yaml", Head: []byte(doc), Merged: []byte(doc)}})
	if e != nil || len(p) != 1 || len(s) != 0 {
		t.Fatalf("%v %v %v", p, s, e)
	}
	spec := p[0].Spec
	spec.Requester = "developer"
	spec.Justification = "Reviewed monthly budget"
	if spec.Operation != api.OperationAIBudgetChange || spec.Target.Name != "acme" {
		t.Fatal(spec)
	}
	if err := change.ValidateSpec(spec, testNow); err != nil {
		t.Fatal(err)
	}
	d, _ := change.DesiredMap(spec)
	if d["tokensMonthly"] != "12.50" || d["usagePolicySpec"] == nil {
		t.Fatal(d)
	}
}

func TestAIGitOpsKeyExpiry(t *testing.T) {
	document := aiKeyDeclaration + "  expiresAt: \"2099-01-01T00:00:00Z\"\n"
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(document), Merged: []byte(document)}})
	if err != nil || len(skipped) != 0 || len(planned) != 1 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	desired, err := change.DesiredMap(planned[0].Spec)
	if err != nil || desired["expiresAt"] != "2099-01-01T00:00:00Z" {
		t.Fatalf("expiry lost: %v %v", desired, err)
	}
	merged := strings.ReplaceAll(document, "2099-01-01", "2100-01-01")
	planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(document), Merged: []byte(merged)}})
	if err != nil || len(planned) != 0 || len(skipped) != 1 {
		t.Fatalf("expiry change bypassed review: %v %v %v", planned, skipped, err)
	}
}

func TestAIGitOpsKeyRestrictions(t *testing.T) {
	document := aiKeyDeclaration + "  limits: {requestsPerMinute: 60, tokensPerMinute: 9223372036854775807, maxConcurrency: 2}\n  allowedCIDRs: [192.0.2.0/24, '2001:db8::/32']\n"
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(document), Merged: []byte(document)}})
	if err != nil || len(planned) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	if !strings.Contains(string(planned[0].Spec.Desired.Raw), "9223372036854775807") || !strings.Contains(string(planned[0].Spec.Desired.Raw), "2001:db8::/32") {
		t.Fatal("restrictions lost", string(planned[0].Spec.Desired.Raw))
	}
	spec := planned[0].Spec
	spec.Requester = "developer"
	spec.Justification = "Reviewed restriction declaration"
	if err := change.ValidateSpec(spec, testNow); err != nil {
		t.Fatal(err)
	}
	merged := strings.ReplaceAll(document, "192.0.2.0/24", "0.0.0.0/0")
	planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(document), Merged: []byte(merged)}})
	if err != nil || len(planned) != 0 || len(skipped) != 1 {
		t.Fatalf("restriction change bypassed review: %v %v %v", planned, skipped, err)
	}
}

func TestAIGitOpsExternalKey(t *testing.T) {
	document := strings.ReplaceAll(aiKeyDeclaration, "secretTarget: {cluster: workload, namespace: dp-shop, name: llm-conn, key: api_key}", "externalSecretRef: {name: vault-key, key: OPENAI_API_KEY}")
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(document), Merged: []byte(document)}})
	if err != nil || len(planned) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	s := planned[0].Spec
	s.Requester = "developer"
	s.Justification = "reviewed external key"
	if err := change.ValidateSpec(s, testNow); err != nil {
		t.Fatal(err)
	}
	d, _ := change.DesiredMap(s)
	if d["secretName"] != nil || d["secretNamespace"] != nil || d["externalSecretRef"].(map[string]any)["name"] != "vault-key" {
		t.Fatal(d)
	}
	both := aiKeyDeclaration + "  externalSecretRef: {name: vault-key, key: OPENAI_API_KEY}\n"
	planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(both), Merged: []byte(both)}})
	if err != nil || len(planned) != 0 || len(skipped) != 1 {
		t.Fatalf("accepted two sources: %v %v %v", planned, skipped, err)
	}
	merged := strings.ReplaceAll(document, "vault-key", "another-key")
	planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/key.yaml", Head: []byte(document), Merged: []byte(merged)}})
	if err != nil || len(planned) != 0 || len(skipped) != 1 {
		t.Fatalf("changed reviewed source: %v %v %v", planned, skipped, err)
	}
}

func TestAIGitOpsGuardrails(t *testing.T) {
	document := `apiVersion: ai.aenix.io/v1alpha1
kind: AIGuardrails
metadata:
  name: bank
  namespace: tenant-acme-prod
  annotations: {ai.aenix.io/managed-by: gitops}
spec:
  model: chat
  tier: prod
  aiSystem: payments
  pii: {IBAN: mask}
  injection: block
  timeoutMillis: 1000
  streamMillis: 5000
`
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/guardrails.yaml", Head: []byte(document), Merged: []byte(document)}})
	if err != nil || len(planned) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	s := planned[0].Spec
	s.Requester = "developer"
	s.Justification = "reviewed filtering policy"
	if s.Operation != api.OperationGuardrailChange {
		t.Fatal(s.Operation)
	}
	if err := change.ValidateSpec(s, testNow); err != nil {
		t.Fatal(err)
	}
	merged := strings.ReplaceAll(document, "injection: block", "injection: allow")
	planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/guardrails.yaml", Head: []byte(document), Merged: []byte(merged)}})
	if err != nil || len(planned) != 0 || len(skipped) != 1 {
		t.Fatalf("policy bypassed review: %v %v %v", planned, skipped, err)
	}
}

func TestAIGitOpsContentAccess(t *testing.T) {
	document := `apiVersion: ai.aenix.io/v1alpha1
kind: AISystem
metadata:
  name: payments
  namespace: tenant-acme-prod
  annotations:
    ai.aenix.io/managed-by: gitops
    aep.aenix.io/operation: content-log-access
    aep.aenix.io/target-uid: system-uid
    aep.aenix.io/access-start: "2099-01-01T00:00:00Z"
    aep.aenix.io/access-end: "2099-01-01T01:00:00Z"
spec:
  contentLogging: encrypted-full
`
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/access.yaml", Head: []byte(document), Merged: []byte(document)}})
	if err != nil || len(planned) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	s := planned[0].Spec
	s.Requester = "developer"
	s.Justification = "incident review"
	if s.Operation != api.OperationContentLogAccess || s.Window == nil || s.Window.End.Sub(s.Window.Start.Time).Hours() != 1 {
		t.Fatal(s)
	}
	if err := change.ValidateSpec(s, testNow); err != nil {
		t.Fatal(err)
	}
	for _, merged := range []string{strings.ReplaceAll(document, "01:00:00", "02:00:00"), strings.ReplaceAll(document, "system-uid", "other-uid")} {
		planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/access.yaml", Head: []byte(document), Merged: []byte(merged)}})
		if err != nil || len(planned) != 0 || len(skipped) != 1 {
			t.Fatalf("grant bypassed review: %v %v %v", planned, skipped, err)
		}
	}
}

func TestAIGitOpsInitialModel(t *testing.T) {
	document := `apiVersion: ai.aenix.io/v1alpha1
kind: Model
metadata:
  name: production-model
  namespace: tenant-acme-prod
  annotations:
    ai.aenix.io/managed-by: gitops
    aep.aenix.io/operation: model-approve
    aep.aenix.io/source-model: candidate
    aep.aenix.io/digest: sha256:` + strings.Repeat("a", 64) + `
spec:
  source: {huggingFace: {repo: team/model, revision: "` + strings.Repeat("b", 40) + `"}}
  type: model
  format: safetensors
  task: text-generation
`
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/model.yaml", Head: []byte(document), Merged: []byte(document)}})
	if err != nil || len(planned) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	s := planned[0].Spec
	s.Requester = "developer"
	s.Justification = "reviewed initial model"
	if s.Operation != api.OperationModelApprove {
		t.Fatal(s.Operation)
	}
	if err := change.ValidateSpec(s, testNow); err != nil {
		t.Fatal(err)
	}
	d, _ := change.DesiredMap(s)
	if d["sourceModel"] != "candidate" || d["modelSpec"] == nil {
		t.Fatal("lost source preconditions")
	}
	merged := strings.ReplaceAll(document, "team/model", "other/model")
	planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/model.yaml", Head: []byte(document), Merged: []byte(merged)}})
	if err != nil || len(planned) != 0 || len(skipped) != 1 {
		t.Fatalf("source changed after review: %v %v %v", planned, skipped, err)
	}
}

func TestAIGitOpsInitialEndpoint(t *testing.T) {
	document := `apiVersion: ai.aenix.io/v1alpha1
kind: InferenceEndpoint
metadata:
  name: chat
  namespace: tenant-acme-prod
  annotations:
    ai.aenix.io/managed-by: gitops
    aep.aenix.io/operation: model-promote
    aep.aenix.io/initial: "true"
    aep.aenix.io/revision: first
    aep.aenix.io/evaluation: quality
    aep.aenix.io/safetyEvaluation: safety
spec:
  revisions:
    - name: first
      model: {kind: Model, name: model}
      digest: sha256:` + strings.Repeat("a", 64) + `
      weight: 100
`
	planned, skipped, err := Plan(testOrg(), []FileVersions{{Path: "production/ai/endpoint.yaml", Head: []byte(document), Merged: []byte(document)}})
	if err != nil || len(planned) != 1 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", planned, skipped, err)
	}
	s := planned[0].Spec
	s.Requester = "developer"
	s.Justification = "first deployment"
	if err := change.ValidateSpec(s, testNow); err != nil {
		t.Fatal(err)
	}
	d, _ := change.DesiredMap(s)
	if d["initial"] != true || d["baselineEvaluation"] != nil {
		t.Fatal(d)
	}
	merged := strings.ReplaceAll(document, "weight: 100", "weight: 10")
	planned, skipped, err = Plan(testOrg(), []FileVersions{{Path: "production/ai/endpoint.yaml", Head: []byte(document), Merged: []byte(merged)}})
	if err != nil || len(planned) != 0 || len(skipped) != 1 {
		t.Fatalf("changed initial weights bypassed review: %v %v %v", planned, skipped, err)
	}
}
