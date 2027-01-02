package session

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
)

// Backend-neutral Store contract tests run against both InMemorySessionStore
// and SQLiteSessionStore.
//
// Intentional backend differences (preserved, not tested as shared invariants):
//   - GetSession: InMemorySessionStore returns the live *Session pointer;
//     SQLiteSessionStore scans a fresh copy on each call.
//   - GetSessions: InMemorySessionStore returns all stored sessions (including
//     sub-sessions) in unspecified order; SQLiteSessionStore returns only root
//     sessions ordered by created_at DESC.
//   - AddSubSession: InMemorySessionStore stores the live pointer and embeds it
//     in parent.Messages; SQLiteSessionStore persists a cloned snapshot in a
//     separate row linked by parent_id and a subsession item.
//   - Duplicate AddSession & missing-ID granular updates: InMemorySessionStore
//     wraps duplicate AddSession with ErrAlreadyExists and returns ErrNotFound
//     on missing IDs in UpdateSessionTokens/UpdateSessionTitle; SQLiteSessionStore
//     returns a SQLite constraint error on duplicate AddSession and nil (0 rows
//     affected) for missing IDs in UpdateSessionTokens/UpdateSessionTitle.
func TestStoreContract(t *testing.T) {
	t.Parallel()

	backends := []struct {
		name     string
		newStore func(t *testing.T) Store
	}{
		{
			name: "memory",
			newStore: func(_ *testing.T) Store {
				return NewInMemorySessionStore()
			},
		},
		{
			name: "sqlite",
			newStore: func(t *testing.T) Store {
				t.Helper()
				s := openMemoryStore(t)
				_, err := s.db.ExecContext(t.Context(), "PRAGMA foreign_keys = ON")
				require.NoError(t, err)
				return s
			},
		},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			t.Parallel()
			runStoreContractSuite(t, backend.newStore)
		})
	}
}

func runStoreContractSuite(t *testing.T, newStore func(t *testing.T) Store) {
	t.Helper()

	t.Run("SessionCRUDAndOrigin", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		require.ErrorIs(t, store.AddSession(ctx, &Session{}), ErrEmptyID)
		_, err := store.GetSession(ctx, "")
		require.ErrorIs(t, err, ErrEmptyID)
		_, err = store.GetSessionByOrigin(ctx, "", "cli")
		require.ErrorIs(t, err, ErrEmptyID)
		require.ErrorIs(t, store.DeleteSession(ctx, ""), ErrEmptyID)

		_, err = store.GetSession(ctx, "missing")
		require.ErrorIs(t, err, ErrNotFound)
		_, err = store.GetSessionByOrigin(ctx, "missing", "cli")
		require.ErrorIs(t, err, ErrNotFound)
		require.ErrorIs(t, store.DeleteSession(ctx, "missing"), ErrNotFound)

		createdAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
		sess := New(
			WithID("crud-1"),
			WithOrigin("cli"),
			WithTitle("Initial Title"),
			WithWorkingDir("/work"),
		)
		sess.CreatedAt = createdAt
		sess.Attributes = map[string]string{"env": "test"}

		require.NoError(t, store.AddSession(ctx, sess))

		got, err := store.GetSession(ctx, "crud-1")
		require.NoError(t, err)
		assert.Equal(t, "crud-1", got.ID)
		assert.Equal(t, "cli", got.Origin)
		assert.Equal(t, "Initial Title", got.Title)
		assert.Equal(t, "/work", got.WorkingDir)
		assert.Equal(t, createdAt, got.CreatedAt)
		assert.Equal(t, map[string]string{"env": "test"}, got.Attributes)

		_, err = store.GetSessionByOrigin(ctx, "crud-1", "api")
		require.ErrorIs(t, err, ErrNotFound)

		gotByOrigin, err := store.GetSessionByOrigin(ctx, "crud-1", "cli")
		require.NoError(t, err)
		assert.Equal(t, "crud-1", gotByOrigin.ID)

		require.NoError(t, store.DeleteSession(ctx, "crud-1"))
		_, err = store.GetSession(ctx, "crud-1")
		require.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("GetSessionsAndSummaries", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)

		older := New(WithID("s-old"), WithTitle("Older"), WithWorkingDir("/old"))
		older.CreatedAt = t1
		older.Cost = 0.25
		older.Attributes = map[string]string{"k": "v1"}
		require.NoError(t, store.AddSession(ctx, older))
		_, err := store.AddMessage(ctx, "s-old", UserMessage("hi"))
		require.NoError(t, err)

		newer := New(WithID("s-new"), WithTitle("Newer"), WithWorkingDir("/new"))
		newer.CreatedAt = t2
		newer.Starred = true
		newer.Cost = 1.5
		newer.Attributes = map[string]string{"k": "v2"}
		require.NoError(t, store.AddSession(ctx, newer))
		_, err = store.AddMessage(ctx, "s-new", UserMessage("hello"))
		require.NoError(t, err)
		_, err = store.AddMessage(ctx, "s-new", &Message{
			AgentName: "root",
			Message:   chat.Message{Role: chat.MessageRoleAssistant, Content: "world"},
		})
		require.NoError(t, err)

		sub := New(WithID("s-sub"), WithTitle("Child"))
		sub.CreatedAt = t2.Add(time.Minute)
		require.NoError(t, store.AddSubSession(ctx, "s-new", sub))

		sessions, err := store.GetSessions(ctx)
		require.NoError(t, err)
		ids := make([]string, 0, len(sessions))
		for _, s := range sessions {
			ids = append(ids, s.ID)
		}
		assert.Contains(t, ids, "s-old")
		assert.Contains(t, ids, "s-new")

		summaries, err := store.GetSessionSummaries(ctx)
		require.NoError(t, err)
		require.Len(t, summaries, 2, "sub-sessions must be excluded from summaries")

		assert.Equal(t, "s-new", summaries[0].ID)
		assert.Equal(t, "Newer", summaries[0].Title)
		assert.True(t, summaries[0].Starred)
		assert.Equal(t, 2, summaries[0].NumMessages)
		assert.InDelta(t, 1.5, summaries[0].Cost, 1e-9)
		assert.Equal(t, "/new", summaries[0].WorkingDir)
		assert.Equal(t, map[string]string{"k": "v2"}, summaries[0].Attributes)

		assert.Equal(t, "s-old", summaries[1].ID)
		assert.Equal(t, "Older", summaries[1].Title)
		assert.False(t, summaries[1].Starred)
		assert.Equal(t, 1, summaries[1].NumMessages)
		assert.InDelta(t, 0.25, summaries[1].Cost, 1e-9)
		assert.Equal(t, "/old", summaries[1].WorkingDir)
		assert.Equal(t, map[string]string{"k": "v1"}, summaries[1].Attributes)

		titles, err := GetSessionTitles(ctx, store)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"Newer", "Older"}, titles)

		resolvedLast, err := ResolveSessionID(ctx, store, "-1")
		require.NoError(t, err)
		assert.Equal(t, "s-new", resolvedLast)

		resolvedPrev, err := ResolveSessionID(ctx, store, "-2")
		require.NoError(t, err)
		assert.Equal(t, "s-old", resolvedPrev)

		resolvedLiteral, err := ResolveSessionID(ctx, store, "explicit-id")
		require.NoError(t, err)
		assert.Equal(t, "explicit-id", resolvedLiteral)
	})

	t.Run("UpdateSession", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		require.ErrorIs(t, store.UpdateSession(ctx, &Session{}), ErrEmptyID)

		// Upsert creates a missing session (metadata only).
		sess := New(WithID("upd-1"), WithOrigin("cli"), WithWorkingDir("/v1"))
		sess.CreatedAt = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		sess.titleMeta = titleMetadata{source: TitleSourceAuto, version: 1}
		sess.Title = "Auto v1"
		require.NoError(t, store.UpdateSession(ctx, sess))

		_, err := store.AddMessage(ctx, "upd-1", UserMessage("keep me"))
		require.NoError(t, err)

		// Mismatched origin is rejected.
		wrongOrigin := New(WithID("upd-1"), WithOrigin("api"), WithWorkingDir("/bad"))
		require.ErrorIs(t, store.UpdateSession(ctx, wrongOrigin), ErrOriginMismatch)

		// Updating metadata preserves messages and upgrades auto title to higher version.
		sessV2 := New(WithID("upd-1"), WithOrigin("cli"), WithWorkingDir("/v2"))
		sessV2.CreatedAt = sess.CreatedAt
		sessV2.titleMeta = titleMetadata{source: TitleSourceAuto, version: 2}
		sessV2.Title = "Auto v2"
		require.NoError(t, store.UpdateSession(ctx, sessV2))

		got, err := store.GetSession(ctx, "upd-1")
		require.NoError(t, err)
		assert.Equal(t, "/v2", got.WorkingDir)
		assert.Equal(t, TitleState{Title: "Auto v2", Source: TitleSourceAuto, Version: 2}, got.TitleState())
		require.Len(t, got.Messages, 1)
		assert.Equal(t, "keep me", got.Messages[0].Message.Message.Content)

		// Stale lower-version auto title does not overwrite newer auto title or roll back version.
		staleAuto := New(WithID("upd-1"), WithOrigin("cli"), WithWorkingDir("/v2"))
		staleAuto.CreatedAt = sess.CreatedAt
		staleAuto.titleMeta = titleMetadata{source: TitleSourceAuto, version: 1}
		staleAuto.Title = "Stale Auto"
		require.NoError(t, store.UpdateSession(ctx, staleAuto))

		got, err = store.GetSession(ctx, "upd-1")
		require.NoError(t, err)
		assert.Equal(t, TitleState{Title: "Auto v2", Source: TitleSourceAuto, Version: 2}, got.TitleState())

		// Manual title beats auto title, and subsequent auto cannot overwrite manual while version stays monotonic.
		manual := New(WithID("upd-1"), WithOrigin("cli"), WithWorkingDir("/v2"))
		manual.CreatedAt = sess.CreatedAt
		manual.titleMeta = titleMetadata{source: TitleSourceManual, version: 3}
		manual.Title = "Manual Title"
		require.NoError(t, store.UpdateSession(ctx, manual))

		laterAuto := New(WithID("upd-1"), WithOrigin("cli"), WithWorkingDir("/v2"))
		laterAuto.CreatedAt = sess.CreatedAt
		laterAuto.titleMeta = titleMetadata{source: TitleSourceAuto, version: 10}
		laterAuto.Title = "Auto Override Attempt"
		require.NoError(t, store.UpdateSession(ctx, laterAuto))

		got, err = store.GetSession(ctx, "upd-1")
		require.NoError(t, err)
		assert.Equal(t, TitleState{Title: "Manual Title", Source: TitleSourceManual, Version: 10}, got.TitleState())

		// Empty manual title at equal version does not wipe a non-empty manual title.
		emptyManual := New(WithID("upd-1"), WithOrigin("cli"), WithWorkingDir("/v2"))
		emptyManual.CreatedAt = sess.CreatedAt
		emptyManual.titleMeta = titleMetadata{source: TitleSourceManual, version: got.TitleState().Version}
		emptyManual.Title = "   "
		require.NoError(t, store.UpdateSession(ctx, emptyManual))

		got, err = store.GetSession(ctx, "upd-1")
		require.NoError(t, err)
		assert.Equal(t, TitleState{Title: "Manual Title", Source: TitleSourceManual, Version: 10}, got.TitleState())
	})

	t.Run("SetSessionStarred", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		require.ErrorIs(t, store.SetSessionStarred(ctx, "", true), ErrEmptyID)
		require.ErrorIs(t, store.SetSessionStarred(ctx, "missing", true), ErrNotFound)

		require.NoError(t, store.AddSession(ctx, New(WithID("star-1"))))

		require.NoError(t, store.SetSessionStarred(ctx, "star-1", true))
		got, err := store.GetSession(ctx, "star-1")
		require.NoError(t, err)
		assert.True(t, got.Starred)

		require.NoError(t, store.SetSessionStarred(ctx, "star-1", false))
		got, err = store.GetSession(ctx, "star-1")
		require.NoError(t, err)
		assert.False(t, got.Starred)
	})

	t.Run("MessagesAndRunPrompt", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		_, err := store.AddMessage(ctx, "", UserMessage("hi"))
		require.ErrorIs(t, err, ErrEmptyID)
		require.ErrorIs(t, store.UpdateMessage(ctx, "", 1, UserMessage("hi")), ErrEmptyID)

		require.NoError(t, store.AddSession(ctx, New(WithID("msg-1"))))
		require.NoError(t, store.AddSession(ctx, New(WithID("msg-2"))))

		id1, err := store.AddMessage(ctx, "msg-1", UserMessage("first"))
		require.NoError(t, err)
		assert.Positive(t, id1)

		id2, err := store.AddMessage(ctx, "msg-1", &Message{
			AgentName: "root",
			Message:   chat.Message{Role: chat.MessageRoleAssistant, Content: "draft"},
		})
		require.NoError(t, err)
		assert.Greater(t, id2, id1)

		// UpdateMessage rejects missing message ID and wrong session ID.
		require.ErrorIs(t, store.UpdateMessage(ctx, "msg-1", 999999, UserMessage("x")), ErrNotFound)
		require.ErrorIs(t, store.UpdateMessage(ctx, "msg-2", id2, UserMessage("x")), ErrNotFound)

		require.NoError(t, store.UpdateMessage(ctx, "msg-1", id2, &Message{
			AgentName: "root",
			Message:   chat.Message{Role: chat.MessageRoleAssistant, Content: "final"},
		}))

		got, err := store.GetSession(ctx, "msg-1")
		require.NoError(t, err)
		require.Len(t, got.Messages, 2)
		assert.Equal(t, "first", got.Messages[0].Message.Message.Content)
		assert.Equal(t, "final", got.Messages[1].Message.Message.Content)

		type runPromptStore interface {
			AddRunPrompt(ctx context.Context, sessionID string, msg *Message) (int64, error)
		}
		rps, ok := store.(runPromptStore)
		require.True(t, ok, "store should implement AddRunPrompt")

		_, err = rps.AddRunPrompt(ctx, "", UserMessage("prompt"))
		require.ErrorIs(t, err, ErrEmptyID)

		prompt := &Message{
			Message: chat.Message{
				Role:      chat.MessageRoleUser,
				Content:   "run once",
				MessageID: "prompt-abc",
			},
		}
		pid1, err := rps.AddRunPrompt(ctx, "msg-2", prompt)
		require.NoError(t, err)
		assert.Positive(t, pid1)

		pid2, err := rps.AddRunPrompt(ctx, "msg-2", prompt)
		require.NoError(t, err)
		assert.Equal(t, pid1, pid2, "duplicate run prompt must return original ID")

		got2, err := store.GetSession(ctx, "msg-2")
		require.NoError(t, err)
		require.Len(t, got2.Messages, 1)
		assert.Equal(t, "run once", got2.Messages[0].Message.Message.Content)
	})

	t.Run("ItemOperations", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		require.ErrorIs(t, store.AddSummary(ctx, "", Item{Summary: "s"}), ErrEmptyID)
		require.ErrorIs(t, store.AddError(ctx, "", &Error{Message: "boom"}), ErrEmptyID)
		require.ErrorIs(t, store.AddRoutingDecision(ctx, "", &RoutingDecision{ID: "d1"}), ErrEmptyID)
		require.ErrorIs(t, store.AddEvaluation(ctx, "", &Evaluation{ID: "e1"}), ErrEmptyID)

		require.NoError(t, store.AddSession(ctx, New(WithID("items-1"))))

		summaryItem := Item{
			CompactionID:   "cmp-1",
			Summary:        "compacted history",
			FirstKeptEntry: 2,
			Cost:           0.05,
			Model:          "openai/gpt-5",
			Usage:          &chat.Usage{InputTokens: 100, OutputTokens: 20},
			Unpriced:       true,
		}
		require.NoError(t, store.AddSummary(ctx, "items-1", summaryItem))

		require.NoError(t, store.AddError(ctx, "items-1", &Error{
			Message:   "rate limited",
			Code:      "rate_limit",
			AgentName: "root",
			CreatedAt: "2026-01-01T00:00:00Z",
		}))

		decision := &RoutingDecision{
			ID:           "rd-1",
			InvocationID: "inv-1",
			Phase:        "pre",
			FromAgent:    "root",
			ToAgent:      "worker",
			Action:       "handoff",
			CreatedAt:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		require.NoError(t, store.AddRoutingDecision(ctx, "items-1", decision))
		require.NoError(t, store.AddRoutingDecision(ctx, "items-1", decision))

		eval := &Evaluation{
			ID:        "eval-1",
			Evaluator: "judge",
			AgentName: "root",
			Model:     "openai/gpt-5",
			Cost:      new(0.12),
			CreatedAt: "2026-01-01T00:00:00Z",
		}
		require.NoError(t, store.AddEvaluation(ctx, "items-1", eval))
		require.NoError(t, store.AddEvaluation(ctx, "items-1", eval))

		got, err := store.GetSession(ctx, "items-1")
		require.NoError(t, err)
		require.Len(t, got.Messages, 4, "duplicate routing decision and evaluation must be deduplicated")

		assert.Equal(t, "compacted history", got.Messages[0].Summary)
		assert.Equal(t, "cmp-1", got.Messages[0].CompactionID)
		assert.Equal(t, 2, got.Messages[0].FirstKeptEntry)
		assert.InDelta(t, 0.05, got.Messages[0].Cost, 1e-9)
		assert.Equal(t, "openai/gpt-5", got.Messages[0].Model)
		require.NotNil(t, got.Messages[0].Usage)
		assert.Equal(t, int64(100), got.Messages[0].Usage.InputTokens)
		assert.True(t, got.Messages[0].Unpriced)

		require.NotNil(t, got.Messages[1].Error)
		assert.Equal(t, "rate limited", got.Messages[1].Error.Message)
		assert.Equal(t, "rate_limit", got.Messages[1].Error.Code)

		require.NotNil(t, got.Messages[2].RoutingDecision)
		assert.Equal(t, "rd-1", got.Messages[2].RoutingDecision.ID)
		assert.Equal(t, "worker", got.Messages[2].RoutingDecision.ToAgent)

		require.NotNil(t, got.Messages[3].Evaluation)
		assert.Equal(t, "eval-1", got.Messages[3].Evaluation.ID)
		require.NotNil(t, got.Messages[3].Evaluation.Cost)
		assert.InDelta(t, 0.12, *got.Messages[3].Evaluation.Cost, 1e-9)
	})

	t.Run("PersistCompaction", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		require.ErrorIs(t, store.PersistCompaction(ctx, &Session{}, 10, 5, Item{Summary: "s"}), ErrEmptyID)

		// Upsert missing session.
		sess := New(WithID("cmp-upsert"), WithOrigin("cli"))
		item := Item{
			CompactionID:   "c-1",
			Summary:        "first summary",
			FirstKeptEntry: 0,
			Cost:           0.15,
		}
		require.NoError(t, store.PersistCompaction(ctx, sess, 200, 40, item))
		assert.Equal(t, int64(200), sess.InputTokens)
		assert.Equal(t, int64(40), sess.OutputTokens)
		assert.InDelta(t, 0.15, sess.Cost, 1e-9)
		require.Len(t, sess.Messages, 1)

		got, err := store.GetSession(ctx, "cmp-upsert")
		require.NoError(t, err)
		assert.Equal(t, int64(200), got.InputTokens)
		assert.Equal(t, int64(40), got.OutputTokens)
		assert.InDelta(t, 0.15, got.Cost, 1e-9)
		require.Len(t, got.Messages, 1)
		assert.Equal(t, "first summary", got.Messages[0].Summary)

		// Compacting the live session returned by GetSession appends exactly once.
		item2 := Item{
			CompactionID:   "c-2",
			Summary:        "second summary",
			FirstKeptEntry: 1,
			Cost:           0.10,
		}
		require.NoError(t, store.PersistCompaction(ctx, got, 150, 30, item2))
		assert.Len(t, got.Messages, 2)

		reloaded, err := store.GetSession(ctx, "cmp-upsert")
		require.NoError(t, err)
		require.Len(t, reloaded.Messages, 2)
		assert.Equal(t, "second summary", reloaded.Messages[1].Summary)
		assert.Equal(t, int64(150), reloaded.InputTokens)
		assert.Equal(t, int64(30), reloaded.OutputTokens)

		// Mismatched origin is rejected.
		wrongOrigin := New(WithID("cmp-upsert"), WithOrigin("api"))
		require.ErrorIs(t, store.PersistCompaction(ctx, wrongOrigin, 1, 1, Item{Summary: "bad"}), ErrOriginMismatch)
	})

	t.Run("UpdateSessionTokensAndTitle", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		require.ErrorIs(t, store.UpdateSessionTokens(ctx, "", 1, 2, 0.1), ErrEmptyID)
		require.ErrorIs(t, store.UpdateSessionTitle(ctx, "", "t"), ErrEmptyID)

		require.NoError(t, store.AddSession(ctx, New(WithID("meta-1"), WithTitle("Old"))))
		before, err := store.GetSession(ctx, "meta-1")
		require.NoError(t, err)
		beforeVersion := before.TitleState().Version

		require.NoError(t, store.UpdateSessionTokens(ctx, "meta-1", 500, 120, 0.75))
		require.NoError(t, store.UpdateSessionTitle(ctx, "meta-1", "Renamed"))

		got, err := store.GetSession(ctx, "meta-1")
		require.NoError(t, err)
		assert.Equal(t, int64(500), got.InputTokens)
		assert.Equal(t, int64(120), got.OutputTokens)
		assert.InDelta(t, 0.75, got.Cost, 1e-9)
		assert.Equal(t, "Renamed", got.Title)
		assert.Equal(t, TitleSourceManual, got.TitleState().Source)
		assert.Equal(t, beforeVersion+1, got.TitleState().Version)
	})

	t.Run("UpdateTitleState", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		store := newStore(t)

		_, _, err := store.UpdateTitleState(ctx, "", "cli", func(*TitleState) bool { return true })
		require.ErrorIs(t, err, ErrEmptyID)

		_, _, err = store.UpdateTitleState(ctx, "missing", "cli", func(*TitleState) bool { return true })
		require.ErrorIs(t, err, ErrNotFound)

		require.NoError(t, store.AddSession(ctx, New(WithID("title-1"), WithOrigin("cli"))))

		_, _, err = store.UpdateTitleState(ctx, "title-1", "api", func(*TitleState) bool { return true })
		require.ErrorIs(t, err, ErrOriginMismatch)

		state, changed, err := store.UpdateTitleState(ctx, "title-1", "cli", func(s *TitleState) bool {
			s.Title = "Should Not Persist"
			return false
		})
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Empty(t, state.Title)

		state, changed, err = store.UpdateTitleState(ctx, "title-1", "cli", func(s *TitleState) bool {
			s.Title = "Auto Generated"
			s.Source = TitleSourceAuto
			s.Version++
			s.AutoAttempts++
			return true
		})
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, "Auto Generated", state.Title)
		assert.Equal(t, TitleSourceAuto, state.Source)
		assert.Equal(t, int64(1), state.Version)
		assert.Equal(t, 1, state.AutoAttempts)

		got, err := store.GetSession(ctx, "title-1")
		require.NoError(t, err)
		assert.Equal(t, state, got.TitleState())
	})
}
