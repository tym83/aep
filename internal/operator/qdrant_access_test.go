package operator

import (
	"context"
	"testing"

	"github.com/tym83/aep/internal/kinds"
	"github.com/tym83/aep/internal/policy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestQdrantKeyAccessIsNameBound(t *testing.T) {
	ctx := context.Background()
	o := organization()
	tier := o.Spec.Tiers["nonprod"]
	tier.Services.AllowedKinds = append(tier.Services.AllowedKinds, "Qdrant")
	o.Spec.Tiers["nonprod"] = tier
	c, _, _ := fakeCluster()
	s := &session{o: o, r: &Reconciler{Management: c}}
	if rule, err := s.qdrantKeyRule(ctx, "nonprod"); err != nil || rule != nil {
		t.Fatalf("empty %v %v", rule, err)
	}
	name := policy.Name(string(o.UID)+"-nonprod", "dp-test", "vectors", "search")
	app := obj(appsAPI, "Qdrant", TenantNamespace(o.Name, "nonprod"), name, M{})
	app.SetAnnotations(map[string]string{"aep.aenix.io/claim-uid": "claim-uid", "aep.aenix.io/claim-ref": "dp-test/vectors", "aep.aenix.io/cluster-id": string(o.UID) + "-nonprod"})
	app.SetLabels(map[string]string{"aep.aenix.io/managed-by": "bridge", "aep.aenix.io/organization": o.Name, "aep.aenix.io/tier": "nonprod", "aep.aenix.io/resource": "search"})
	if _, err := c.resource(appsAPI, "qdrants", app.GetNamespace()).Create(ctx, app, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	rule, err := s.qdrantKeyRule(ctx, "nonprod")
	if err != nil {
		t.Fatal(err)
	}
	names := rule["resourceNames"].([]any)
	if len(names) != 1 || names[0] != kinds.Table["Qdrant"].Secret(name) || len(rule["verbs"].([]any)) != 1 || rule["verbs"].([]any)[0] != "get" {
		t.Fatal(rule)
	}
	for _, field := range []string{"aep.aenix.io/claim-ref", "aep.aenix.io/cluster-id", "aep.aenix.io/claim-uid"} {
		changed := app.DeepCopy()
		a := changed.GetAnnotations()
		a[field] = "foreign"
		if field == "aep.aenix.io/claim-uid" {
			a[field] = ""
		}
		changed.SetAnnotations(a)
		if _, err := c.resource(appsAPI, "qdrants", app.GetNamespace()).Update(ctx, changed, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if rule, err := s.qdrantKeyRule(ctx, "nonprod"); err != nil || rule != nil {
			t.Fatalf("%s granted %v: %v", field, rule, err)
		}
	}
}
