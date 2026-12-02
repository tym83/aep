// Package crdcheck validates objects against a checked-in CustomResourceDefinition
// the way the API server does: OpenAPI schema and x-kubernetes-validations,
// including transition rules on update. It is used by tests only.
package crdcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// Validator checks objects of the served version of one CRD.
type Validator struct {
	Kind       string
	schema     validation.SchemaValidator
	structural *schema.Structural
	cel        *cel.Validator
}

// Load reads a single-version CRD manifest.
func Load(path string) (*Validator, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err = yaml.Unmarshal(raw, &crd); err != nil {
		return nil, err
	}
	if len(crd.Spec.Versions) != 1 || crd.Spec.Versions[0].Schema == nil {
		return nil, fmt.Errorf("%s: expected one version with a schema", path)
	}
	var props apiextensions.JSONSchemaProps
	if err = apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil); err != nil {
		return nil, err
	}
	v := &Validator{Kind: crd.Spec.Names.Kind}
	if v.schema, _, err = validation.NewSchemaValidator(&props); err != nil {
		return nil, err
	}
	if v.structural, err = schema.NewStructural(&props); err != nil {
		return nil, err
	}
	v.cel = cel.NewValidator(v.structural, true, celconfig.PerCallLimit)
	return v, nil
}

// Validate checks obj on create (old == nil) or update.
func (v *Validator) Validate(obj, old map[string]any) error {
	// Decode numbers as the API server does: integers as int64.
	if err := normalize(&obj); err != nil {
		return err
	}
	if err := normalize(&old); err != nil {
		return err
	}
	errs := validation.ValidateCustomResource(field.NewPath(""), obj, v.schema)
	var oldObj any
	if old != nil {
		errs = append(errs, validation.ValidateCustomResourceUpdate(field.NewPath(""), obj, old, v.schema)...)
		oldObj = old
	}
	if v.cel != nil {
		celErrs, _ := v.cel.Validate(context.Background(), nil, v.structural, obj, oldObj, celconfig.RuntimeCELCostBudget)
		errs = append(errs, celErrs...)
	}
	return errs.ToAggregate()
}

func normalize(o *map[string]any) error {
	if *o == nil {
		return nil
	}
	raw, err := json.Marshal(*o)
	if err != nil {
		return err
	}
	*o = nil
	return utiljson.Unmarshal(raw, o)
}
