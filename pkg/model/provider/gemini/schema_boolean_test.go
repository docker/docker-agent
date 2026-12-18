package gemini

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A boolean sub-schema — what a JSON Schema generator emits for a Go
// any/interface{} field — must become an object schema Gemini accepts.
func TestConvertParametersToSchema_BooleanSubSchema(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"address": map[string]any{"type": "string"},
			// interface{} fields -> boolean "true" schema (any value).
			"count":    true,
			"for_each": true,
			"nested": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"value": true, // any value
					},
				},
			},
		},
		"required": []any{"address"},
	}

	schema, err := ConvertParametersToSchema(params)
	require.NoError(t, err)
	data, err := json.Marshal(schema)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"type": "object",
		"properties": {
			"address": {"type": "string"},
			"count": {},
			"for_each": {},
			"nested": {"type": "array", "items": {"type": "object", "properties": {"value": {}}}}
		},
		"required": ["address"]
	}`, string(data))
}

func TestNormalizeBooleanSchemas(t *testing.T) {
	m := map[string]any{
		"properties": map[string]any{
			"any":  true,
			"none": false,
			"obj": map[string]any{
				"type":  "array",
				"items": true,
			},
		},
		// additionalProperties booleans are meaningful and must be preserved.
		"additionalProperties": false,
	}
	normalizeBooleanSchemas(m)

	props := m["properties"].(map[string]any)
	if _, ok := props["any"].(map[string]any); !ok {
		t.Errorf("true schema not coerced to object: %T", props["any"])
	}
	if _, ok := props["none"].(map[string]any); !ok {
		t.Errorf("false schema not coerced to object: %T", props["none"])
	}
	obj := props["obj"].(map[string]any)
	if _, ok := obj["items"].(map[string]any); !ok {
		t.Errorf("items true schema not coerced: %T", obj["items"])
	}
	if m["additionalProperties"] != false {
		t.Errorf("additionalProperties changed: %v", m["additionalProperties"])
	}
}
