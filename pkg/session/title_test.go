package session

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestTitleOrder_PreservesManualAndMonotonicVersions(t *testing.T) {
	t.Parallel()

	// Restored version-0 manual title must reject unversioned and auto updates.
	order := TitleOrder{Source: TitleSourceManual, Title: "Legacy Manual"}
	assert.False(t, order.Accept("Auto v1", 1, TitleSourceAuto))
	assert.False(t, order.Accept("Unversioned", 0, TitleSourceUnset))
	assert.True(t, order.Accept("Manual v2", 2, TitleSourceManual))
	assert.Equal(t, "Manual v2", order.Title)
	assert.Equal(t, int64(2), order.Version)

	// Lower version manual update is ignored; empty title is ignored.
	assert.False(t, order.Accept("Stale Manual v1", 1, TitleSourceManual))
	assert.False(t, order.Accept("   ", 3, TitleSourceManual))
	assert.Equal(t, "Manual v2", order.Title)

	// Auto progression rejects lower version or conflicting same-version auto.
	auto := TitleOrder{}
	assert.True(t, auto.Accept("Initial", 1, TitleSourceAuto))
	assert.False(t, auto.Accept("Conflicting", 1, TitleSourceAuto))
	assert.True(t, auto.Accept("Refined", 2, TitleSourceAuto))
	assert.False(t, auto.Accept("Delayed v1", 1, TitleSourceAuto))
	assert.False(t, auto.Accept("Unversioned", 0, TitleSourceAuto))
	assert.Equal(t, "Refined", auto.Title)
}

func TestTitleState_EligibilityAndConversationExtraction(t *testing.T) {
	t.Parallel()

	var unset TitleState
	assert.Equal(t, 1, unset.AutoTitleTurn(false))
	auto := TitleState{Title: "Initial", Source: TitleSourceAuto, Version: 1, AutoAttempts: 1}
	assert.Equal(t, 3, auto.AutoTitleTurn(true))
	assert.Zero(t, auto.AutoTitleTurn(false))
	auto.Refined = true
	assert.Zero(t, auto.AutoTitleTurn(true))
	assert.Zero(t, TitleState{AutoAttempts: MaxAutoTitleAttempts}.AutoTitleTurn(true))
	assert.Zero(t, TitleState{Source: TitleSourceManual}.AutoTitleTurn(true))

	sess := New()
	sess.AddMessage(&Message{Message: chat.Message{Role: chat.MessageRoleSystem, Content: "sys"}})
	sess.AddMessage(&Message{Message: chat.Message{Role: chat.MessageRoleUser, Content: "first request"}, Implicit: true})
	sess.AddMessage(UserMessage("real user 1"))
	sess.AddMessage(&Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "assistant reply<tool_call>{\"arguments\":\"secret\"}</tool_call>", ToolCalls: []tools.ToolCall{{ID: "1"}}}})
	sess.AddMessage(&Message{Message: chat.Message{Role: chat.MessageRoleTool, Content: "huge tool output"}})
	sess.AddMessage(&Message{Message: chat.Message{Role: chat.MessageRoleUser, MultiContent: []chat.MessagePart{
		{Type: chat.MessagePartTypeText, Text: "second request"},
		{Type: chat.MessagePartTypeImageURL},
	}}})

	msgs, turns := sess.TitleConversationMessages()
	assert.Equal(t, 2, turns)
	require.Len(t, msgs, 3)
	assert.Equal(t, "real user 1", msgs[0].Content)
	assert.Equal(t, "assistant reply", msgs[1].Content)
	assert.Empty(t, msgs[1].ToolCalls)
	assert.Equal(t, "second request", msgs[2].Content)
}

func TestTitleConversationMessages_SkipsStoredRecalls(t *testing.T) {
	t.Parallel()

	store, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "recall.db"))
	require.NoError(t, err)
	defer store.(*SQLiteSessionStore).Close()

	sess := New(WithUserMessage("fix the login bug"))
	recall := UserMessage("Background job job_1 finished with status completed.")
	recall.Message.Recall = true
	sess.AddMessage(recall)
	require.NoError(t, store.AddSession(t.Context(), sess))

	loaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	assert.True(t, loaded.GetAllMessages()[1].Message.Recall, "recall provenance must survive persistence")
	msgs, turns := loaded.TitleConversationMessages()
	assert.Equal(t, 1, turns, "a recall is not a user turn")
	require.Len(t, msgs, 1)
	assert.Equal(t, "fix the login bug", msgs[0].Content)
}

func TestStores_TitleOwnershipRefinementAndMigration(t *testing.T) {
	t.Parallel()

	runSuite := func(t *testing.T, newStore func(t *testing.T) Store, reload bool) {
		t.Helper()
		ctx := t.Context()
		store := newStore(t)

		// Two callers that loaded the same state can spend only one attempt.
		sess := New()
		require.NoError(t, store.AddSession(ctx, sess))

		sibling := sess.Clone()
		claim, applied, err := sess.ClaimAutoTitle(ctx, store, sess.TitleState())
		require.NoError(t, err)
		require.True(t, applied)
		current, ok, err := sibling.ClaimAutoTitle(ctx, store, sibling.TitleState())
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, claim, current)
		initial := claim
		st, applied, err := sess.SaveAutoTitle(ctx, store, claim, "Auto Title")
		require.NoError(t, err)
		assert.True(t, applied)
		assert.Equal(t, TitleState{Title: "Auto Title", Source: TitleSourceAuto, Version: 1, AutoAttempts: 1}, st)

		// KEEP refinement sets Refined=true without bumping Version.
		claim, applied, err = sess.ClaimAutoTitle(ctx, store, st)
		require.NoError(t, err)
		require.True(t, applied)
		st, applied, err = sess.SaveAutoTitle(ctx, store, claim, "")
		require.NoError(t, err)
		assert.True(t, applied)
		assert.Equal(t, TitleState{Title: "Auto Title", Source: TitleSourceAuto, Version: 1, AutoAttempts: 2, Refined: true}, st)

		for _, late := range []TitleState{initial, claim, st} {
			current, ok, err := sibling.SaveAutoTitle(ctx, store, late, "Too late")
			require.NoError(t, err)
			require.False(t, ok)
			require.Equal(t, st, current)
		}

		// Concurrent manual edit beats late auto title, and stale UpdateSession cannot revert it.
		staleHandle := sess.Clone()
		st, applied, err = sess.SaveManualTitle(ctx, store, "Manual Title", -1)
		require.NoError(t, err)
		assert.True(t, applied)
		assert.Equal(t, TitleSourceManual, st.Source)
		assert.Equal(t, int64(2), st.Version)

		// Delayed auto title must be rejected without changing the claim count.
		st, applied, err = staleHandle.SaveAutoTitle(ctx, store, claim, "Late Auto")
		require.NoError(t, err)
		assert.False(t, applied)
		assert.Equal(t, "Manual Title", st.Title)
		assert.Equal(t, TitleSourceManual, st.Source)
		assert.Equal(t, 2, st.AutoAttempts)

		// Stale UpdateSession must preserve manual title and version.
		staleHandle.Title = "Stale Auto"
		staleHandle.titleMeta.source = TitleSourceAuto
		staleHandle.titleMeta.version = 1
		require.NoError(t, store.UpdateSession(ctx, staleHandle))

		got, err := store.GetSession(ctx, sess.ID)
		require.NoError(t, err)
		assert.Equal(t, "Manual Title", got.TitleSnapshot())
		assert.Equal(t, TitleSourceManual, got.TitleState().Source)
		assert.Equal(t, 2, got.TitleState().AutoAttempts)

		// Conditional manual /title regeneration rejects if version moved concurrently.
		st, applied, err = sess.SaveManualTitle(ctx, store, "Regenerated", 1) // expectedVersion=1, current=2
		require.NoError(t, err)
		assert.False(t, applied)
		assert.Equal(t, "Manual Title", st.Title)

		st, applied, err = sess.SaveManualTitle(ctx, store, "Regenerated", 2)
		require.NoError(t, err)
		assert.True(t, applied)
		assert.Equal(t, "Regenerated", st.Title)
		assert.Equal(t, int64(3), st.Version)

		if reload {
			got, err = store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			assert.Equal(t, TitleState{
				Title:        "Regenerated",
				Source:       TitleSourceManual,
				Version:      3,
				AutoAttempts: 2,
				Refined:      true,
			}, got.TitleState())
		}
		require.NoError(t, store.DeleteSession(ctx, sess.ID))
		_, _, err = sess.SaveAutoTitle(ctx, store, claim, "Deleted")
		require.ErrorIs(t, err, ErrNotFound)
		_, _, err = sess.SaveManualTitle(ctx, store, "Deleted", st.Version)
		require.ErrorIs(t, err, ErrNotFound)
		_, err = store.GetSession(ctx, sess.ID)
		require.ErrorIs(t, err, ErrNotFound)

		exhausted := New()
		require.NoError(t, store.AddSession(ctx, exhausted))
		for i := range MaxAutoTitleAttempts + 1 {
			handle, err := store.GetSession(ctx, exhausted.ID)
			require.NoError(t, err)
			state, claimed, err := handle.ClaimAutoTitle(ctx, store, handle.TitleState())
			require.NoError(t, err)
			assert.Equal(t, i < MaxAutoTitleAttempts, claimed)
			assert.Equal(t, min(i+1, MaxAutoTitleAttempts), state.AutoAttempts)
		}
	}

	t.Run("InMemory", func(t *testing.T) {
		t.Parallel()
		runSuite(t, func(t *testing.T) Store {
			t.Helper()
			return NewInMemorySessionStore()
		}, false)
	})

	t.Run("SQLite", func(t *testing.T) {
		t.Parallel()
		runSuite(t, func(t *testing.T) Store {
			t.Helper()
			store, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "titles.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			return store
		}, true)
	})
}

func TestSQLiteMigration034_FreezesLegacyTitlesAsManual(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "legacy.db"))
	require.NoError(t, err)
	defer store.Close()

	sq := store.(*SQLiteSessionStore)
	_, err = sq.db.ExecContext(ctx, `
		INSERT INTO sessions (id, origin, tools_approved, safety_policy, input_tokens, output_tokens, title, title_source, cost, send_user_message, max_iterations, working_dir, created_at, starred, permissions, agent_model_overrides, custom_models_used, thinking, parent_id, instruction_context, attributes)
		VALUES
			('legacy-named', '', 0, '', 0, 0, 'Existing Legacy Title', '', 0, 0, 0, '', '2026-01-01T00:00:00Z', 0, '', '{}', '[]', 0, NULL, NULL, '{}'),
			('legacy-empty', '', 0, '', 0, 0, '   ', '', 0, 0, 0, '', '2026-01-01T00:00:00Z', 0, '', '{}', '[]', 0, NULL, NULL, '{}')
	`)
	require.NoError(t, err)

	named, err := store.GetSession(ctx, "legacy-named")
	require.NoError(t, err)
	assert.Equal(t, TitleSourceManual, named.TitleState().Source)
	assert.Equal(t, 0, named.TitleState().AutoTitleTurn(true))

	empty, err := store.GetSession(ctx, "legacy-empty")
	require.NoError(t, err)
	assert.Equal(t, TitleSourceUnset, empty.TitleState().Source)
	assert.Empty(t, strings.TrimSpace(empty.TitleSnapshot()))
	assert.Equal(t, 1, empty.TitleState().AutoTitleTurn(true))
}

func TestDerivedTitleOwnership_CloneForkBranch(t *testing.T) {
	t.Parallel()

	parent := New()
	parent.setTitleStateLocked(TitleState{Title: "Auto Parent", Source: TitleSourceAuto, Refined: true, Version: 1})

	cloned := parent.Clone()
	assert.Equal(t, parent.TitleState(), cloned.TitleState())

	branched, err := BranchSession(parent, 0)
	require.NoError(t, err)
	assert.Equal(t, TitleSourceAuto, branched.TitleState().Source)
	assert.True(t, branched.TitleState().Refined)

	parent.SetTitle("Manual Parent")
	forked, err := ForkSession(parent, 0)
	require.NoError(t, err)
	assert.Equal(t, TitleSourceManual, forked.TitleState().Source)
}
