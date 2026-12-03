// Package elicitationform checks the elicitation requests a protocol server
// forwards to its client, and the answers the client sends back: a flat MCP
// form schema without credential fields, and http(s) URLs.
package elicitationform

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// MaxBytes bounds an elicitation request or answer.
const MaxBytes = 256 << 10

// Form is a validated form schema.
type Form struct {
	// Raw is the schema as JSON, for typed decoding.
	Raw      []byte
	Schema   map[string]any
	resolved *jsonschema.Resolved
}

// Parse validates input as an MCP form schema: a flat object of primitive
// fields, none of which asks for a credential.
func Parse(input any) (*Form, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxBytes || !SafeNumbers(data) {
		return nil, errors.New("unsupported elicitation schema")
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, err
	}
	if SensitiveLabels(schema) || schema["type"] != "object" || !onlySchemaKeys(schema, "type", "properties", "required", "title", "description") {
		return nil, errors.New("unsupported form schema")
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil, errors.New("missing form properties")
	}
	for name, value := range properties {
		field, ok := value.(map[string]any)
		if !ok || CredentialField(name) || !supportedField(field) {
			return nil, errors.New("unsupported form field")
		}
	}
	var parsed jsonschema.Schema
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	resolved, err := parsed.Resolve(nil)
	if err != nil {
		return nil, err
	}
	return &Form{Raw: data, Schema: schema, resolved: resolved}, nil
}

// Validate checks an answer against the form. Only declared fields pass: no
// extra client data reaches the tool.
func (f *Form) Validate(content map[string]any) error {
	if err := f.resolved.Validate(content); err != nil {
		return err
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		return err
	}
	if len(encoded) > MaxBytes || !SafeNumbers(encoded) {
		return errors.New("unsupported content")
	}
	properties, _ := f.Schema["properties"].(map[string]any)
	for key := range content {
		if _, ok := properties[key]; !ok {
			return fmt.Errorf("unknown field %q", key)
		}
	}
	return nil
}

// ValidURL reports whether a URL elicitation may be shown to the user.
func ValidURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil && (u.Scheme == "https" || u.Scheme == "http")
}

// OAuthFlow reports whether meta marks an elicitation of the MCP OAuth flow,
// which carries credentials.
func OAuthFlow(meta map[string]any) bool {
	switch meta["docker-agent/type"] {
	case "oauth_flow", "oauth_client_credentials":
		return true
	}
	return false
}

// SafeNumbers reports whether every number in data survives a float64 round trip.
func SafeNumbers(data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	for {
		token, err := dec.Token()
		if err != nil {
			return errors.Is(err, io.EOF)
		}
		if n, ok := token.(json.Number); ok {
			value, err := n.Float64()
			if err != nil || math.Abs(value) >= 1<<53 || math.IsNaN(value) || math.IsInf(value, 0) {
				return false
			}
			original, ok := boundedJSONNumber(n.String())
			roundtrip, valid := boundedJSONNumber(strconv.FormatFloat(value, 'g', -1, 64))
			if !ok || !valid || original.Cmp(roundtrip) != 0 {
				return false
			}
		}
	}
}

// CredentialField reports whether a field name or label asks for a credential.
func CredentialField(name string) bool {
	normalized := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(name))
	for _, term := range []string{"password", "passwd", "secret", "apikey", "accesstoken", "refreshtoken", "privatekey", "recoverycode", "creditcard", "payment", "credential", "bearertoken"} {
		if strings.Contains(normalized, term) {
			return true
		}
	}
	return normalized == "token"
}

// SensitiveLabels reports whether the labels of a schema node ask for a credential.
func SensitiveLabels(schema map[string]any) bool {
	for _, key := range []string{"title", "description", "cagent/title"} {
		if text, ok := schema[key].(string); ok && CredentialField(text) {
			return true
		}
	}
	return false
}

func onlySchemaKeys(schema map[string]any, keys ...string) bool {
	for key := range schema {
		if !slices.Contains(keys, key) {
			return false
		}
	}
	return true
}

func supportedField(field map[string]any) bool {
	if SensitiveLabels(field) {
		return false
	}
	switch field["type"] {
	case "string":
		if !onlySchemaKeys(field, "type", "title", "description", "default", "minLength", "maxLength", "pattern", "format", "enum", "oneOf") {
			return false
		}
		if format, ok := field["format"]; ok && format != "email" && format != "uri" && format != "date" && format != "date-time" {
			return false
		}
		if _, exists := field["enum"]; exists {
			if _, combined := field["oneOf"]; combined {
				return false
			}
			return stringEnum(field["enum"])
		}
		if choices, exists := field["oneOf"]; exists {
			return titledEnum(choices)
		}
		return true
	case "number", "integer":
		return onlySchemaKeys(field, "type", "title", "description", "default", "minimum", "maximum")
	case "boolean":
		return onlySchemaKeys(field, "type", "title", "description", "default")
	case "array":
		if !onlySchemaKeys(field, "type", "title", "description", "default", "items", "minItems", "maxItems") {
			return false
		}
		items, ok := field["items"].(map[string]any)
		if !ok {
			return false
		}
		if onlySchemaKeys(items, "type", "enum") && items["type"] == "string" {
			return stringEnum(items["enum"])
		}
		return onlySchemaKeys(items, "anyOf") && titledEnum(items["anyOf"])
	default:
		return false
	}
}

func stringEnum(value any) bool {
	values, ok := value.([]any)
	if !ok || len(values) == 0 {
		return false
	}
	for _, v := range values {
		if _, ok := v.(string); !ok {
			return false
		}
	}
	return true
}

func titledEnum(value any) bool {
	choices, ok := value.([]any)
	if !ok || len(choices) == 0 {
		return false
	}
	for _, choice := range choices {
		item, ok := choice.(map[string]any)
		if !ok || SensitiveLabels(item) || !onlySchemaKeys(item, "const", "title", "description") {
			return false
		}
		if _, ok := item["const"].(string); !ok {
			return false
		}
		if _, ok := item["title"].(string); !ok {
			return false
		}
	}
	return true
}

func boundedJSONNumber(value string) (*big.Rat, bool) {
	if len(value) > 256 {
		return nil, false
	}
	if i := strings.IndexAny(value, "eE"); i >= 0 {
		exponent, err := strconv.Atoi(value[i+1:])
		if err != nil || exponent < -512 || exponent > 512 {
			return nil, false
		}
	}
	return new(big.Rat).SetString(value)
}
