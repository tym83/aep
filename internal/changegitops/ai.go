package changegitops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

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
	} else if a.Kind != "APIKey" && a.Kind != "InferenceEndpoint" {
		return Entry{}, fmt.Errorf("unsupported AI GitOps kind %s", a.Kind)
	}
	return Entry{File: file, Spec: Spec{Target: api.ChangeTarget{Kind: "AI", Name: target, Environment: "prod"}, AI: &a}}, nil
}

func planAI(org string, h Entry) (Planned, error) {
	a := h.Spec.AI
	if a.Metadata.Namespace != "tenant-"+org+"-prod" {
		return Planned{}, fmt.Errorf("AI namespace must match the organization's production tier")
	}
	desired := map[string]any{}
	op := api.OperationModelApprove
	switch a.Kind {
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
					desired[key] = a.Metadata.Annotations["aep.aenix.io/"+key]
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
			Owner         struct{ Kind, Name string }                    `json:"owner"`
			Project       string                                         `json:"project"`
			Component     string                                         `json:"component"`
			AISystem      string                                         `json:"aisystem,omitempty"`
			ExpiresAt     string                                         `json:"expiresAt,omitempty"`
			AllowedModels []string                                       `json:"allowedModels"`
			Budget        struct{ Amount, Period string }                `json:"budget"`
			SecretTarget  struct{ Cluster, Namespace, Name, Key string } `json:"secretTarget"`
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
		if s.ExpiresAt != "" {
			return Planned{}, fmt.Errorf("apikey-issue does not support an expiry constraint")
		}
		if s.Owner.Kind != "service" || s.Budget.Period != "month" || s.SecretTarget.Cluster != "workload" || s.SecretTarget.Key != "api_key" {
			return Planned{}, fmt.Errorf("APIKey requires service owner, monthly budget and workload api_key target")
		}
		op = api.OperationAPIKeyIssue
		desired = map[string]any{"owner": s.Owner.Name, "project": s.Project, "component": s.Component, "allowedModels": s.AllowedModels, "budgetMonthly": s.Budget.Amount, "secretNamespace": s.SecretTarget.Namespace, "secretName": s.SecretTarget.Name}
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
	return Planned{Key: h.Key(), File: h.File, Spec: api.ChangeRequestSpec{Organization: org, Operation: op, Model: api.ModelNormal, Target: h.Spec.Target, Desired: &ext.JSON{Raw: raw}}}, nil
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
