package gemini

import (
	"encoding/json"

	"github.com/docker/docker-agent/pkg/tools"
)

// ConvertParametersToSchema converts tool parameters to the JSON Schema
// subset Gemini accepts, with properties serialized in declaration order.
func ConvertParametersToSchema(params any) (map[string]any, error) {
	m, err := tools.SchemaToMap(params)
	if err != nil {
		return nil, err
	}

	normalizeBooleanSchemas(m)
	normalizeTypeFields(m)
	normalizeEnumValues(m)
	tools.OrderedSchemaProperties(m)

	return m, nil
}

// normalizeBooleanSchemas recursively replaces JSON Schema boolean sub-schemas
// with their object-form equivalent. JSON Schema allows any sub-schema position
// to be a bare boolean (true: anything validates, false: nothing does), which
// Gemini rejects. Schema generators such as google/jsonschema-go render a Go
// any/interface{} field as `true`, so MCP tools exposing one would otherwise be
// unusable. A boolean additionalProperties is meaningful and left untouched.
func normalizeBooleanSchemas(m map[string]any) {
	for _, key := range []string{"properties", "patternProperties", "$defs", "definitions"} {
		if sub, ok := m[key].(map[string]any); ok {
			for name, v := range sub {
				sub[name] = coerceBooleanSchema(v)
			}
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf", "prefixItems"} {
		if arr, ok := m[key].([]any); ok {
			for i, v := range arr {
				arr[i] = coerceBooleanSchema(v)
			}
		}
	}
	for _, key := range []string{"items", "not", "if", "then", "else", "contains", "propertyNames"} {
		if v, ok := m[key]; ok {
			m[key] = coerceBooleanSchema(v)
		}
	}
	if sub, ok := m["additionalProperties"].(map[string]any); ok {
		normalizeBooleanSchemas(sub)
	}
}

// coerceBooleanSchema maps a boolean schema to {} and recurses into objects.
// A `false` schema has no meaningful equivalent for a tool parameter.
func coerceBooleanSchema(v any) any {
	if _, ok := v.(bool); ok {
		return map[string]any{}
	}
	if sub, ok := v.(map[string]any); ok {
		normalizeBooleanSchemas(sub)
	}
	return v
}

// normalizeTypeFields recursively collapses type arrays such as
// ["string", "null"] to their first non-null type.
func normalizeTypeFields(m map[string]any) {
	if typeArr, ok := m["type"].([]any); ok {
		m["type"] = pickNonNullType(typeArr)
	}

	if props, ok := m["properties"].(map[string]any); ok {
		for _, prop := range props {
			if propMap, ok := prop.(map[string]any); ok {
				normalizeTypeFields(propMap)
			}
		}
	}

	if items, ok := m["items"].(map[string]any); ok {
		normalizeTypeFields(items)
	}
}

func pickNonNullType(typeArr []any) string {
	for _, t := range typeArr {
		if s, ok := t.(string); ok && s != "null" {
			return s
		}
	}
	if len(typeArr) > 0 {
		if s, ok := typeArr[0].(string); ok {
			return s
		}
	}
	return "string"
}

// normalizeEnumValues recursively converts non-string enum values to strings:
// Gemini only accepts string enums, so schemas like {"enum": [true]} (e.g.
// GitHub MCP issue_write) would be rejected.
func normalizeEnumValues(m map[string]any) {
	if enumArr, ok := m["enum"].([]any); ok {
		m["enum"] = stringifyEnumValues(enumArr)
	}

	if props, ok := m["properties"].(map[string]any); ok {
		for _, prop := range props {
			if propMap, ok := prop.(map[string]any); ok {
				normalizeEnumValues(propMap)
			}
		}
	}

	if items, ok := m["items"].(map[string]any); ok {
		normalizeEnumValues(items)
	}

	if anyOf, ok := m["anyOf"].([]any); ok {
		for _, sub := range anyOf {
			if subMap, ok := sub.(map[string]any); ok {
				normalizeEnumValues(subMap)
			}
		}
	}
}

func stringifyEnumValues(values []any) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case nil:
			// Nullability is expressed via the type, not an enum value.
		default:
			if b, err := json.Marshal(t); err == nil {
				out = append(out, string(b))
			}
		}
	}
	return out
}
