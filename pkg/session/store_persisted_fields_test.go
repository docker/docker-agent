package session

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionPersistedFieldsOf_Defaults(t *testing.T) {
	t.Parallel()
	got, err := sessionPersistedFieldsOf(&Session{ID: "x"})
	require.NoError(t, err)

	assert.Empty(t, got.PermissionsJSON, "nil permissions should serialise to empty string")
	assert.Equal(t, "{}", got.AttributesJSON, "nil attributes should default to {}")
	assert.Equal(t, "{}", got.AgentModelOverridesJSON, "nil overrides should default to {}")
	assert.Equal(t, "[]", got.CustomModelsUsedJSON, "nil models should default to []")
	assert.Nil(t, got.ParentID, "empty parent_id must encode as SQL NULL")
}

func TestSessionPersistedFieldsOf_PopulatedValues(t *testing.T) {
	t.Parallel()
	session := &Session{
		ID:       "x",
		ParentID: "parent-1",
		Permissions: &PermissionsConfig{
			Allow: []string{"shell"},
		},
		Attributes:          map[string]string{"daw.workspace_path": "/workspace"},
		AgentModelOverrides: map[string]string{"root": "openai/gpt-5"},
		CustomModelsUsed:    []string{"openai/gpt-5"},
	}

	got, err := sessionPersistedFieldsOf(session)
	require.NoError(t, err)

	assert.JSONEq(t, `{"allow":["shell"]}`, got.PermissionsJSON)
	assert.JSONEq(t, `{"daw.workspace_path":"/workspace"}`, got.AttributesJSON)
	assert.JSONEq(t, `{"root":"openai/gpt-5"}`, got.AgentModelOverridesJSON)
	assert.JSONEq(t, `["openai/gpt-5"]`, got.CustomModelsUsedJSON)
	assert.Equal(t, "parent-1", got.ParentID)
}

func TestSessionPersistedFieldsOf_EmptyMapsAndSlicesUseDefaults(t *testing.T) {
	t.Parallel()
	// len() == 0 for non-nil empty values must take the default branch
	// because JSON encoding "{}" / "[]" matches what the schema expects.
	got, err := sessionPersistedFieldsOf(&Session{
		Attributes:          map[string]string{},
		AgentModelOverrides: map[string]string{},
		CustomModelsUsed:    []string{},
	})
	require.NoError(t, err)
	assert.Equal(t, "{}", got.AttributesJSON)
	assert.Equal(t, "{}", got.AgentModelOverridesJSON)
	assert.Equal(t, "[]", got.CustomModelsUsedJSON)
}

func TestSessionRowArgs_MatchesColumnsAndPlaceholders(t *testing.T) {
	t.Parallel()

	columns := strings.Split(sessionSelectColumns, ",")
	placeholders := strings.Split(sessionInsertPlaceholders, ",")
	require.Len(t, placeholders, len(columns), "placeholder count must match sessionSelectColumns")

	snapshot := &Session{
		ID:        "sess-1",
		Origin:    "cli",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	fields, err := sessionPersistedFieldsOf(snapshot)
	require.NoError(t, err)

	args := sessionRowArgs(snapshot, fields)
	assert.Len(t, args, len(columns), "sessionRowArgs length must match sessionSelectColumns")
	assert.Equal(t, "sess-1", args[0])
	assert.Equal(t, "cli", args[1])
	assert.Equal(t, "2026-01-02T03:04:05Z", args[15])
}
