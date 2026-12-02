package crdcheck

import (
	"fmt"
	"slices"

	"github.com/google/cel-go/cel"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Admit evaluates ValidatingAdmissionPolicies for one request the way the API
// server selects and runs them: a resource rule and every match condition
// select a policy, and each failing validation denies. request carries
// operation, namespace, userInfo.username and resource.{group,resource}.
// It returns the messages of the failing validations. Bindings are assumed
// to match all resources.
func Admit(policies []*unstructured.Unstructured, request map[string]any, object, oldObject any) ([]string, error) {
	env, err := cel.NewEnv(cel.Variable("request", cel.DynType), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType))
	if err != nil {
		return nil, err
	}
	eval := func(expression string) (bool, error) {
		ast, issues := env.Compile(expression)
		if issues != nil && issues.Err() != nil {
			return false, fmt.Errorf("%s: %w", expression, issues.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			return false, err
		}
		out, _, err := prg.Eval(map[string]any{"request": request, "object": object, "oldObject": oldObject})
		if err != nil {
			return false, fmt.Errorf("%s: %w", expression, err)
		}
		return out.Value() == true, nil
	}
	resource, _ := request["resource"].(map[string]any)
	var denied []string
	for _, p := range policies {
		if p.GetKind() != "ValidatingAdmissionPolicy" {
			continue
		}
		rules, _, _ := unstructured.NestedSlice(p.Object, "spec", "matchConstraints", "resourceRules")
		selected := false
		for _, r := range rules {
			rule, _ := r.(map[string]any)
			in := func(field string, value any) bool {
				list, _ := rule[field].([]any)
				return slices.Contains(list, any("*")) || slices.Contains(list, value)
			}
			selected = selected || (in("apiGroups", resource["group"]) && in("resources", resource["resource"]) && in("operations", request["operation"]))
		}
		conditions, _, _ := unstructured.NestedSlice(p.Object, "spec", "matchConditions")
		for _, c := range conditions {
			if !selected {
				break
			}
			expression, _ := c.(map[string]any)["expression"].(string)
			if selected, err = eval(expression); err != nil {
				return nil, err
			}
		}
		if !selected {
			continue
		}
		validations, _, _ := unstructured.NestedSlice(p.Object, "spec", "validations")
		for _, v := range validations {
			m, _ := v.(map[string]any)
			ok, err := eval(m["expression"].(string))
			if err != nil {
				return nil, err
			}
			if !ok {
				message, _ := m["message"].(string)
				denied = append(denied, message)
			}
		}
	}
	return denied, nil
}
