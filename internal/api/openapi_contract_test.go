package api

import (
	"encoding/json"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func TestOpenAPIContractWithKin(t *testing.T) {
	spec := openAPISpec()
	spec["openapi"] = "3.0.3"
	normalizeNullableSchemas(spec)
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := openapi3.NewLoader().LoadFromData(raw)
	if err != nil {
		t.Fatalf("load OpenAPI document: %v", err)
	}
	if err := doc.Validate(t.Context(), openapi3.DisableExamplesValidation()); err != nil {
		t.Fatalf("validate OpenAPI document: %v", err)
	}

	for path, item := range doc.Paths.Map() {
		if item == nil {
			t.Errorf("path %s has no path item", path)
			continue
		}
		for method, operation := range item.Operations() {
			if operation == nil {
				t.Errorf("%s %s has no operation", method, path)
				continue
			}
			if operation.Responses == nil || operation.Responses.Len() == 0 {
				t.Errorf("%s %s declares no responses", method, path)
			}
		}
	}
}

func normalizeNullableSchemas(v any) {
	switch value := v.(type) {
	case map[string]any:
		if anyOf, ok := value["anyOf"].([]any); ok {
			filtered := make([]any, 0, len(anyOf))
			for _, option := range anyOf {
				schema, ok := option.(map[string]any)
				if ok && schema["type"] == "null" {
					continue
				}
				filtered = append(filtered, option)
			}
			if len(filtered) == 1 {
				schema, ok := filtered[0].(map[string]any)
				if ok {
					delete(value, "anyOf")
					for key, nested := range schema {
						value[key] = nested
					}
				}
			}
		}
		for _, nested := range value {
			normalizeNullableSchemas(nested)
		}
	case []any:
		for _, nested := range value {
			normalizeNullableSchemas(nested)
		}
	}
}
