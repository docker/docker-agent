package gemini

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
	filesystem "github.com/docker/docker-agent/pkg/tools/builtin/filesystem/types"
)

func TestWriteFileSchemaPropertyOrdering(t *testing.T) {
	t.Parallel()
	tool := tools.AddDescriptionParameter([]tools.Tool{{Name: "write_file", Parameters: tools.MustSchemaFor[filesystem.WriteFileArgs](), AddDescriptionParameter: true}})[0]
	assert.Equal(t, []string{"path", "content", "description"}, wirePropertyOrder(t, tool.Parameters))
}

func TestNestedOptionalArgumentsKeepDeclarationOrder(t *testing.T) {
	t.Parallel()
	type child struct {
		Zulu  string `json:"zulu,omitempty"`
		Alpha string `json:"alpha"`
	}
	type args struct {
		Zulu  string  `json:"zulu,omitempty"`
		Alpha []child `json:"alpha"`
	}
	schema, err := ConvertParametersToSchema(tools.MustSchemaFor[args]())
	require.NoError(t, err)
	data, err := json.Marshal(schema)
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(string(data), `"properties":{"zulu":`), string(data))
	assert.NotContains(t, string(data), "x-docker-agent-property-order")
}

// wirePropertyOrder returns the top-level property names in serialized order.
func wirePropertyOrder(t *testing.T, params any) []string {
	t.Helper()
	schema, err := ConvertParametersToSchema(params)
	require.NoError(t, err)
	data, err := json.Marshal(schema)
	require.NoError(t, err)
	var wire struct {
		Properties json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(data, &wire))
	decoder := json.NewDecoder(bytes.NewReader(wire.Properties))
	_, err = decoder.Token()
	require.NoError(t, err)
	var names []string
	for decoder.More() {
		name, err := decoder.Token()
		require.NoError(t, err)
		names = append(names, name.(string))
		var skip json.RawMessage
		require.NoError(t, decoder.Decode(&skip))
	}
	return names
}
