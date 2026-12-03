package change

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	"github.com/tym83/aep/internal/ocapi"
	"github.com/tym83/aep/internal/policy"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func requireAPIKeyIssue(s api.ChangeRequestSpec, d map[string]any, now time.Time) error {
	if s.Model != api.ModelNormal {
		return fmt.Errorf("apikey-issue requires normal human approval")
	}
	if s.Target.Environment != "prod" && s.Target.Environment != "nonprod" {
		return fmt.Errorf("AI key tier must be prod or nonprod")
	}
	for k := range d {
		if !slices.Contains([]string{"owner", "project", "component", "aisystem", "allowedModels", "budgetMonthly", "secretNamespace", "secretName", "expiresAt", "limits", "allowedCIDRs", "externalSecretRef"}, k) {
			return fmt.Errorf("unknown apikey-issue field %s", k)
		}
	}
	for _, k := range []string{"owner", "project", "component"} {
		v, ok := d[k].(string)
		if !ok || v == "" || len(validation.IsDNS1123Label(v)) > 0 {
			return fmt.Errorf("desired.%s must be a DNS label", k)
		}
	}
	if _, err := aiKeyMaterialSource(d); err != nil {
		return err
	}
	if v, exists := d["aisystem"]; exists {
		s, ok := v.(string)
		if !ok || len(validation.IsDNS1123Subdomain(s)) > 0 {
			return fmt.Errorf("invalid aisystem")
		}
	}
	if value, exists := d["expiresAt"]; exists {
		raw, ok := value.(string)
		expiry, err := time.Parse(time.RFC3339, raw)
		if !ok || err != nil || !expiry.After(now) || expiry.Nanosecond() != 0 {
			return fmt.Errorf("expiresAt must be a future RFC3339 timestamp with whole-second precision")
		}
	}
	if _, err := aiKeyRestrictions(s); err != nil {
		return err
	}
	amount, ok := d["budgetMonthly"].(string)
	if !ok || !policy.ValidAIAmount(amount) {
		return fmt.Errorf("budgetMonthly must be a nonnegative decimal string")
	}
	models, ok := d["allowedModels"].([]any)
	if !ok || len(models) == 0 || len(models) > 256 {
		return fmt.Errorf("allowedModels must contain 1..256 explicit model names")
	}
	seen := map[string]bool{}
	for _, v := range models {
		m, ok := v.(string)
		if !ok || m == "" || len(m) > 253 || strings.TrimSpace(m) != m || strings.ContainsAny(m, "*?") || seen[m] {
			return fmt.Errorf("allowedModels must contain unique explicit names")
		}
		seen[m] = true
	}
	return nil
}

type aiKeyIssueHandler struct{ client client.Client }

func (h aiKeyIssueHandler) policy(ctx context.Context, cr *api.ChangeRequest, now time.Time) (*api.Organization, api.AITierSpec, error) {
	if h.client == nil {
		return nil, api.AITierSpec{}, fmt.Errorf("AI handler requires a management client")
	}
	d, err := DesiredMap(cr.Spec)
	if err != nil {
		return nil, api.AITierSpec{}, err
	}
	if err := requireAPIKeyIssue(cr.Spec, d, now); err != nil {
		return nil, api.AITierSpec{}, err
	}
	o := &api.Organization{}
	if err := h.client.Get(ctx, client.ObjectKey{Name: cr.Spec.Organization}, o); err != nil {
		return nil, api.AITierSpec{}, err
	}
	if !policy.OrganizationAIReady(o) {
		return nil, api.AITierSpec{}, fmt.Errorf("organization AI policy is not ready at the current generation")
	}
	tier, ok := o.Spec.AI.Tiers[cr.Spec.Target.Environment]
	if !ok {
		return nil, tier, fmt.Errorf("AI tier is disabled")
	}
	requested, _ := new(big.Rat).SetString(d["budgetMonthly"].(string))
	available, ok := new(big.Rat).SetString(tier.TokensMonthly)
	if !ok || requested.Cmp(available) > 0 {
		return nil, tier, fmt.Errorf("key budget exceeds tier token budget")
	}
	if len(tier.Models.Allowed) > 0 {
		for _, m := range d["allowedModels"].([]any) {
			if !slices.Contains(tier.Models.Allowed, m.(string)) {
				return nil, tier, fmt.Errorf("model %s is not allowed by the tier", m)
			}
		}
	}
	return o, tier, nil
}
func (h aiKeyIssueHandler) Before(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest, now time.Time) ([]api.BindingSnapshot, error) {
	o, _, err := h.policy(ctx, cr, now)
	if err != nil {
		return nil, err
	}
	state := map[string]any{"uid": string(o.UID), "ai": o.Spec.AI}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return []api.BindingSnapshot{{BindingKind: "OrganizationAI", Name: o.Name, Exists: true, Spec: &ext.JSON{Raw: raw}, Hash: policy.Hash(state), CapturedAt: metav1.NewTime(now)}}, nil
}
func (aiKeyIssueHandler) RollbackPlan(*api.ChangeRequest, []api.BindingSnapshot) *api.RollbackPlan {
	return &api.RollbackPlan{Action: "revoke-grant", Description: "Request apikey-revoke with the issued APIKey UID"}
}
func (h aiKeyIssueHandler) Apply(ctx context.Context, _ *ocapi.Client, cr *api.ChangeRequest) (Result, error) {
	live, err := h.Before(ctx, nil, cr, time.Now())
	if err != nil {
		return Result{}, err
	}
	if len(cr.Status.Before) == 0 || !SnapshotsEqual(cr.Status.Before, live) {
		return Result{}, fmt.Errorf("AI tier policy changed after approval")
	}
	phase, _, _ := EvaluateApprovals(cr.Spec, cr.Status.Approvals)
	human := false
	for _, a := range cr.Status.Approvals {
		role, ok := EligibleRole(cr.Spec, a.Groups)
		if ok && role == RoleApprover && a.User != cr.Spec.Requester && !IsServiceAccount(a.User) && a.Source != "system" && (a.Source != ApprovalSourceVCS || IsVCSSourced(cr.Spec)) && a.Decision == DecisionApprove {
			human = true
		}
	}
	if phase != api.PhaseApproved || !human {
		return Result{}, fmt.Errorf("key issuance requires organization approver")
	}
	d, _ := DesiredMap(cr.Spec)
	u := aiObject(cr, "APIKey", cr.Spec.Target.Name)
	u.Object["spec"] = map[string]any{"owner": map[string]any{"kind": "service", "name": d["owner"]}, "project": d["project"], "component": d["component"], "allowedModels": d["allowedModels"], "budget": map[string]any{"amount": d["budgetMonthly"], "period": "month"}}
	source, err := aiKeyMaterialSource(d)
	if err != nil {
		return Result{}, err
	}
	for name, value := range source {
		u.Object["spec"].(map[string]any)[name] = value
	}
	if system, ok := d["aisystem"]; ok {
		u.Object["spec"].(map[string]any)["aisystem"] = system
	}
	if value, ok := d["expiresAt"].(string); ok {
		expiry, _ := time.Parse(time.RFC3339, value)
		u.Object["spec"].(map[string]any)["expiresAt"] = expiry.UTC().Format(time.RFC3339)
	}
	restrictions, err := aiKeyRestrictions(cr.Spec)
	if err != nil {
		return Result{}, err
	}
	for name, value := range restrictions {
		u.Object["spec"].(map[string]any)[name] = value
	}
	u.SetAnnotations(map[string]string{"ai.aenix.io/managed-by": "gitops", "aep.aenix.io/change-uid": string(cr.UID)})
	old := u.DeepCopy()
	err = h.client.Get(ctx, client.ObjectKeyFromObject(u), old)
	if err == nil {
		actual, _, _ := unstructured.NestedMap(old.Object, "spec")
		want, _, _ := unstructured.NestedMap(u.Object, "spec")
		if old.GetAnnotations()["aep.aenix.io/change-uid"] != string(cr.UID) || policy.Hash(actual) != policy.Hash(want) {
			return Result{}, fmt.Errorf("APIKey belongs to a different change or specification")
		}
		phase, _, _ := unstructured.NestedString(old.Object, "status", "phase")
		observed, _, _ := unstructured.NestedInt64(old.Object, "status", "observedGeneration")
		if phase != "Active" || observed < old.GetGeneration() {
			return Result{Pending: true, Message: "Waiting for cozyai key activation"}, nil
		}
		return Result{Executed: true, Message: "AI key activated by cozyai"}, nil
	}
	if !apierrors.IsNotFound(err) {
		return Result{}, err
	}
	if err := h.client.Create(ctx, u, client.FieldOwner("aep-change")); err != nil {
		return Result{}, err
	}
	return Result{Pending: true, Message: "APIKey created; waiting for cozyai key activation"}, nil
}

// External references are always resolved by cozyai in the APIKey namespace.
// AEP records only the reference, never reads or copies external key material.
func aiKeyMaterialSource(d map[string]any) (map[string]any, error) {
	if value, exists := d["externalSecretRef"]; exists {
		_, hasName := d["secretName"]
		_, hasNamespace := d["secretNamespace"]
		ref, ok := value.(map[string]any)
		if !ok || len(ref) != 2 || hasName || hasNamespace {
			return nil, fmt.Errorf("externalSecretRef must contain only name and key and cannot be combined with a generated Secret target")
		}
		name, nameOK := ref["name"].(string)
		key, keyOK := ref["key"].(string)
		if !nameOK || name == "" || len(validation.IsDNS1123Subdomain(name)) > 0 || !keyOK || key == "" || len(validation.IsConfigMapKey(key)) > 0 {
			return nil, fmt.Errorf("externalSecretRef requires a valid Secret name and data key")
		}
		return map[string]any{"externalSecretRef": map[string]any{"name": name, "key": key}}, nil
	}
	for _, field := range []string{"secretNamespace", "secretName"} {
		value, ok := d[field].(string)
		if !ok || value == "" || len(validation.IsDNS1123Label(value)) > 0 {
			return nil, fmt.Errorf("desired.%s must be a DNS label", field)
		}
	}
	if !strings.HasPrefix(d["secretNamespace"].(string), "dp-") {
		return nil, fmt.Errorf("key target namespace must start with dp-")
	}
	return map[string]any{"secretTarget": map[string]any{"cluster": "workload", "namespace": d["secretNamespace"], "name": d["secretName"], "key": "api_key"}}, nil
}
