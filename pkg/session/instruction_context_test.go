package session

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstructionContextUnavailableReadKeepsCurrentValue(t *testing.T) {
	t.Parallel()
	sess := New()
	sess.PrepareInstructionContext([]InstructionSource{{Key: "core/value", Content: "known", Available: true}})

	assert.False(t, sess.PrepareInstructionContext([]InstructionSource{{Key: "core/value", Available: false}}))
	assert.Equal(t, "known", sess.InstructionContext.Current["core/value"].Content)
	assert.Empty(t, sess.InstructionContext.Updates)
}

func TestInstructionContextPersistsInSQLite(t *testing.T) {
	t.Parallel()
	store, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	sess := New(WithID("instruction-context"))
	sess.PrepareInstructionContext([]InstructionSource{{Key: "core/value", Content: "old", Available: true}})
	sess.AddMessage(UserMessage("hello"))
	sess.PrepareInstructionContext([]InstructionSource{{Key: "core/value", Content: "new", Available: true}})
	require.NoError(t, store.AddSession(t.Context(), sess))

	loaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotNil(t, loaded.InstructionContext)
	assert.Equal(t, "old", loaded.InstructionContext.Initial["core/value"].Content)
	assert.Equal(t, "new", loaded.InstructionContext.Current["core/value"].Content)
	require.Len(t, loaded.InstructionContext.Updates, 1)
	assert.Equal(t, 1, loaded.InstructionContext.Updates[0].Position)
}

func TestInstructionContextEmptySnapshotReloadAllowsLaterUpdates(t *testing.T) {
	t.Parallel()
	store, err := newSQLiteStoreForTest(t, filepath.Join(t.TempDir(), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	sess := New(WithID("empty-instruction-context"))
	require.True(t, sess.PrepareInstructionContext([]InstructionSource{{Key: "hooks/session-start", Available: true}}))
	require.NoError(t, store.AddSession(t.Context(), sess))

	loaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotNil(t, loaded.InstructionContext)

	changed := loaded.PrepareInstructionContext([]InstructionSource{{
		Key:       "core/agents",
		Label:     "AGENTS.md",
		Content:   "Follow repo rules.",
		Available: true,
	}})
	require.True(t, changed)
	assert.Equal(t, "Follow repo rules.", loaded.InstructionContext.Current["core/agents"].Content)
	require.Len(t, loaded.InstructionContext.Updates, 1)

	// Also guard against a nil map on an already-constructed state.
	loaded.InstructionContext.Current = nil
	loaded.InstructionContext.Initial = nil
	changed = loaded.PrepareInstructionContext([]InstructionSource{{
		Key:       "core/skills",
		Label:     "skills",
		Content:   "New skill.",
		Available: true,
	}})
	require.True(t, changed)
	assert.Equal(t, "New skill.", loaded.InstructionContext.Current["core/skills"].Content)
}
