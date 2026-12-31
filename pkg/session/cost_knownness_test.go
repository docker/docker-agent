package session

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/sqliteutil"
)

func TestSQLiteCostKnownnessRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.db")
	store, err := newSQLiteStoreForTest(t, path)
	require.NoError(t, err)

	sess := New()
	var items []Item
	require.NoError(t, json.Unmarshal([]byte(`[
		{"message":{"message":{"role":"assistant","content":"unknown","unpriced":true}}},
		{"message":{"message":{"role":"assistant","content":"free","cost":0}}},
		{"message":{"message":{"role":"assistant","content":"legacy","cost":1.25}}},
		{"summary":"unknown summary","unpriced":true},
		{"summary":"free summary","cost":0}
	]`), &items))
	sess.Messages = items
	require.NoError(t, store.AddSession(t.Context(), sess))
	require.NoError(t, store.(*SQLiteSessionStore).Close())

	reopened, err := newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	defer reopened.(*SQLiteSessionStore).Close()
	got, err := reopened.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	require.Len(t, got.Messages, 5)
	assert.InDelta(t, 1.25, got.TotalCost(), 1e-9)
	for i, want := range []bool{true, false, false, true, false} {
		item := got.Messages[i]
		var subject any = item
		if item.IsMessage() {
			subject = item.Message.Message
		}
		data, err := json.Marshal(subject)
		require.NoError(t, err)
		var status struct {
			Unpriced bool `json:"unpriced"`
		}
		require.NoError(t, json.Unmarshal(data, &status))
		assert.Equalf(t, want, status.Unpriced, "item %d", i)
	}
}

func TestSQLiteUnpricedCompactionUpgradesAndForks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v34.db")
	db, err := sqliteutil.OpenDB(ctx, path)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TABLE sessions (id TEXT PRIMARY KEY, messages TEXT, created_at TEXT)`)
	require.NoError(t, err)
	const legacyVersion = 34
	legacyMigrations := getAllMigrations()[:legacyVersion]
	require.NoError(t, NewMigrationManagerWithMigrations(db, legacyMigrations).InitializeMigrations(ctx))

	legacy := New(WithUserMessage("hello"))
	_, err = db.ExecContext(ctx, `INSERT INTO sessions (id, created_at) VALUES (?, ?)`,
		legacy.ID, legacy.CreatedAt.Format(time.RFC3339))
	require.NoError(t, err)
	msgJSON, err := json.Marshal(legacy.Messages[0].Message)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO session_items (session_id, position, item_type, message_json)
		VALUES (?, 0, 'message', ?)`, legacy.ID, string(msgJSON))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO session_items (session_id, position, item_type, summary_text, cost)
		VALUES (?, 1, 'summary', 'v34 summary', 1.25)`, legacy.ID)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	upgraded, err := newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	sess, err := upgraded.GetSession(ctx, legacy.ID)
	require.NoError(t, err)
	require.Len(t, sess.Messages, 2)
	assert.False(t, sess.HasUnpricedUsage())
	assert.InDelta(t, 1.25, sess.TotalCost(), 1e-9)
	require.NoError(t, upgraded.PersistCompaction(ctx, sess, 4, 0, Item{Summary: "unpriced", Unpriced: true}))
	require.NoError(t, upgraded.(*SQLiteSessionStore).Close())

	reopened, err := newSQLiteStoreForTest(t, path)
	require.NoError(t, err)
	defer reopened.(*SQLiteSessionStore).Close()
	sess, err = reopened.GetSession(ctx, legacy.ID)
	require.NoError(t, err)
	require.Len(t, sess.Messages, 3)
	assert.False(t, sess.Messages[1].Unpriced)
	assert.True(t, sess.Messages[2].Unpriced)

	forked, err := ForkSession(sess, 3)
	require.NoError(t, err)
	require.NoError(t, reopened.AddSession(ctx, forked))
	forked, err = reopened.GetSession(ctx, forked.ID)
	require.NoError(t, err)
	assert.True(t, forked.HasUnpricedUsage())
	assert.InDelta(t, 1.25, forked.TotalCost(), 1e-9)
}

func TestSideUsageCostKnownness(t *testing.T) {
	t.Parallel()
	zero, paid := 0.0, 0.25
	for _, kind := range []string{"auxiliary", "evaluation"} {
		for _, tc := range []struct {
			name     string
			cost     *float64
			unpriced bool
			total    float64
		}{
			{"unknown", nil, true, 0},
			{"free", &zero, false, 0},
			{"paid", &paid, false, paid},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				root := New()
				child := New(WithParentID(root.ID))
				switch kind {
				case "auxiliary":
					child.AddAuxiliaryUsage(&AuxiliaryUsage{ID: "side", Cost: tc.cost})
				case "evaluation":
					child.AddEvaluation(&Evaluation{ID: "eval", Cost: tc.cost})
				}
				assert.Equal(t, tc.unpriced, child.HasUnpricedUsage())
				assert.InDelta(t, tc.total, child.TotalCost(), 1e-9)
				root.AddLiveSubSession(child)
				assert.Equal(t, tc.unpriced, root.HasUnpricedUsage())
				assert.InDelta(t, tc.total, root.TotalCost(), 1e-9)
			})
		}
	}
}
