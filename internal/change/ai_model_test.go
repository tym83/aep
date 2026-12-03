package change

import (
	"context"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/policy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func modelApprovalRequest() *api.ChangeRequest {
	s := promoteSpec(api.ModelNormal, "")
	s.Operation = api.OperationModelApprove
	s.Target = api.ChangeTarget{Kind: "AI", Name: "model", Environment: "prod"}
	s.Desired = rawJSON(`{"digest":"sha256:` + strings.Repeat("a", 64) + `","trustRemoteCode":true}`)
	return &api.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "approve-model", Namespace: "tenant-acme", UID: "approval-uid"}, Spec: s}
}

func TestModelApprove(t *testing.T) {
	ctx := context.Background()
	cr := modelApprovalRequest()
	cr.Spec.Desired = rawJSON(`{"digest":"sha256:` + strings.Repeat("a", 64) + `","trustRemoteCode":true,"expiresAt":"2099-01-01T00:00:00Z"}`)
	model := aiObject(cr, "Model", "model")
	model.SetUID("model-uid")
	model.SetGeneration(1)
	model.Object["spec"] = map[string]any{"name": "model"}
	model.Object["status"] = map[string]any{"digest": "sha256:" + strings.Repeat("a", 64), "observedGeneration": int64(1)}
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(model).Build()
	h := modelApproveHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{cr.Spec.Requester, "system:serviceaccount:evil:bot", "service-account-bot"} {
		cr.Status.Approvals = []api.ChangeApproval{approval(user, []string{GroupApprover("acme")}, DecisionApprove, testNow)}
		if _, err := h.Apply(ctx, nil, cr); err == nil {
			t.Fatalf("ineligible approver %s accepted", user)
		}
	}
	cr.Status.Approvals = []api.ChangeApproval{approval("bob", []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	result, err := h.Apply(ctx, nil, cr)
	if err != nil || !result.Pending {
		t.Fatalf("%+v %v", result, err)
	}
	approved := aiObject(cr, "ModelApproval", "aep-approval-uid")
	if err := c.Get(ctx, client.ObjectKeyFromObject(approved), approved); err != nil {
		t.Fatal(err)
	}
	spec := approved.Object["spec"].(map[string]any)
	if spec["expiresAt"] != "2099-01-01T00:00:00Z" || spec["approvedBy"] != "bob" || spec["trustRemoteCode"] != true || approved.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" {
		t.Fatal(approved)
	}
	approved.Object["status"] = map[string]any{"valid": true}
	if err := c.Update(ctx, approved); err != nil {
		t.Fatal(err)
	}
	result, err = h.Apply(ctx, nil, cr)
	if err != nil || !result.Executed {
		t.Fatalf("%+v %v", result, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(model), model); err != nil {
		t.Fatal(err)
	}
	model.SetUID("replacement")
	if err := c.Update(ctx, model); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("recreated model accepted")
	}
}

func TestModelApproveValidation(t *testing.T) {
	cr := modelApprovalRequest()
	if err := ValidateSpec(cr.Spec, testNow); err != nil {
		t.Fatal(err)
	}
	if ok, _ := StandardEligible(cr.Spec, nil, policy.Default()); ok {
		t.Fatal("model approval must not be standard")
	}
	cr.Spec.Model = api.ModelEmergency
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("emergency bypass accepted")
	}
	cr.Spec.Model = api.ModelNormal
	cr.Spec.Desired = rawJSON(`{"digest":"not-a-digest"}`)
	if err := ValidateSpec(cr.Spec, testNow); err == nil {
		t.Fatal("unpinned digest accepted")
	}
}

func TestModelApprovalExpiryValidation(t *testing.T) {
	cr := modelApprovalRequest()
	d, _ := DesiredMap(cr.Spec)
	d["expiresAt"] = "2099-01-01T00:00:00Z"
	if err := requireModelApprove(cr.Spec, d, testNow); err != nil {
		t.Fatal(err)
	}
	for _, expiry := range []string{"yesterday", "2000-01-01T00:00:00Z"} {
		d["expiresAt"] = expiry
		if err := requireModelApprove(cr.Spec, d, testNow); err == nil {
			t.Fatal("expired or invalid approval admitted")
		}
	}
}
