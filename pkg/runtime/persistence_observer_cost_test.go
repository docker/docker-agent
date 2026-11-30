package runtime

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

func TestPersistenceObserver_SessionSavePreservesCost(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, err := sqlitestore.New(ctx, filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()

	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(ctx, sess))
	obs := newPersistenceObserver(store)

	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{
		Role: chat.MessageRoleAssistant, Content: "answer", Cost: 0.5,
	}))
	obs.OnEvent(ctx, sess, NewTokenUsageEvent(sess.ID, "root", SessionUsage(sess, 0)))

	reloaded, err := store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	_, _, cost := reloaded.TokensAndCost()
	require.InDelta(t, 0.5, cost, 1e-9)

	require.NoError(t, store.UpdateSession(ctx, sess))
	reloaded, err = store.GetSession(ctx, sess.ID)
	require.NoError(t, err)
	_, _, cost = reloaded.TokensAndCost()
	require.InDelta(t, 0.5, cost, 1e-9)

	summaries, err := store.GetSessionSummaries(ctx)
	require.NoError(t, err)
	require.Len(t, summaries, 1)
	require.InDelta(t, 0.5, summaries[0].Cost, 1e-9)
}
