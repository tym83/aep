package change

import (
	"context"
	"testing"

	api "github.com/tym83/aep/api/v1alpha1"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAILeaseSerializesRelatedTargetsAcrossChanges(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = coordinationv1.AddToScheme(scheme)
	r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), InstanceID: "controller"}
	retirement := retirementRequest()
	promotion := revisionRequest()
	promotion.UID = "second-change"
	if retirement.Spec.Target.Name == promotion.Spec.Target.Name {
		t.Fatal("fixture needs distinct targets")
	}
	if acquired, err := r.acquireLease(ctx, retirement); err != nil || !acquired {
		t.Fatalf("retirement %v %v", acquired, err)
	}
	if acquired, err := r.acquireLease(ctx, promotion); err != nil || acquired {
		t.Fatalf("concurrent promotion %v %v", acquired, err)
	}
	r.releaseLease(ctx, promotion)
	if acquired, err := r.acquireLease(ctx, promotion); err != nil || acquired {
		t.Fatal("another change released owner's lease")
	}
	if acquired, err := r.acquireLease(ctx, retirement); err != nil || !acquired {
		t.Fatal("owner cannot renew")
	}
	nonprod := promotion.DeepCopy()
	nonprod.Spec.Target.Environment = "nonprod"
	if acquired, err := r.acquireLease(ctx, nonprod); err != nil || !acquired {
		t.Fatal("independent tier blocked")
	}
	r.releaseLease(ctx, retirement)
	if acquired, err := r.acquireLease(ctx, promotion); err != nil || !acquired {
		t.Fatal("lock not released")
	}
	ordinary := promotion.DeepCopy()
	ordinary.Spec.Target.Kind = "Resource"
	ordinary.Spec.Operation = api.OperationPromote
	if r.leaseIdentity(ordinary) != "controller" {
		t.Fatal("ordinary lease behavior changed")
	}
}
