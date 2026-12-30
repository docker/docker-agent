package session

import (
	"encoding/json"
	"path/filepath"
	"sync"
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

func TestPreserveStoreMetadataFrom_PriorSafetyPolicyAndTurnUpdate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Stored policy matches live policy with empty SQLite PriorSafetyPolicy -> keep toggle memory.
	live := New(WithSafetyPolicy(SafetyPolicyStrict))
	live.ToggleYolo()
	live.ClearDirtyState()

	fromSQLite := New(WithSafetyPolicy(SafetyPolicyAutonomous))
	live.PreserveStoreMetadataFrom(fromSQLite)
	assert.Equal(t, SafetyPolicyStrict, live.GetPriorSafetyPolicy())

	// Stored policy actually changed concurrently -> clear stale toggle memory.
	concurrentChange := New(WithSafetyPolicy(SafetyPolicyBalanced))
	live.PreserveStoreMetadataFrom(concurrentChange)
	assert.Empty(t, live.GetPriorSafetyPolicy())
	assert.Equal(t, SafetyPolicyBalanced, live.GetSafetyPolicy())

	// UpdateTurnSession preserves Starred and untouched host attributes across stores.
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sqlStore, err := newSQLiteStoreForTest(t, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlStore.(*SQLiteSessionStore).Close()) })

	for _, tc := range []struct {
		name  string
		store Store
	}{
		{name: "in-memory", store: NewInMemorySessionStore()},
		{name: "sqlite", store: sqlStore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			updater, ok := tc.store.(TurnSessionUpdater)
			require.True(t, ok)

			base := New(
				WithOrigin(OriginAGUI),
				WithAttributes(map[string]string{"daw.host": "keep"}),
			)
			require.NoError(t, tc.store.AddSession(ctx, base))

			staleCaller := base.Clone()
			staleCaller.ClearDirtyState()

			// Concurrent star + external host attribute update on store after caller read.
			require.NoError(t, tc.store.SetSessionStarred(ctx, base.ID, true))
			base.SetAttribute("daw.extra", "fresh")
			require.NoError(t, tc.store.UpdateSession(ctx, base))
			require.NoError(t, tc.store.SetSessionStarred(ctx, base.ID, true))

			staleCaller.SetAttribute("ag-ui.batches", "b1")
			staleCaller.SetToolsetState("root", "deferred", `[{"name":"t1"}]`)
			require.NoError(t, updater.UpdateTurnSession(ctx, staleCaller, true))

			reloaded, err := tc.store.GetSession(ctx, base.ID)
			require.NoError(t, err)
			assert.True(t, reloaded.Starred)
			assert.Equal(t, "keep", reloaded.Attributes["daw.host"])
			assert.Equal(t, "fresh", reloaded.Attributes["daw.extra"])
			assert.Equal(t, "b1", reloaded.Attributes["ag-ui.batches"])
			assert.JSONEq(t, `[{"name":"t1"}]`, reloaded.Attributes[ToolsetAttributeKey("root", "deferred")])
		})
	}

	// InMemory UpdateTurnSession must preserve PriorSafetyPolicy, MaxIterations,
	// HideToolResults, and attached files (matching SQLite storeSnapshotLocked
	// schema parity, while keeping live session fields untouched).
	mem := NewInMemorySessionStore()
	liveMem := New(
		WithSafetyPolicy(SafetyPolicyStrict),
		WithMaxIterations(9),
		WithHideToolResults(true),
		WithAttachedFiles([]string{"/tmp/a.txt", "/tmp/b.txt"}),
	)
	liveMem.ToggleYolo()
	require.NoError(t, mem.AddSession(ctx, liveMem))
	require.NoError(t, UpdateTurnMetadata(ctx, mem, liveMem, false))

	gotMem, err := mem.GetSession(ctx, liveMem.ID)
	require.NoError(t, err)
	assert.Equal(t, SafetyPolicyStrict, gotMem.GetPriorSafetyPolicy())
	assert.Equal(t, 9, gotMem.MaxIterations)
	assert.True(t, gotMem.HideToolResults)
	assert.Equal(t, []string{"/tmp/a.txt", "/tmp/b.txt"}, gotMem.AttachedFilesSnapshot())

	// Cross-store parity when dirtyToolsApproved=true updates a session with unset safety policy.
	dbPath2 := filepath.Join(t.TempDir(), "parity.db")
	sqlStore2, err := newSQLiteStoreForTest(t, dbPath2)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlStore2.(*SQLiteSessionStore).Close()) })
	for _, tc := range []struct {
		name  string
		store Store
	}{
		{name: "in-memory-promote", store: NewInMemorySessionStore()},
		{name: "sqlite-promote", store: sqlStore2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := New()
			require.NoError(t, tc.store.AddSession(ctx, base))
			stale := base.Clone()
			stale.ClearDirtyState()
			WithToolsApproved(true)(stale)
			require.NoError(t, UpdateTurnMetadata(ctx, tc.store, stale, false))
			loaded, err := tc.store.GetSession(ctx, base.ID)
			require.NoError(t, err)
			assert.Equal(t, SafetyPolicyAutonomous, loaded.GetSafetyPolicy())
			assert.True(t, loaded.ToolsApproved)
		})
	}
}

func TestClearDirtyStateUpTo_PreservesPostSnapshotMutations(t *testing.T) {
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
			require.NoError(t, tc.store.AddSession(ctx, sess))

			sess.SetAttribute("k1", "v1")
			sess.SetSafetyPolicy(SafetyPolicyStrict)

			updater, ok := tc.store.(turnSessionGenUpdater)
			require.True(t, ok)
			snapGen, didSaveToolset, err := updater.updateTurnSession(ctx, sess, false, false)
			require.NoError(t, err)

			// Simulate concurrent host/turn mutations landing after snapshotting
			// and before clearDirtyStateUpTo runs.
			sess.SetAttribute("k1", "v1-updated")
			sess.SetAttribute("k2", "v2")
			sess.SetPermissions(&PermissionsConfig{Allow: []string{"bash"}})

			sess.clearDirtyStateUpTo(snapGen, didSaveToolset)

			// Post-snapshot dirty markers remain intact, while SafetyPolicy (at snapGen) cleared.
			_, hasK1 := sess.dirtyAttrs["k1"]
			_, hasK2 := sess.dirtyAttrs["k2"]
			assert.True(t, hasK1, "re-dirtied attribute k1 after snapshot must stay dirty")
			assert.True(t, hasK2, "new attribute k2 after snapshot must stay dirty")
			assert.Equal(t, dirtyPermissions, sess.dirtyFields, "only post-snapshot dirty fields must stay dirty")

			// A store merge onto sess picks up the store's newer SafetyPolicy (cleared
			// at snapGen) while keeping k1-updated, k2, and Permissions (post-snapshot dirty).
			freshStore, err := tc.store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			freshStore.SetSafetyPolicy(SafetyPolicyAutonomous)

			sess.PreserveStoreMetadataFrom(freshStore)
			assert.Equal(t, "v1-updated", sess.AttributesSnapshot()["k1"])
			assert.Equal(t, "v2", sess.AttributesSnapshot()["k2"])
			assert.Equal(t, []string{"bash"}, sess.ClonePermissions().Allow)
			assert.Equal(t, SafetyPolicyAutonomous, sess.GetSafetyPolicy())

			// Race smoke check for concurrent UpdateTurnMetadata and mutations.
			var wg sync.WaitGroup
			wg.Go(func() {
				for range 20 {
					_ = UpdateTurnMetadata(ctx, tc.store, sess, false)
				}
			})
			wg.Go(func() {
				for range 20 {
					sess.SetAttribute("race_attr", "v")
				}
			})
			wg.Wait()
		})
	}
}

func TestRollbackTurnMetadata_ResetsDiscardedStepState(t *testing.T) {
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
			stored := New(WithUserMessage("hi"))
			stored.SetAttribute("host.note", "keep-me")
			stored.ClearDirtyState()
			stored.SetUsage(120, 45)
			stored.Cost = 0.25
			stored.PrepareInstructionContext([]InstructionSource{{Key: "core/agents", Content: "step-2 instructions", Available: true}})
			require.NoError(t, tc.store.AddSession(ctx, stored))
			require.NoError(t, tc.store.SetSessionStarred(ctx, stored.ID, true))

			// Checkpoint-restored session had lower usage, zero cost, and nil InstructionContext.
			rolledBack := New(WithUserMessage("hi"))
			rolledBack.ID = stored.ID
			rolledBack.Origin = stored.Origin
			rolledBack.SetUsage(10, 5)
			rolledBack.Cost = 0
			rolledBack.InstructionContext = nil
			rolledBack.SetToolsetState("root", "deferred", `[{"name":"kept"}]`)

			require.NoError(t, RollbackTurnMetadata(ctx, tc.store, rolledBack, true))

			reloaded, err := tc.store.GetSession(ctx, stored.ID)
			require.NoError(t, err)
			assert.True(t, reloaded.Starred, "rollback must preserve Starred")
			assert.Equal(t, "keep-me", reloaded.AttributesSnapshot()["host.note"], "rollback must preserve host attributes")
			inTok, outTok := reloaded.Usage()
			assert.Equal(t, int64(10), inTok)
			assert.Equal(t, int64(5), outTok)
			assert.InDelta(t, 0.0, reloaded.Cost, 1e-9)
			assert.Nil(t, reloaded.InstructionContext, "rollback must clear step-2 InstructionContext when checkpoint had nil")
			assert.JSONEq(t, `[{"name":"kept"}]`, reloaded.AttributesSnapshot()[ToolsetAttributeKey("root", "deferred")])
		})
	}
}

func TestUpdateTurnMetadata_PreservesAttachedFileAdditionAndDirtyToolset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	mem := NewInMemorySessionStore()
	base := New(WithUserMessage("hi"))
	require.NoError(t, mem.AddSession(ctx, base))

	stale := base.Clone()
	stale.ClearDirtyState()
	stale.AddAttachedFile("/tmp/report.txt")
	require.NoError(t, UpdateTurnMetadata(ctx, mem, stale, false))

	reloadedMem, err := mem.GetSession(ctx, base.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"/tmp/report.txt"}, reloadedMem.AttachedFilesSnapshot(),
		"AddAttachedFile must mark dirtyAttachedFiles so InMemory UpdateTurnSession persists it")

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sqlStore, err := newSQLiteStoreForTest(t, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlStore.(*SQLiteSessionStore).Close()) })

	sess := New(WithUserMessage("hi"))
	require.NoError(t, sqlStore.AddSession(ctx, sess))
	sess.ClearDirtyState()

	sess.SetToolsetState("root", "deferred", `[{"name":"activated_tool"}]`)
	require.NoError(t, UpdateTurnMetadata(ctx, sqlStore, sess, false))
	assert.True(t, sess.hasDirtyToolset(), "UpdateTurnMetadata(..., saveToolset=false) must not clear dirtyToolset")

	runs := sqlStore.(RunStore)
	require.NoError(t, runs.BeginRun(ctx, sess, nil, []byte(`{"version":1,"phase":"starting"}`)))
	assert.False(t, sess.hasDirtyToolset(), "BeginRun must persist and clear dirtyToolset")

	reloadedSQL, err := sqlStore.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"name":"activated_tool"}]`, reloadedSQL.AttributesSnapshot()[ToolsetAttributeKey("root", "deferred")])
}
