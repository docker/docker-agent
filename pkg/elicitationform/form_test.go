package elicitationform

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var profile = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"name": map[string]any{"type": "string"},
		"age":  map[string]any{"type": "integer", "minimum": 0},
	},
	"required": []any{"name"},
}

func TestParse(t *testing.T) {
	t.Parallel()

	_, err := Parse(profile)
	require.NoError(t, err)

	for name, schema := range map[string]any{
		"not an object":    map[string]any{"type": "string"},
		"no properties":    map[string]any{"type": "object"},
		"nested object":    map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "object"}}},
		"credential field": map[string]any{"type": "object", "properties": map[string]any{"password": map[string]any{"type": "string"}}},
		"credential title": map[string]any{"type": "object", "title": "API key", "properties": map[string]any{"a": map[string]any{"type": "string"}}},
		"unknown keyword":  map[string]any{"type": "object", "properties": map[string]any{}, "$ref": "#/x"},
		"oversized":        map[string]any{"type": "object", "properties": map[string]any{}, "description": strings.Repeat("x", MaxBytes)},
	} {
		_, err := Parse(schema)
		assert.Error(t, err, name)
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	form, err := Parse(profile)
	require.NoError(t, err)

	require.NoError(t, form.Validate(map[string]any{"name": "Ada", "age": 36}))
	require.NoError(t, form.Validate(map[string]any{"name": "Ada"}))

	for name, content := range map[string]map[string]any{
		"missing required": {"age": 36},
		"wrong type":       {"name": 1},
		"below minimum":    {"name": "Ada", "age": -1},
		"undeclared field": {"name": "Ada", "token": "x"},
		"oversized":        {"name": strings.Repeat("x", MaxBytes)},
	} {
		assert.Error(t, form.Validate(content), name)
	}
}

func TestValidURL(t *testing.T) {
	t.Parallel()

	assert.True(t, ValidURL("https://example.com/consent"))
	assert.True(t, ValidURL("http://localhost:8080/cb"))
	for _, raw := range []string{"", "/relative", "javascript:alert(1)", "file:///etc/passwd", "https://user:pw@example.com", "https://"} {
		assert.False(t, ValidURL(raw), raw)
	}
}

func TestOAuthFlow(t *testing.T) {
	t.Parallel()

	assert.True(t, OAuthFlow(map[string]any{"docker-agent/type": "oauth_flow"}))
	assert.True(t, OAuthFlow(map[string]any{"docker-agent/type": "oauth_client_credentials"}))
	assert.False(t, OAuthFlow(map[string]any{"docker-agent/type": "form"}))
	assert.False(t, OAuthFlow(nil))
}

func TestCredentialField(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"password", "API_KEY", "access-token", "token", "Credit Card"} {
		assert.True(t, CredentialField(name), name)
	}
	for _, name := range []string{"name", "email", "tokens_used"} {
		assert.False(t, CredentialField(name), name)
	}
}

func TestSafeNumbers(t *testing.T) {
	t.Parallel()

	assert.True(t, SafeNumbers([]byte(`{"a":1,"b":2.5}`)))
	assert.False(t, SafeNumbers([]byte(`{"a":12345678901234567890123}`)))
}
