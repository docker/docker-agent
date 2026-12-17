package session

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentToolsetAttributeKeys_DotNameIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sqlStore, err := newSQLiteStoreForTest(t, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlStore.(*SQLiteSessionStore).Close()) })

	stores := []struct {
		name  string
		store Store
	}{
		{name: "in-memory", store: NewInMemorySessionStore()},
		{name: "sqlite", store: sqlStore},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := New(WithUserMessage("hi"))
			sess.SetToolsetState("ops", "deferred", `[{"name":"ops_tool"}]`)
			sess.SetToolsetState("ops.k8s", "deferred", `[{"name":"k8s_tool"}]`)
			require.NoError(t, tc.store.AddSession(ctx, sess))

			// Prefix collision check: "ops" keys must never match "ops.k8s".
			assert.False(t, IsAgentToolsetAttributeKey(ToolsetAttributeKey("ops.k8s", "deferred"), "ops"))
			assert.False(t, IsAgentToolsetAttributeKey(ToolsetHistoryAttributeKey("ops.k8s", "deferred"), "ops"))

			_, opsAttrs := sess.AgentToolsetStateSnapshot("ops")
			assert.Contains(t, opsAttrs, ToolsetAttributeKey("ops", "deferred"))
			assert.NotContains(t, opsAttrs, ToolsetAttributeKey("ops.k8s", "deferred"))

			// Updating "ops" must leave "ops.k8s" intact in the backing store.
			updater := tc.store.(ToolsetAttributeUpdater)
			opsAttrs[ToolsetAttributeKey("ops", "deferred")] = `[{"name":"ops_tool_v2"}]`
			require.NoError(t, updater.UpdateAgentToolsetAttributes(ctx, sess.ID, sess.Origin, "ops", opsAttrs))

			loaded, err := tc.store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.JSONEq(t, `[{"name":"ops_tool_v2"}]`, loaded.Attributes[ToolsetAttributeKey("ops", "deferred")])
			assert.JSONEq(t, `[{"name":"k8s_tool"}]`, loaded.Attributes[ToolsetAttributeKey("ops.k8s", "deferred")])
		})
	}
}
