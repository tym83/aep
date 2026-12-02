package change

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"github.com/tym83/aep/internal/policy"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireAIBudget(s api.ChangeRequestSpec, d map[string]any, _ time.Time) error {
	if s.Target.Environment != "prod" && s.Target.Environment != "nonprod" {
		return fmt.Errorf("AI budget tier must be prod or nonprod")
	}
	if s.Model == api.ModelEmergency {
		return fmt.Errorf("AI budgets use normal or policy-bounded standard changes")
	}
	if _, gpu := d["gpu"]; !gpu && d["tokensMonthly"] == nil {
		return fmt.Errorf("AI budget must change gpu or tokensMonthly")
	}
	if gpu, exists := d["gpu"]; exists {
		if _, ok := gpu.(map[string]any); !ok {
			return fmt.Errorf("gpu must be an object")
		}
	}
	for k := range d {
		if k != "gpu" && k != "tokensMonthly" && k != "usagePolicySpec" {
			return fmt.Errorf("unknown AI budget field %s", k)
		}
	}
	if declared, exists := d["usagePolicySpec"]; exists {
		spec, ok := declared.(map[string]any)
		if !ok || len(spec) == 0 {
			return fmt.Errorf("usagePolicySpec must be a nonempty object")
		}
		budget, ok := spec["budget"].(map[string]any)
		if !ok || budget["period"] != "month" || budget["amount"] != d["tokensMonthly"] {
			return fmt.Errorf("declared UsagePolicy budget must match tokensMonthly")
		}
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	var tier api.AITierSpec
	if err := json.Unmarshal(raw, &tier); err != nil {
		return fmt.Errorf("invalid AI budget: %w", err)
	}
	// Full tier and organization quota checks run against the live before state.
	if _, exists := d["tokensMonthly"]; exists {
		if !policy.ValidAIAmount(tier.TokensMonthly) {
			return fmt.Errorf("tokensMonthly must be a decimal string")
		}
	}
	return nil
}

type aiBudgetHandler struct{ client client.Client }

func desiredAIBudget(o *api.Organization, s api.ChangeRequestSpec) (*api.Organization, error) {
	d, err := DesiredMap(s)
	if err != nil {
		return nil, err
	}
	if err := requireAIBudget(s, d, time.Now()); err != nil {
		return nil, err
	}
	if o.Spec.AI == nil {
		return nil, fmt.Errorf("organization AI is not configured")
	}
	out := o.DeepCopy()
	tier, ok := out.Spec.AI.Tiers[s.Target.Environment]
	if !ok {
		return nil, fmt.Errorf("AI tier is not configured")
	}
	raw, _ := json.Marshal(d)
	var update api.AITierSpec
	if err := json.Unmarshal(raw, &update); err != nil {
		return nil, err
	}
	if _, ok := d["gpu"]; ok {
		tier.GPU = update.GPU
	}
	if _, ok := d["tokensMonthly"]; ok {
		tier.TokensMonthly = update.TokensMonthly
	}
	out.Spec.AI.Tiers[s.Target.Environment] = tier
	if err := policy.ValidateOrganizationAI(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (h aiBudgetHandler) organization(ctx context.Context, cr *api.ChangeRequest) (*api.Organization, error) {
	if h.client == nil {
		return nil, fmt.Errorf("AI handler requires a management client")
	}
	o := &api.Organization{}
	if err := h.client.Get(ctx, client.ObjectKey{Name: cr.Spec.Organization}, o); err != nil {
		return nil, err
	}
	if _, err := desiredAIBudget(o, cr.Spec); err != nil {
		return nil, err
	}
	d, _ := DesiredMap(cr.Spec)
	if declared, ok := d["usagePolicySpec"].(map[string]any); ok {
		live := aiObject(cr, "UsagePolicy", "default")
		if err := h.client.Get(ctx, client.ObjectKeyFromObject(live), live); err != nil {
			return nil, err
		}
		if live.GetAnnotations()["ai.aenix.io/managed-by"] != "gitops" || live.GetLabels()["aep.aenix.io/organization"] != string(o.UID) {
			return nil, fmt.Errorf("tier UsagePolicy is not owned by this organization")
		}
		expected, _, _ := unstructured.NestedMap(live.Object, "spec")
		if err := unstructured.SetNestedField(expected, d["tokensMonthly"], "budget", "amount"); err != nil {
			return nil, err
		}
		if policy.Hash(expected) != policy.Hash(declared) {
			return nil, fmt.Errorf("UsagePolicy declaration changes fields other than the monthly budget")
		}
	}
	return o, nil
}
func (h aiBudgetHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	o, err := h.organization(ctx, cr)
	if err != nil {
		return nil, err
	}
	state := map[string]any{"uid": string(o.UID), "ai": o.Spec.AI, "quotas": o.Spec.Quotas, "profile": o.Spec.Profile}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return []api.BindingSnapshot{{BindingKind: "Organization", Name: o.Name, Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)}}, nil
}
func (aiBudgetHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "restore-spec", Description: "Request ai-budget-change with the previous tier budgets captured in the before snapshot"}
}

func (h aiBudgetHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	o, err := h.organization(ctx, cr)
	if err != nil {
		return Result{}, err
	}
	want, err := desiredAIBudget(o, cr.Spec)
	if err != nil {
		return Result{}, err
	}
	d, _ := DesiredMap(cr.Spec)
	if o.Annotations["aep.aenix.io/ai-budget-change"] == string(cr.UID) {
		beforeJSON, _ := json.Marshal(o.Spec.AI)
		afterJSON, _ := json.Marshal(want.Spec.AI)
		if string(beforeJSON) != string(afterJSON) {
			return Result{}, fmt.Errorf("AI budgets drifted after applying the change")
		}
		return Result{Executed: true, Message: "Organization AI budgets applied"}, nil
	}
	live, err := h.Before(ctx, nil, cr, time.Now())
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) == 0 || !SnapshotsEqual(cr.Status.Before, live) {
		return Result{}, fmt.Errorf("organization AI or quotas changed after approval")
	}
	// JSON Patch replaces the requested GPU map exactly, including removal of
	// classes previously owned by the operator. UID/RV tests bind the write to
	// the captured live object and prevent a lost concurrent update.
	operations := []map[string]any{{"op": "test", "path": "/metadata/uid", "value": string(o.UID)}, {"op": "test", "path": "/metadata/resourceVersion", "value": o.ResourceVersion}}
	for _, field := range []string{"gpu", "tokensMonthly"} {
		if v, ok := d[field]; ok {
			operations = append(operations, map[string]any{"op": "add", "path": "/spec/ai/tiers/" + cr.Spec.Target.Environment + "/" + field, "value": v})
		}
	}
	if o.Annotations == nil {
		operations = append(operations, map[string]any{"op": "add", "path": "/metadata/annotations", "value": map[string]string{}})
	}
	operations = append(operations, map[string]any{"op": "add", "path": "/metadata/annotations/aep.aenix.io~1ai-budget-change", "value": string(cr.UID)})
	raw, err := json.Marshal(operations)
	if err != nil {
		return Result{}, err
	}
	if err := h.client.Patch(ctx, o, client.RawPatch(types.JSONPatchType, raw), client.FieldOwner("aep-change")); err != nil {
		return Result{}, err
	}
	return Result{Executed: true, Message: "Organization AI budgets applied; operator reconciles tier policies"}, nil
}

func standardAIBudget(s api.ChangeRequestSpec, cfg policy.Config) (bool, string) {
	ceiling, ok := cfg.AIBudgetStandard[s.Organization][s.Target.Environment]
	if !ok {
		return false, "no standard AI budget policy for this organization and tier"
	}
	d, err := DesiredMap(s)
	if err != nil {
		return false, err.Error()
	}
	if err := requireAIBudget(s, d, time.Now()); err != nil {
		return false, err.Error()
	}
	raw, _ := json.Marshal(d)
	var requested api.AITierSpec
	if err := json.Unmarshal(raw, &requested); err != nil {
		return false, err.Error()
	}
	if _, ok := d["tokensMonthly"]; ok {
		a, aok := new(big.Rat).SetString(requested.TokensMonthly)
		b, bok := new(big.Rat).SetString(ceiling.TokensMonthly)
		if !aok || !bok || a.Sign() < 0 || a.Cmp(b) > 0 {
			return false, "token budget exceeds the configured standard ceiling"
		}
	}
	if _, ok := d["gpu"]; ok {
		for class, count := range requested.GPU {
			limit, ok := ceiling.GPU[class]
			if !ok || count < 0 || count > limit {
				return false, "GPU budget exceeds standard ceiling for " + class
			}
		}
	}
	return true, "AI budget change is within the configured organization/tier ceilings"
}
