package session

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/sqliteutil"
)

func newConcreteSQLiteStoreForCompactionTest(t *testing.T) *SQLiteSessionStore {
	t.Helper()
	db, err := sqliteutil.OpenDB(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	store, err := NewSQLiteSessionStoreFromDB(t.Context(), db)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func newInMemoryStoreForCompactionTest(t *testing.T) Store {
	t.Helper()
	return NewInMemorySessionStore()
}

func newSQLiteStoreForCompactionTest(t *testing.T) Store {
	t.Helper()
	return newConcreteSQLiteStoreForCompactionTest(t)
}

func TestPersistCompactionStoresResultingCost(t *testing.T) {
	tests := []struct {
		name  string
		store func(*testing.T) Store
	}{
		{name: "memory", store: newInMemoryStoreForCompactionTest},
		{name: "sqlite", store: newSQLiteStoreForCompactionTest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := tt.store(t)
			sess := New(WithID("cost"), WithMessages([]Item{
				NewMessageItem(&Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "prior", Cost: 1.25}}),
			}))
			// Deliberately stale legacy scalar: canonical cost comes from items.
			sess.SetTokensAndCost(100, 20, 99)
			require.NoError(t, store.AddSession(t.Context(), sess))

			require.NoError(t, store.PersistCompaction(t.Context(), sess, 7, 0, Item{Summary: "summary", Cost: 0.75}))
			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			input, output, cost := reloaded.TokensAndCost()
			assert.Equal(t, int64(7), input)
			assert.Zero(t, output)
			assert.InDelta(t, 2.0, cost, 1e-9)
			require.Len(t, reloaded.Messages, 2)
			assert.InDelta(t, 0.75, reloaded.Messages[1].Cost, 1e-9)
		})
	}
}

func TestPersistCompactionMissingRowUpsertsAcrossStores(t *testing.T) {
	tests := []struct {
		name  string
		store func(*testing.T) Store
	}{
		{name: "memory", store: newInMemoryStoreForCompactionTest},
		{name: "sqlite", store: newSQLiteStoreForCompactionTest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := tt.store(t)
			sess := New(WithID("missing"))
			sess.SetTokensAndCost(50, 10, 0.5)
			require.NoError(t, store.PersistCompaction(t.Context(), sess, 5, 0, Item{Summary: "summary", Cost: 0.25}))

			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			input, output, cost := reloaded.TokensAndCost()
			assert.Equal(t, int64(5), input)
			assert.Zero(t, output)
			assert.InDelta(t, 0.25, cost, 1e-9)
			require.Len(t, reloaded.Messages, 1)
			assert.Equal(t, "summary", reloaded.Messages[0].Summary)
		})
	}
}

func TestSQLitePersistCompactionSnapshotsConcurrentMetadata(t *testing.T) {
	store := newConcreteSQLiteStoreForCompactionTest(t)
	sess := New(WithID("race"))
	require.NoError(t, store.AddSession(t.Context(), sess))

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			sess.SetTitle("title")
			sess.SetToolsApproved(i%2 == 0)
			sess.SetSafetyPolicy(SafetyPolicy("standard"))
			sess.SetAttribute("iteration", "value")
			sess.SetPermissions(&PermissionsConfig{})
		}
	})
	for range 50 {
		err := store.PersistCompaction(t.Context(), sess, 7, 0, Item{Summary: "summary"})
		require.NoError(t, err)
	}
	wg.Wait()
}

func TestSQLitePersistCompactionRollsBackMetadataWhenSummaryInsertFails(t *testing.T) {
	store := newConcreteSQLiteStoreForCompactionTest(t)
	sess := New(WithID("rollback"))
	sess.SetTokensAndCost(100, 20, 1.25)
	require.NoError(t, store.AddSession(t.Context(), sess))
	require.NoError(t, func() error {
		_, err := store.db.ExecContext(t.Context(), `
			CREATE TRIGGER fail_compaction_summary
			BEFORE INSERT ON session_items
			WHEN NEW.item_type = 'summary'
			BEGIN
				SELECT RAISE(ABORT, 'injected summary failure');
			END`)
		return err
	}())

	err := store.PersistCompaction(t.Context(), sess, 7, 0, Item{Summary: "must roll back", Cost: 0.75})
	require.ErrorContains(t, err, "injected summary failure")

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	input, output, cost := reloaded.TokensAndCost()
	assert.Equal(t, int64(100), input)
	assert.Equal(t, int64(20), output)
	assert.InDelta(t, 1.25, cost, 1e-9)
	assert.Empty(t, reloaded.Messages)
	assert.Empty(t, sess.Messages, "live state must not mutate before transaction commit")
}

func TestCompactionSnapshotKeepsIndependentMetadata(t *testing.T) {
	t.Parallel()
	sess := New(WithID("snapshot"))
	sess.Attributes = map[string]string{"key": "value"}
	sess.AgentModelOverrides = map[string]string{"root": "model"}
	sess.CustomModelsUsed = []string{"model"}
	sess.Permissions = &PermissionsConfig{Allow: []string{"read"}}
	sess.InstructionContext = &InstructionContextState{Order: []string{"guide"}}
	sess.SetTokensAndCost(100, 20, 99)
	snapshot, _ := compactionSessionSnapshot(sess, 7, 2, Item{Cost: 0.5})
	sess.Attributes["key"] = "other"
	sess.AgentModelOverrides["root"] = "other"
	sess.CustomModelsUsed[0] = "other"
	sess.Permissions.Allow[0] = "other"
	sess.InstructionContext.Order[0] = "other"
	assert.Equal(t, "value", snapshot.Attributes["key"])
	assert.Equal(t, "model", snapshot.AgentModelOverrides["root"])
	assert.Equal(t, []string{"model"}, snapshot.CustomModelsUsed)
	require.NotNil(t, snapshot.Permissions)
	assert.Equal(t, []string{"read"}, snapshot.Permissions.Allow)
	require.NotNil(t, snapshot.InstructionContext)
	assert.Equal(t, []string{"guide"}, snapshot.InstructionContext.Order)
	assert.Equal(t, int64(7), snapshot.InputTokens)
	assert.Equal(t, int64(2), snapshot.OutputTokens)
}

func TestCompactionIDPreservedAcrossStoresCloneBranchAndJSON(t *testing.T) {
	t.Parallel()

	native := &chat.CompactionResult{
		Provider: "anthropic",
		Summary:  "native summary",
		Block:    json.RawMessage(`{"type":"compaction","content":"opaque"}`),
	}

	t.Run("sqlite persist, add summary, rewrite, and reopen", func(t *testing.T) {
		t.Parallel()
		dbPath := filepath.Join(t.TempDir(), "sessions.db")
		db, err := sqliteutil.OpenDB(t.Context(), dbPath)
		require.NoError(t, err)
		store, err := NewSQLiteSessionStoreFromDB(t.Context(), db)
		require.NoError(t, err)

		sess := New(WithID("sqlite-compaction-id"), WithMessages([]Item{
			NewMessageItem(UserMessage("before")),
		}))
		require.NoError(t, store.AddSession(t.Context(), sess))
		require.NoError(t, store.PersistCompaction(t.Context(), sess, 10, 0, Item{
			CompactionID: "cmp-persist-1",
			Summary:      "first summary",
			Compaction:   native.Clone(),
		}))
		require.NoError(t, store.AddSummary(t.Context(), sess.ID, Item{
			CompactionID: "cmp-add-2",
			Summary:      "second summary",
		}))

		reloaded, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		require.Len(t, reloaded.Messages, 3)
		assert.Equal(t, "cmp-persist-1", reloaded.Messages[1].CompactionID)
		assert.Equal(t, native, reloaded.Messages[1].Compaction)
		assert.Equal(t, "cmp-add-2", reloaded.Messages[2].CompactionID)

		// Rewrite via AddSession preserves CompactionID through addItemTx.
		rewritten := reloaded.Clone()
		rewritten.ID = "sqlite-compaction-id-rewritten"
		require.NoError(t, store.AddSession(t.Context(), rewritten))
		require.NoError(t, store.Close())

		db2, err := sqliteutil.OpenDB(t.Context(), dbPath)
		require.NoError(t, err)
		store2, err := NewSQLiteSessionStoreFromDB(t.Context(), db2)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store2.Close()) })

		for _, id := range []string{sess.ID, rewritten.ID} {
			reopened, err := store2.GetSession(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, reopened.Messages, 3)
			assert.Equal(t, "cmp-persist-1", reopened.Messages[1].CompactionID)
			assert.Equal(t, native, reopened.Messages[1].Compaction)
			assert.Equal(t, "cmp-add-2", reopened.Messages[2].CompactionID)
		}
	})

	t.Run("memory, clone, branch, and JSON round-trip", func(t *testing.T) {
		t.Parallel()
		store := NewInMemorySessionStore()
		sess := New(WithID("mem-compaction-id"), WithMessages([]Item{
			NewMessageItem(UserMessage("before")),
		}))
		require.NoError(t, store.AddSession(t.Context(), sess))
		require.NoError(t, store.PersistCompaction(t.Context(), sess, 10, 0, Item{
			CompactionID: "cmp-mem-1",
			Summary:      "memory summary",
		}))
		require.NoError(t, store.AddSummary(t.Context(), sess.ID, Item{
			CompactionID: "cmp-mem-2",
			Summary:      "added summary",
		}))

		loaded, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		require.Len(t, loaded.Messages, 3)
		assert.Equal(t, "cmp-mem-1", loaded.Messages[1].CompactionID)
		assert.Equal(t, "cmp-mem-2", loaded.Messages[2].CompactionID)

		cloned := loaded.Clone()
		assert.Equal(t, "cmp-mem-1", cloned.Messages[1].CompactionID)
		assert.Equal(t, "cmp-mem-2", cloned.Messages[2].CompactionID)

		branched, err := BranchSession(loaded, len(loaded.Messages))
		require.NoError(t, err)
		assert.Equal(t, "cmp-mem-1", branched.Messages[1].CompactionID)
		assert.Equal(t, "cmp-mem-2", branched.Messages[2].CompactionID)

		encoded, err := json.Marshal(loaded)
		require.NoError(t, err)
		var decoded Session
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		require.Len(t, decoded.Messages, 3)
		assert.Equal(t, "cmp-mem-1", decoded.Messages[1].CompactionID)
		assert.Equal(t, "cmp-mem-2", decoded.Messages[2].CompactionID)
	})
}

func TestSQLiteLegacySummaryRowsLoadWithEmptyCompactionID(t *testing.T) {
	t.Parallel()

	store := newConcreteSQLiteStoreForCompactionTest(t)
	sess := New(WithID("legacy-summaries"))
	require.NoError(t, store.AddSession(t.Context(), sess))

	nativeJSON, err := json.Marshal(&chat.CompactionResult{
		Provider: "anthropic",
		Summary:  "native legacy",
		Block:    json.RawMessage(`{"type":"compaction","content":"legacy-opaque"}`),
	})
	require.NoError(t, err)

	_, err = store.db.ExecContext(t.Context(),
		`INSERT INTO session_items (session_id, position, item_type, summary_text) VALUES (?, 0, 'summary', 'plain legacy')`,
		sess.ID)
	require.NoError(t, err)
	_, err = store.db.ExecContext(t.Context(),
		`INSERT INTO session_items (session_id, position, item_type, summary_text, message_json) VALUES (?, 1, 'summary', 'native legacy', ?)`,
		sess.ID, string(nativeJSON))
	require.NoError(t, err)

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, reloaded.Messages, 2)
	assert.Empty(t, reloaded.Messages[0].CompactionID)
	assert.Equal(t, "plain legacy", reloaded.Messages[0].Summary)
	assert.Empty(t, reloaded.Messages[1].CompactionID)
	assert.Equal(t, "native legacy", reloaded.Messages[1].Summary)
	require.NotNil(t, reloaded.Messages[1].Compaction)
	assert.Equal(t, "anthropic", reloaded.Messages[1].Compaction.Provider)
}
