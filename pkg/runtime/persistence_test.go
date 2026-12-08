package runtime

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

func TestStoreUsageKeepsSubSessionCostAfterCompaction(t *testing.T) {
	t.Parallel()

	store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	r := &LocalRuntime{sessionStore: store, now: time.Now}

	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(t.Context(), sess))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "answer", Cost: 0.5}))
	sub := session.New()
	sub.AddMessage(session.NewAgentMessage("child", &chat.Message{Role: chat.MessageRoleAssistant, Content: "done", Cost: 2}))
	sess.AddLiveSubSession(sub)
	require.NoError(t, store.PersistCompaction(t.Context(), sess, 10, 0, session.Item{Summary: "summary", Cost: 0.25}))
	r.storeUsage(t.Context(), sess)

	storedCost := func() float64 {
		row, err := store.GetSession(t.Context(), sess.ID)
		require.NoError(t, err)
		_, _, cost := row.TokensAndCost()
		return cost
	}
	assert.InDelta(t, 2.75, storedCost(), 1e-9, "after compaction")

	require.NoError(t, store.UpdateSession(t.Context(), sess))
	assert.InDelta(t, 2.75, storedCost(), 1e-9, "after UpdateSession")
}

func TestEmitErrorPersistsErrorItem(t *testing.T) {
	t.Parallel()

	store := session.NewInMemorySessionStore()
	r := &LocalRuntime{sessionStore: store, now: time.Now}
	sess := session.New(session.WithUserMessage("hi"))
	require.NoError(t, store.AddSession(t.Context(), sess))

	var events []Event
	r.emitError(t.Context(), sess, ErrorCodeModelError, "model stream failed", EventSinkFunc(func(e Event) { events = append(events, e) }))
	require.Len(t, events, 1)

	reloaded, err := store.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	var errItem *session.Error
	for _, item := range reloaded.Messages {
		if item.IsError() {
			errItem = item.Error
		}
	}
	require.NotNil(t, errItem, "the error must survive a reload")
	assert.Equal(t, "model stream failed", errItem.Message)
	assert.Equal(t, ErrorCodeModelError, errItem.Code)
}
