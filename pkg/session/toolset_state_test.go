package session

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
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

func TestMergeToolsetHistoryFrom_AuthoritativeTieBreakOnEqualAt(t *testing.T) {
	t.Parallel()

	histKey := ToolsetHistoryAttributeKey("root", "deferred")
	stateKey := ToolsetAttributeKey("root", "deferred")

	m2 := &Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "m2", MessageID: "m2-id"}}
	fresh := New(WithUserMessage("m1"))
	fresh.AddMessage(m2)
	fresh.Attributes = map[string]string{
		stateKey: `[{"name":"fresh_tool"}]`,
	}
	freshHist, err := json.Marshal([]ToolsetHistoryEntry{
		{
			At:          2,
			AnchorMsgID: "m2-id",
			AnchorOccur: 1,
			AfterAnchor: 0,
			State:       `[{"name":"fresh_tool"}]`,
		},
	})
	require.NoError(t, err)
	fresh.Attributes[histKey] = string(freshHist)

	stale := New(WithUserMessage("m1"))
	stale.AddMessage(m2)
	staleHist, err := json.Marshal([]ToolsetHistoryEntry{
		{
			At:    1,
			State: `[{"name":"early_tool"}]`,
		},
		{
			At:    2,
			State: `[{"name":"stale_tool"}]`,
		},
	})
	require.NoError(t, err)
	stale.Attributes = map[string]string{
		stateKey: `[{"name":"stale_tool"}]`,
		histKey:  string(staleHist),
	}

	fresh.MergeToolsetHistoryFrom(stale)

	forkAt2, err := ForkSession(fresh, 2)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"fresh_tool"}]`, forkAt2.Attributes[stateKey],
		"fresh entry at equal At must win over stale different-anchor entry")

	forkAt1, err := ForkSession(fresh, 1)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"early_tool"}]`, forkAt1.Attributes[stateKey],
		"earlier distinct-At entry from other session must still be preserved")
}

// Concurrent mutations to SafetyPolicy, ToolsApproved, Permissions, and
// AgentModelOverrides while BranchSession/ForkSession copies metadata must
// be race-free under -race (copySessionMetadata locking).
func TestBranchSession_ConcurrentMetadataMutationsNoRace(t *testing.T) {
	t.Parallel()

	sess := New(WithUserMessage("hello"))
	sess.SetToolsetState("root", "deferred", `[{"name":"t1"}]`)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 40 {
			sess.SetSafetyPolicy(SafetyPolicyBalanced)
			sess.ToggleYolo()
			sess.AppendPermissionAllow("bash")
			sess.SetAgentModelOverride("root", "openai/gpt-4o")
			sess.SetAttribute("daw.k", "v")
		}
	}()

	for range 20 {
		forked, err := ForkSession(sess, 1)
		require.NoError(t, err)
		assert.JSONEq(t, `[{"name":"t1"}]`, forked.Attributes[ToolsetAttributeKey("root", "deferred")])
	}
	<-done
}

func TestOptsDirtyTrackingAndCloneRouteAgent(t *testing.T) {
	t.Parallel()

	fresh := New(
		WithToolsApproved(true),
		WithSafetyPolicy(SafetyPolicyAutonomous),
		WithPermissions(&PermissionsConfig{Allow: []string{"bash"}}),
		WithAttributes(map[string]string{"store.only": "from-store", "custom": "old"}),
	)

	caller := New(
		WithSafetyPolicy(SafetyPolicyBalanced),
		WithToolsApproved(false),
		WithPermissions(&PermissionsConfig{Deny: []string{"rm"}}),
		WithAttributes(map[string]string{"custom": "new"}),
	)
	caller.SetRouteAgent("worker")

	cloned := caller.Clone()
	assert.Equal(t, "worker", cloned.RouteAgent())

	cloned.PreserveStoreMetadataFrom(fresh)
	assert.Equal(t, SafetyPolicyBalanced, cloned.SafetyPolicy)
	assert.False(t, cloned.ToolsApproved)
	require.NotNil(t, cloned.Permissions)
	assert.Equal(t, []string{"rm"}, cloned.Permissions.Deny)
	assert.Equal(t, "new", cloned.Attributes["custom"])
	assert.Equal(t, "from-store", cloned.Attributes["store.only"])
}
