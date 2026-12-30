package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseEventParamHeaderBindings(t *testing.T) {
	t.Parallel()
	deepUnannotated := map[string]any{"type": "string"}
	deepValid := map[string]any{"type": "string", "x-mcp-header": "DeepLeaf"}
	deepInvalid := map[string]any{"type": "number", "x-mcp-header": "BadDeep"}
	deepPath := make([]string, 75)
	for i := range deepPath {
		deepPath[i] = "n"
		deepUnannotated = map[string]any{"type": "object", "properties": map[string]any{"n": deepUnannotated}}
		deepValid = map[string]any{"type": "object", "properties": map[string]any{"n": deepValid}}
		deepInvalid = map[string]any{"type": "object", "properties": map[string]any{"n": deepInvalid}}
	}

	validCases := []struct {
		name   string
		schema any
		want   []eventParamHeaderBinding
	}{
		{name: "nil", schema: nil},
		{name: "deep unannotated", schema: deepUnannotated},
		{
			name:   "deep valid",
			schema: deepValid,
			want:   []eventParamHeaderBinding{{path: deepPath, header: "DeepLeaf", valueType: "string"}},
		},
		{
			name: "primitives nested dotted and data keywords",
			schema: json.RawMessage(`{
				"type":"object",
				"properties":{
					"region":{"type":"string","x-mcp-header":"Region"},
					"count":{"type":"integer","x-mcp-header":"Count"},
					"enabled":{"type":"boolean","x-mcp-header":"Enabled"},
					"special":{"type":"string","x-mcp-header":"!#$%&'*+-.^_` + "`" + `|~aZ0"},
					"user.id":{"type":"string","x-mcp-header":"UserId"},
					"filter":{"type":"object","properties":{"tenant":{"type":"string","x-mcp-header":"Tenant"}}},
					"x-mcp-header":{"type":"object","default":{"x-mcp-header":"A"},"enum":[{"x-mcp-header":"B"}]},
					"any":true
				}
			}`),
			want: []eventParamHeaderBinding{
				{path: []string{"special"}, header: "!#$%&'*+-.^_`|~aZ0", valueType: "string"},
				{path: []string{"count"}, header: "Count", valueType: "integer"},
				{path: []string{"enabled"}, header: "Enabled", valueType: "boolean"},
				{path: []string{"region"}, header: "Region", valueType: "string"},
				{path: []string{"filter", "tenant"}, header: "Tenant", valueType: "string"},
				{path: []string{"user.id"}, header: "UserId", valueType: "string"},
			},
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, err := parseEventParamHeaderBindings(tc.schema)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	invalidCases := []struct {
		name   string
		schema any
	}{
		{name: "empty name", schema: json.RawMessage(`{"type":"object","properties":{"r":{"type":"string","x-mcp-header":""}}}`)},
		{name: "invalid token char", schema: json.RawMessage(`{"type":"object","properties":{"r":{"type":"string","x-mcp-header":"Bad Header"}}}`)},
		{name: "duplicate case-insensitive", schema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"Region"},"n":{"type":"object","properties":{"b":{"type":"string","x-mcp-header":"REGION"}}}}}`)},
		{name: "number type", schema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"number","x-mcp-header":"Count"}}}`)},
		{name: "type array", schema: json.RawMessage(`{"type":"object","properties":{"n":{"type":["string","null"],"x-mcp-header":"Union"}}}`)},
		{name: "root annotation", schema: json.RawMessage(`{"type":"string","x-mcp-header":"Root"}`)},
		{name: "under items", schema: json.RawMessage(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string","x-mcp-header":"Tag"}}}}`)},
		{name: "under oneOf", schema: json.RawMessage(`{"type":"object","properties":{"r":{"oneOf":[{"type":"string","x-mcp-header":"Region"}]}}}`)},
		{name: "under $defs", schema: json.RawMessage(`{"type":"object","properties":{"r":{"$ref":"#/$defs/r"}},"$defs":{"r":{"type":"string","x-mcp-header":"Region"}}}`)},
		{name: "under additionalProperties", schema: json.RawMessage(`{"type":"object","additionalProperties":{"type":"string","x-mcp-header":"Extra"}}`)},
		{name: "deep invalid", schema: deepInvalid},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, err := parseEventParamHeaderBindings(tc.schema)
			require.Error(t, err)
		})
	}
}

func TestExtractEventParamHeaders(t *testing.T) {
	t.Parallel()
	bindings := []eventParamHeaderBinding{
		{path: []string{"plain"}, header: "Plain", valueType: "string"},
		{path: []string{"empty"}, header: "Empty", valueType: "string"},
		{path: []string{"utf8"}, header: "UTF8", valueType: "string"},
		{path: []string{"b64lit"}, header: "B64Lit", valueType: "string"},
		{path: []string{"flag"}, header: "Flag", valueType: "boolean"},
		{path: []string{"floatInt"}, header: "FloatInt", valueType: "integer"},
		{path: []string{"maxSafe"}, header: "MaxSafe", valueType: "integer"},
		{path: []string{"user.id"}, header: "Dotted", valueType: "string"},
		{path: []string{"nested", "tenant"}, header: "Tenant", valueType: "string"},
		{path: []string{"missing"}, header: "Missing", valueType: "string"},
		{path: []string{"nullVal"}, header: "NullVal", valueType: "string"},
		{path: []string{"tinyFrac"}, header: "TinyFrac", valueType: "integer"},
		{path: []string{"tooHigh"}, header: "TooHigh", valueType: "integer"},
		{path: []string{"wrongType"}, header: "WrongType", valueType: "integer"},
	}

	arguments := json.RawMessage(`{
		"plain": "us-west-1",
		"empty": "",
		"utf8": "café",
		"b64lit": "=?base64?literal?=",
		"flag": true,
		"floatInt": 42.0,
		"maxSafe": 9007199254740991,
		"user.id": "u-1",
		"user": {"id": "wrong"},
		"nested": {"tenant": "acme"},
		"nullVal": null,
		"tinyFrac": 1.00000000000000001,
		"tooHigh": 9007199254740993,
		"wrongType": "42"
	}`)

	assert.Equal(t, []eventParamHeader{
		{name: "Plain", value: "us-west-1"},
		{name: "Empty", value: ""},
		{name: "UTF8", value: "=?base64?Y2Fmw6k=?="},
		{name: "B64Lit", value: "=?base64?PT9iYXNlNjQ/bGl0ZXJhbD89?="},
		{name: "Flag", value: "true"},
		{name: "FloatInt", value: "42"},
		{name: "MaxSafe", value: "9007199254740991"},
		{name: "Dotted", value: "u-1"},
		{name: "Tenant", value: "acme"},
	}, extractEventParamHeaders(arguments, bindings))

	// Duplicate intermediate object clears earlier descendants.
	dupBindings := []eventParamHeaderBinding{{path: []string{"filter", "tenant"}, header: "Tenant", valueType: "string"}}
	assert.Empty(t, extractEventParamHeaders(json.RawMessage(`{"filter":{"tenant":"a"},"filter":{}}`), dupBindings))
}

func TestNormalizeEventArgumentsAndByteCap(t *testing.T) {
	t.Parallel()
	for _, invalid := range []string{`[]`, `"str"`, `{"filter":{"tenant":"a"},"filter":{}}`, `{"a":1,"a":2}`} {
		_, err := normalizeEventArguments(json.RawMessage(invalid))
		require.Error(t, err, invalid)
	}
	for _, omitted := range []string{``, `null`, `{}`} {
		got, err := normalizeEventArguments(json.RawMessage(omitted))
		require.NoError(t, err, omitted)
		assert.Nil(t, got, omitted)
	}

	raw := `{"tinyFrac":1.00000000000000001,"bigID":9007199254740993}`
	got, err := normalizeEventArguments(json.RawMessage(raw))
	require.NoError(t, err)
	assert.Equal(t, raw, string(got))

	emptyPath := make([]string, 400)
	b := eventParamHeaderBinding{path: emptyPath, header: "H", valueType: "string"}
	assert.GreaterOrEqual(t, b.byteSize(), 400*eventParamHeaderSegmentOverhead)

	// Per-descriptor budget rejects oversized annotation sets during discovery,
	// and deep invalid diagnostics stay bounded.
	leaves := make(map[string]any, 20)
	for i := range 20 {
		leaves[string(rune('a'+i))] = map[string]any{"type": "string", "x-mcp-header": "H" + string(rune('a'+i))}
	}
	oversizedSchema := map[string]any{"type": "object", "properties": leaves}
	deepInvalid := map[string]any{"type": "number", "x-mcp-header": "Bad"}
	for range 400 {
		oversizedSchema = map[string]any{"type": "object", "properties": map[string]any{"": oversizedSchema}}
		deepInvalid = map[string]any{"type": "object", "properties": map[string]any{"nested": deepInvalid}}
	}
	_, err = parseEventParamHeaderBindingsMode(oversizedSchema, false)
	require.ErrorContains(t, err, "per-descriptor limit")
	_, err = parseEventParamHeaderBindingsMode(deepInvalid, false)
	require.Error(t, err)
	assert.Less(t, len(err.Error()), 400)

	hugeBadName := map[string]any{"type": "object", "properties": map[string]any{"r": map[string]any{"type": "string", "x-mcp-header": "bad " + strings.Repeat("x", 1000)}}}
	_, err = parseEventParamHeaderBindingsMode(hugeBadName, false)
	require.Error(t, err)
	assert.Less(t, len(err.Error()), 200)
}
