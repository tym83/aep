package change

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func modelCreationRequest() *api.ChangeRequest {
	cr := modelApprovalRequest()
	cr.Spec.Desired = rawJSON(`{"digest":"sha256:` + strings.Repeat("a", 64) + `","sourceModel":"candidate","modelSpec":{"type":"model","format":"safetensors","task":"text-generation","source":{"huggingFace":{"repo":"team/model","revision":"` + strings.Repeat("b", 40) + `"}}},"trustRemoteCode":false}`)
	cr.Status.Approvals = []api.ChangeApproval{approval("approver", []string{GroupApprover("acme")}, DecisionApprove, testNow)}
	return cr
}
func creationSource(cr *api.ChangeRequest) *unstructured.Unstructured {
	d, _ := DesiredMap(cr.Spec)
	u := aiObject(cr, "Model", "candidate")
	u.SetNamespace("tenant-acme-nonprod")
	u.SetUID("source-uid")
	u.SetGeneration(1)
	u.Object["spec"] = d["modelSpec"]
	u.Object["status"] = map[string]any{"phase": "Ready", "digest": d["digest"], "observedGeneration": int64(1)}
	return u
}
func TestInitialModelCreation(t *testing.T) {
	ctx := context.Background()
	cr := modelCreationRequest()
	source := creationSource(cr)
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(source).Build()
	h := modelApproveHandler{c}
	var err error
	cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(cr.Status.Before) != 2 || cr.Status.Before[1].Exists {
		t.Fatal("wrong initial snapshot")
	}
	target := aiObject(cr, "Model", "model")
	if err = c.Get(ctx, client.ObjectKeyFromObject(target), target); err == nil {
		t.Fatal("created before approval")
	}
	decisions := cr.Status.Approvals
	cr.Status.Approvals = nil
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("created without approval")
	}
	cr.Status.Approvals = decisions
	for i := 0; i < 2; i++ {
		r, e := h.Apply(ctx, nil, cr)
		if e != nil || !r.Pending {
			t.Fatalf("%+v %v", r, e)
		}
	}
	if err = c.Get(ctx, client.ObjectKeyFromObject(target), target); err != nil {
		t.Fatal(err)
	}
	if target.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || target.GetAnnotations()["aep.aenix.io/change-uid"] != string(cr.UID) {
		t.Fatal("missing owner markers")
	}
	grant := aiObject(cr, "ModelApproval", "aep-"+string(cr.UID))
	if err = c.Get(ctx, client.ObjectKeyFromObject(grant), grant); err == nil {
		t.Fatal("approval before digest verification")
	}
	target.SetGeneration(1)
	target.Object["status"] = map[string]any{"digest": "sha256:" + strings.Repeat("c", 64), "observedGeneration": int64(1)}
	if err = c.Update(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err = h.Apply(ctx, nil, cr); err == nil {
		t.Fatal("accepted production digest mismatch")
	}
	d, _ := DesiredMap(cr.Spec)
	target.Object["status"].(map[string]any)["digest"] = d["digest"]
	if err = c.Update(ctx, target); err != nil {
		t.Fatal(err)
	}
	if r, e := h.Apply(ctx, nil, cr); e != nil || !r.Pending {
		t.Fatalf("%+v %v", r, e)
	}
	if err = c.Get(ctx, client.ObjectKeyFromObject(grant), grant); err != nil {
		t.Fatal(err)
	}
	grant.Object["status"] = map[string]any{"valid": true}
	if err = c.Update(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if r, e := h.Apply(ctx, nil, cr); e != nil || !r.Executed {
		t.Fatalf("%+v %v", r, e)
	}
}
func TestInitialModelRejectsStaleOrForeign(t *testing.T) {
	for _, mode := range []string{"source uid", "source spec", "source status", "foreign target"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			cr := modelCreationRequest()
			source := creationSource(cr)
			c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(source).Build()
			h := modelApproveHandler{c}
			var err error
			cr.Status.Before, err = h.Before(ctx, nil, cr, testNow)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "source uid":
				source.SetUID("replacement")
			case "source spec":
				source.Object["spec"].(map[string]any)["description"] = "changed"
			case "source status":
				source.Object["status"].(map[string]any)["observedGeneration"] = int64(0)
			case "foreign target":
				u := aiObject(cr, "Model", "model")
				u.Object["spec"] = source.Object["spec"]
				if err = c.Create(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			if err = c.Update(ctx, source); err != nil {
				t.Fatal(err)
			}
			if _, err = h.Apply(ctx, nil, cr); err == nil {
				t.Fatal("accepted stale or foreign model")
			}
		})
	}
}
func TestInitialModelValidation(t *testing.T) {
	for _, mode := range []string{"missing source", "nonprod", "trust mismatch", "null spec"} {
		cr := modelCreationRequest()
		d, _ := DesiredMap(cr.Spec)
		switch mode {
		case "missing source":
			delete(d, "sourceModel")
		case "nonprod":
			cr.Spec.Target.Environment = "nonprod"
		case "trust mismatch":
			d["trustRemoteCode"] = true
		case "null spec":
			d["modelSpec"] = nil
		}
		cr.Spec.Desired.Raw, _ = json.Marshal(d)
		if ValidateSpec(cr.Spec, testNow) == nil {
			t.Fatal("invalid creation accepted", mode)
		}
	}
}
