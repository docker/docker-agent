package session

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
)

func nativeCompaction() *chat.CompactionResult {
	return &chat.CompactionResult{
		Summary:  "native summary",
		Block:    json.RawMessage(`{"type":"compaction","content":"opaque"}`),
		Provider: "anthropic",
		Model:    "claude-test",
		Usage:    chat.Usage{InputTokens: 10, OutputTokens: 2},
	}
}

func TestItemCompactionJSONRoundTrip(t *testing.T) {
	t.Parallel()

	sess := New(WithID("json"), WithMessages([]Item{
		NewMessageItem(UserMessage("hi")),
		{Summary: "native summary", FirstKeptEntry: 1, Compaction: nativeCompaction()},
	}))

	data, err := json.Marshal(sess)
	require.NoError(t, err)
	var reloaded Session
	require.NoError(t, json.Unmarshal(data, &reloaded))

	require.Len(t, reloaded.Messages, 2)
	assert.Equal(t, sess.Messages[1].Compaction, reloaded.Messages[1].Compaction)
	assert.JSONEq(t, `{"type":"compaction","content":"opaque"}`, string(reloaded.Messages[1].Compaction.Block))
}

func TestPersistCompactionStoresNativeBlockAcrossStores(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		store func(*testing.T) Store
	}{
		{name: "memory", store: newInMemoryStoreForCompactionTest},
		{name: "sqlite", store: newSQLiteStoreForCompactionTest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := tt.store(t)
			sess := New(WithID("native"), WithMessages([]Item{NewMessageItem(UserMessage("hi"))}))
			require.NoError(t, store.AddSession(t.Context(), sess))

			item := Item{Summary: "native summary", FirstKeptEntry: 1, Compaction: nativeCompaction()}
			require.NoError(t, store.PersistCompaction(t.Context(), sess, 7, 0, item))
			require.NoError(t, store.AddSummary(t.Context(), sess.ID, Item{Summary: "plain summary"}))

			reloaded, err := store.GetSession(t.Context(), sess.ID)
			require.NoError(t, err)
			require.Len(t, reloaded.Messages, 3)
			assert.Equal(t, nativeCompaction(), reloaded.Messages[1].Compaction)
			assert.Nil(t, reloaded.Messages[2].Compaction, "LLM summaries carry no native payload")
		})
	}
}

func TestCloneAndForkDeepCopyCompaction(t *testing.T) {
	t.Parallel()

	sess := New(WithID("src"), WithMessages([]Item{
		NewMessageItem(UserMessage("old")),
		{Summary: "native summary", FirstKeptEntry: 1, Compaction: nativeCompaction()},
	}))

	clone := sess.Clone()
	forked, err := ForkSession(sess, 2)
	require.NoError(t, err)

	for name, copied := range map[string]*Session{"clone": clone, "fork": forked} {
		require.Len(t, copied.Messages, 2, name)
		require.Equal(t, nativeCompaction(), copied.Messages[1].Compaction, name)
		copied.Messages[1].Compaction.Block[0] = 'X'
	}
	assert.Equal(t, byte('{'), sess.Messages[1].Compaction.Block[0], "copies must not alias the source block")
}
