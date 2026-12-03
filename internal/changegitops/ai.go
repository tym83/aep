package changegitops

import (
	"bytes"
	"encoding/json"
	"fmt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"slices"
	"strings"
	"time"

	api "github.com/tym83/aep/api/v1alpha1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// aiDeclaration preserves the entire reviewed declaration when comparing merge
// results. Identity and approval attestations always come from the change service.
type aiDeclaration struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Labels      map[string]string `json:"labels,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec json.RawMessage `json:"spec"`
}

func strictJSON(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func parseAI(file string, raw []byte) (Entry, error) {
	if !IsProductionFile(file) || !strings.HasPrefix(file, "production/ai/") {
		return Entry{}, fmt.Errorf("AI objects belong in production/ai/*.yaml")
	}
	var a aiDeclaration
	if err := strictJSON(raw, &a); err != nil {
		return Entry{}, err
	}
	if a.Metadata.Name == "" || len(validation.IsDNS1123Subdomain(a.Metadata.Name)) > 0 || a.Metadata.Namespace == "" {
		return Entry{}, fmt.Errorf("AI metadata requires a name and explicit production namespace")
	}
	if a.Metadata.Annotations["ai.aenix.io/managed-by"] != "gitops" {
		return Entry{}, fmt.Errorf("AI object must be marked ai.aenix.io/managed-by: gitops")
	}
	target := a.Metadata.Name
	if a.Kind == "ModelApproval" {
		var s approvalDeclaration
		if err := strictJSON(a.Spec, &s); err != nil {
			return Entry{}, err
		}
		if s.Model.Kind != "Model" || s.Model.Name == "" {
			return Entry{}, fmt.Errorf("approval must reference a tenant Model")
		}
		target = s.Model.Name
	} else if a.Kind != "APIKey" && a.Kind != "InferenceEndpoint" && a.Kind != "Model" && a.Kind != "UsagePolicy" && a.Kind != "AIGuardrails" && a.Kind != "AISystem" {
		return Entry{}, fmt.Errorf("unsupported AI GitOps kind %s", a.Kind)
	}
	return Entry{File: file, Spec: Spec{Target: api.ChangeTarget{Kind: "AI", Name: target, Environment: "prod"}, AI: &a}}, nil
}

func planAI(org string, h Entry) (Planned, error) {
	a := h.Spec.AI
	if a.Metadata.Namespace != "tenant-"+org+"-prod" {
		return Planned{}, fmt.Errorf("AI namespace must match the organization's production tier")
	}
	operations := map[string][]string{
		"AIGuardrails": {"guardrail-change"}, "AISystem": {"content-log-access"},
		"Model": {"model-retire", "model-approve"}, "ModelApproval": {"model-approve"}, "UsagePolicy": {"ai-budget-change"},
		"APIKey": {"apikey-issue", "apikey-revoke", "credential-rotate"}, "InferenceEndpoint": {"model-promote", "model-rollback"},
	}
	if operation := a.Metadata.Annotations["aep.aenix.io/operation"]; operation != "" && !slices.Contains(operations[a.Kind], operation) {
		return Planned{}, fmt.Errorf("operation %s is not supported for %s", operation, a.Kind)
	}
	var window *api.ChangeWindow
	desired := map[string]any{}
	op := api.OperationModelApprove
	switch a.Kind {
	case "AISystem":
		if a.Metadata.Annotations["aep.aenix.io/operation"] != "content-log-access" {
			return Planned{}, fmt.Errorf("AISystem declaration requires explicit content-log-access intent")
		}
		var spec map[string]any
		if err := json.Unmarshal(a.Spec, &spec); err != nil || len(spec) == 0 {
			return Planned{}, fmt.Errorf("reviewed AISystem spec required")
		}
		start, e1 := time.Parse(time.RFC3339, a.Metadata.Annotations["aep.aenix.io/access-start"])
		end, e2 := time.Parse(time.RFC3339, a.Metadata.Annotations["aep.aenix.io/access-end"])
		uid := a.Metadata.Annotations["aep.aenix.io/target-uid"]
		if e1 != nil || e2 != nil || uid == "" || !end.After(start) || end.Sub(start) > 24*time.Hour {
			return Planned{}, fmt.Errorf("content access requires target-uid and a window of at most 24 hours")
		}
		window = &api.ChangeWindow{Start: metav1.NewTime(start), End: metav1.NewTime(end)}
		op = api.OperationContentLogAccess
		desired = map[string]any{"namespace": a.Metadata.Namespace, "systemUID": uid, "systemSpec": spec}

	case "AIGuardrails":
		var spec map[string]any
		if err := json.Unmarshal(a.Spec, &spec); err != nil {
			return Planned{}, err
		}
		op = api.OperationGuardrailChange
		desired = map[string]any{"policy": spec}

	case "UsagePolicy":
		if a.Metadata.Name != "default" {
			return Planned{}, fmt.Errorf("only the tier default UsagePolicy is supported")
		}
		var spec map[string]any
		if err := json.Unmarshal(a.Spec, &spec); err != nil || len(spec) == 0 {
			return Planned{}, fmt.Errorf("UsagePolicy spec required")
		}
		budget, ok := spec["budget"].(map[string]any)
		if !ok || budget["period"] != "month" {
			return Planned{}, fmt.Errorf("UsagePolicy must declare a monthly budget")
		}
		op = api.OperationAIBudgetChange
		desired = map[string]any{"tokensMonthly": budget["amount"], "usagePolicySpec": spec}
		h.Spec.Target.Name = org

	case "Model":
		if a.Metadata.Annotations["aep.aenix.io/operation"] == "model-approve" {
			var spec map[string]any
			if err := json.Unmarshal(a.Spec, &spec); err != nil || len(spec) == 0 {
				return Planned{}, fmt.Errorf("reviewed Model spec required")
			}
			source := a.Metadata.Annotations["aep.aenix.io/source-model"]
			digest := a.Metadata.Annotations["aep.aenix.io/digest"]
			if source == "" || digest == "" {
				return Planned{}, fmt.Errorf("initial Model approval requires source-model and digest annotations")
			}
			trust, _ := spec["trustRemoteCode"].(bool)
			op = api.OperationModelApprove
			desired = map[string]any{"sourceModel": source, "modelSpec": spec, "digest": digest, "trustRemoteCode": trust}
			break
		}
		if a.Metadata.Annotations["aep.aenix.io/operation"] != "model-retire" {
			return Planned{}, fmt.Errorf("Model declarations require explicit model-retire intent")
		}
		var spec map[string]any
		if err := json.Unmarshal(a.Spec, &spec); err != nil || len(spec) == 0 {
			return Planned{}, fmt.Errorf("retirement requires the reviewed Model spec")
		}
		var migrations map[string]any
		if err := json.Unmarshal([]byte(a.Metadata.Annotations["aep.aenix.io/migrations"]), &migrations); err != nil || migrations == nil {
			return Planned{}, fmt.Errorf("retirement requires a JSON migrations annotation")
		}
		uid := a.Metadata.Annotations["aep.aenix.io/target-uid"]
		if uid == "" {
			return Planned{}, fmt.Errorf("retirement requires target-uid annotation")
		}
		op = api.OperationModelRetire
		desired = map[string]any{"uid": uid, "migrations": migrations, "modelSpec": spec}

	case "InferenceEndpoint":
		var spec map[string]any
		if err := json.Unmarshal(a.Spec, &spec); err != nil {
			return Planned{}, err
		}
		operation := a.Metadata.Annotations["aep.aenix.io/operation"]
		if operation != "model-promote" && operation != "model-rollback" {
			return Planned{}, fmt.Errorf("InferenceEndpoint requires model-promote or model-rollback operation annotation")
		}
		op = api.ChangeOperation(operation)
		if a.Metadata.Annotations["aep.aenix.io/initial"] != "" && op != api.OperationModelPromote {
			return Planned{}, fmt.Errorf("initial endpoint intent is only valid for model-promote")
		}
		revision := a.Metadata.Annotations["aep.aenix.io/revision"]
		revisions, _ := spec["revisions"].([]any)
		found := false
		for _, value := range revisions {
			rev, ok := value.(map[string]any)
			if !ok {
				return Planned{}, fmt.Errorf("invalid endpoint revision")
			}
			if rev["name"] != revision {
				continue
			}
			if found {
				return Planned{}, fmt.Errorf("duplicate target revision")
			}
			found = true
			desired = map[string]any{"revision": revision, "digest": rev["digest"], "endpointSpec": spec}
			if op == api.OperationModelPromote {
				model, _ := rev["model"].(map[string]any)
				if model["kind"] != "Model" {
					return Planned{}, fmt.Errorf("promotion requires a tenant Model")
				}
				desired["model"] = model["name"]
				desired["weight"] = rev["weight"]
				for _, key := range []string{"evaluation", "safetyEvaluation", "baselineEvaluation"} {
					if value := a.Metadata.Annotations["aep.aenix.io/"+key]; value != "" {
						desired[key] = value
					}
				}
				if initial := a.Metadata.Annotations["aep.aenix.io/initial"]; initial != "" {
					if initial != "true" {
						return Planned{}, fmt.Errorf("initial annotation must be true")
					}
					desired["initial"] = true
				}
			}
		}
		if !found {
			return Planned{}, fmt.Errorf("selected revision absent from endpoint")
		}

	case "ModelApproval":
		var s approvalDeclaration
		if err := strictJSON(a.Spec, &s); err != nil {
			return Planned{}, err
		}
		desired = map[string]any{"digest": s.Digest, "trustRemoteCode": s.TrustRemoteCode}
		if s.ExpiresAt != "" {
			desired["expiresAt"] = s.ExpiresAt
		}
	case "APIKey":
		var s struct {
			Owner             struct{ Kind, Name string }                     `json:"owner"`
			Project           string                                          `json:"project"`
			Component         string                                          `json:"component"`
			AISystem          string                                          `json:"aisystem,omitempty"`
			ExpiresAt         string                                          `json:"expiresAt,omitempty"`
			Limits            json.RawMessage                                 `json:"limits,omitempty"`
			AllowedCIDRs      json.RawMessage                                 `json:"allowedCIDRs,omitempty"`
			AllowedModels     []string                                        `json:"allowedModels"`
			Budget            struct{ Amount, Period string }                 `json:"budget"`
			ExternalSecretRef json.RawMessage                                 `json:"externalSecretRef,omitempty"`
			SecretTarget      *struct{ Cluster, Namespace, Name, Key string } `json:"secretTarget"`
		}
		if err := strictJSON(a.Spec, &s); err != nil {
			return Planned{}, err
		}
		operation := a.Metadata.Annotations["aep.aenix.io/operation"]
		if operation == "apikey-revoke" || operation == "credential-rotate" {
			uid := a.Metadata.Annotations["aep.aenix.io/target-uid"]
			if uid == "" {
				return Planned{}, fmt.Errorf("key lifecycle change requires target-uid annotation")
			}
			op = api.ChangeOperation(operation)
			desired = map[string]any{"uid": uid}
			break
		}
		if operation != "" && operation != "apikey-issue" {
			return Planned{}, fmt.Errorf("unsupported APIKey operation")
		}
		if s.Owner.Kind != "service" || s.Budget.Period != "month" {
			return Planned{}, fmt.Errorf("APIKey requires service owner and monthly budget")
		}
		op = api.OperationAPIKeyIssue
		desired = map[string]any{"owner": s.Owner.Name, "project": s.Project, "component": s.Component, "allowedModels": s.AllowedModels, "budgetMonthly": s.Budget.Amount}
		if len(s.ExternalSecretRef) > 0 {
			if s.SecretTarget != nil {
				return Planned{}, fmt.Errorf("APIKey must declare exactly one key material source")
			}
			desired["externalSecretRef"] = s.ExternalSecretRef
		} else {
			if s.SecretTarget == nil || s.SecretTarget.Cluster != "workload" || s.SecretTarget.Key != "api_key" {
				return Planned{}, fmt.Errorf("APIKey requires a workload api_key target or externalSecretRef")
			}
			desired["secretNamespace"] = s.SecretTarget.Namespace
			desired["secretName"] = s.SecretTarget.Name
		}
		if s.ExpiresAt != "" {
			desired["expiresAt"] = s.ExpiresAt
		}
		if len(s.Limits) > 0 {
			desired["limits"] = s.Limits
		}
		if len(s.AllowedCIDRs) > 0 {
			desired["allowedCIDRs"] = s.AllowedCIDRs
		}
		if s.AISystem != "" {
			desired["aisystem"] = s.AISystem
		}
	default:
		return Planned{}, fmt.Errorf("unsupported AI declaration")
	}
	raw, err := json.Marshal(desired)
	if err != nil {
		return Planned{}, err
	}
	return Planned{Key: h.Key(), File: h.File, Spec: api.ChangeRequestSpec{Organization: org, Operation: op, Model: api.ModelNormal, Target: h.Spec.Target, Window: window, Desired: &ext.JSON{Raw: raw}}}, nil
}

// Previous export attestations are retained only for reviewed-file equality.
// They never become ChangeRequest approvals or the new ModelApproval identity.
type approvalDeclaration struct {
	Model           struct{ Kind, Name string } `json:"model"`
	Digest          string                      `json:"digest"`
	TrustRemoteCode bool                        `json:"trustRemoteCode,omitempty"`
	ApprovedBy      string                      `json:"approvedBy,omitempty"`
	ChangeRequest   string                      `json:"changeRequest,omitempty"`
	Reason          string                      `json:"reason,omitempty"`
	ExpiresAt       string                      `json:"expiresAt,omitempty"`
}
