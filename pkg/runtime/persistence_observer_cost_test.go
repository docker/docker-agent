package runtime

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

func TestPersistenceObserverKeepsCostWhenSessionIsStored(t *testing.T) {
	t.Parallel()

	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(t.Context(), sess))
	obs := newPersistenceObserver(store)

	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "answer", Cost: 0.5}))
	obs.OnEvent(t.Context(), sess, NewTokenUsageEvent(sess.ID, "root", SessionUsage(sess, 0)))
	require.NoError(t, store.UpdateSession(t.Context(), sess))

	row, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	_, _, cost := row.TokensAndCost()
	assert.InDelta(t, 0.5, cost, 1e-9)
}

func TestPersistenceObserverKeepsSubSessionCostAfterCompaction(t *testing.T) {
	t.Parallel()

	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(t.Context(), sess))
	obs := newPersistenceObserver(store)

	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "answer", Cost: 0.5}))
	sub := session.New()
	sub.AddMessage(session.NewAgentMessage("child", &chat.Message{Role: chat.MessageRoleAssistant, Content: "done", Cost: 2}))
	sess.AddLiveSubSession(sub)
	require.NoError(t, store.PersistCompaction(t.Context(), sess, 10, 0, session.Item{Summary: "summary", Cost: 0.25}))
	obs.OnEvent(t.Context(), sess, NewTokenUsageEvent(sess.ID, "root", SessionUsage(sess, 0)))

	storedCost := func() float64 {
		row, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		_, _, cost := row.TokensAndCost()
		return cost
	}
	assert.InDelta(t, 2.75, storedCost(), 1e-9, "after observed compaction")

	require.NoError(t, store.UpdateSession(t.Context(), sess))
	assert.InDelta(t, 2.75, storedCost(), 1e-9, "after UpdateSession")
}
