package change

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func exceptionDesired(mutate func(map[string]any)) map[string]any {
	d := map[string]any{"tier": "nonprod", "policy": "aep-restricted", "rules": []any{"restricted"}, "namespace": "shop", "kinds": []any{"Pod"}, "names": []any{"legacy-*"}, "owner": "bob", "expires": testNow.Add(time.Hour).Format(time.RFC3339)}
	if mutate != nil {
		mutate(d)
	}
	return d
}

func TestParsePolicyExceptionRejectsBroadScope(t *testing.T) {
	if r, e := ParsePolicyException(exceptionDesired(nil), testNow); e != nil || r.Namespace != "shop" || r.Names[0] != "legacy-*" {
		t.Fatal(r, e)
	}
	for name, tc := range map[string]struct {
		mutate func(map[string]any)
		want   string
	}{
		"wildcard name":      {func(d map[string]any) { d["names"] = []any{"*"} }, "exact names"},
		"short prefix":       {func(d map[string]any) { d["names"] = []any{"a-*"} }, "exact names"},
		"inner wildcard":     {func(d map[string]any) { d["names"] = []any{"we*b"} }, "exact names"},
		"wildcard namespace": {func(d map[string]any) { d["namespace"] = "*" }, "namespace"},
		"platform namespace": {func(d map[string]any) { d["namespace"] = "kube-system" }, "platform namespace"},
		"cozy namespace":     {func(d map[string]any) { d["namespace"] = "cozy-system" }, "platform namespace"},
		"wildcard policy":    {func(d map[string]any) { d["policy"] = "aep-*" }, "one policy"},
		"wildcard rule":      {func(d map[string]any) { d["rules"] = []any{"*"} }, "rule names"},
		"no rules":           {func(d map[string]any) { delete(d, "rules") }, "1 to 5"},
		"too many names": {func(d map[string]any) {
			d["names"] = []any{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9", "a10", "a11"}
		}, "1 to 10"},
		"kind":        {func(d map[string]any) { d["kinds"] = []any{"Namespace"} }, "kinds"},
		"far expiry":  {func(d map[string]any) { d["expires"] = testNow.Add(31 * 24 * time.Hour).Format(time.RFC3339) }, "30 days"},
		"tier":        {func(d map[string]any) { d["tier"] = "dev" }, "tier"},
		"unknown key": {func(d map[string]any) { d["selector"] = map[string]any{} }, "not a policy-exception field"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, e := ParsePolicyException(exceptionDesired(tc.mutate), testNow); e == nil || !strings.Contains(e.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, e)
			}
		})
	}
	spec := api.ChangeRequestSpec{Model: api.ModelStandard}
	if e := requirePolicyException(spec, exceptionDesired(nil), testNow); e == nil || !strings.Contains(e.Error(), "human approval") {
		t.Fatal(e)
	}
}

func TestPolicyExceptionHandlerWaitsForReceipt(t *testing.T) {
	raw, _ := json.Marshal(exceptionDesired(func(d map[string]any) { d["expires"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339) }))
	cr := &api.ChangeRequest{ObjectMeta: metav1.ObjectMeta{Name: "chg-1", Namespace: "tenant-acme", CreationTimestamp: metav1.Now()},
		Spec: api.ChangeRequestSpec{Organization: "acme", Operation: api.OperationPolicyException, Model: api.ModelNormal, Desired: &apiextensionsv1.JSON{Raw: raw}}}
	if !Implemented(api.OperationPolicyException) {
		t.Fatal("policy-exception must be implemented")
	}
	h := HandlerFor(api.OperationPolicyException, nil)
	res, e := h.Apply(context.Background(), nil, cr)
	if e != nil || !res.Pending || res.Executed {
		t.Fatal(res, e)
	}
	cr.Annotations = map[string]string{PolicyExceptionReceipt: "aep-chg-other"}
	if res, _ = h.Apply(context.Background(), nil, cr); !res.Pending {
		t.Fatal("a receipt of another exception must not count")
	}
	cr.Annotations[PolicyExceptionReceipt] = PolicyExceptionName(cr)
	if res, e = h.Apply(context.Background(), nil, cr); e != nil || !res.Executed || !strings.Contains(res.Message, "aep-system/aep-chg-") {
		t.Fatal(res, e)
	}
	if !strings.HasPrefix(PolicyExceptionName(cr), "aep-chg-") || len(PolicyExceptionName(cr)) != 28 || PolicyExceptionReference(cr) != "acme/chg-1" {
		t.Fatal(PolicyExceptionName(cr))
	}
	cr.Annotations = nil
	cr.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Hour))
	raw, _ = json.Marshal(exceptionDesired(func(d map[string]any) { d["expires"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339) }))
	cr.Spec.Desired = &apiextensionsv1.JSON{Raw: raw}
	if _, e = h.Apply(context.Background(), nil, cr); !permanent(e) {
		t.Fatalf("an exception expired before creation must fail permanently: %v", e)
	}
}
