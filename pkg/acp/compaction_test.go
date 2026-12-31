package acp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/internal/sqlitestoretest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sqliteutil"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	"github.com/docker/docker-agent/pkg/tools"
)

type rawSessionNotification struct {
	Method string `json:"method"`
	Params struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	} `json:"params"`
}

func rawCompactionUpdates(t *testing.T, out *captureWriter, sid string) []map[string]any {
	t.Helper()
	var result []map[string]any
	for _, line := range out.lines() {
		var msg rawSessionNotification
		require.NoError(t, json.Unmarshal([]byte(line), &msg))
		if msg.Method != "session/update" || msg.Params.SessionID != sid {
			continue
		}
		var payload map[string]any
		require.NoError(t, json.Unmarshal(msg.Params.Update, &payload))
		if payload["sessionUpdate"] == "compaction_update" {
			result = append(result, payload)
		}
	}
	return result
}

func assertStrictCompactionUpdateWire(t *testing.T, payload map[string]any, wantID string) {
	t.Helper()
	assert.Len(t, payload, 3, "compaction_update wire JSON must only contain sessionUpdate, compactionId, and status")
	assert.Equal(t, "compaction_update", payload["sessionUpdate"])
	assert.Equal(t, "completed", payload["status"])
	if wantID != "" {
		assert.Equal(t, wantID, payload["compactionId"])
	} else {
		assert.NotEmpty(t, payload["compactionId"])
	}
}

func initializeCompactionAgent(t *testing.T, store session.Store, wd string, loadTeam func(context.Context, string) (*teamloader.LoadResult, error), advertiseCompaction bool) (*Agent, *captureWriter) {
	t.Helper()
	a := NewAgent(nil, testRuntimeConfig(), store)
	a.loadTeam = loadTeam
	out := &captureWriter{}
	captureReplay(t, a, out)
	caps := acpsdk.ClientCapabilities{}
	if advertiseCompaction {
		caps.Session = &acpsdk.ClientSessionCapabilities{
			Compaction: &acpsdk.CompactionCapabilities{},
		}
	}
	_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
		ProtocolVersion:    acpsdk.ProtocolVersionNumber,
		ClientCapabilities: caps,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })
	_ = wd
	return a, out
}

func TestCompactionCapabilityNegotiatedAndAbsent(t *testing.T) {
	t.Parallel()

	for _, negotiated := range []bool{true, false} {
		name := "absent"
		if negotiated {
			name = "negotiated"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wd := t.TempDir()
			store := session.NewInMemorySessionStore()
			loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
				return &teamloader.LoadResult{Team: team.New()}, nil
			}
			a, out := initializeCompactionAgent(t, store, wd, loadTeam, negotiated)

			rt := &commandRuntime{
				current:  "root",
				commands: map[string]types.Commands{"root": {}},
				fakeRuntime: fakeRuntime{
					events: []runtime.Event{
						runtime.SessionSummaryWithID(testSessionID, "cmp-live-stream", "private stream summary", "root", 0, 0.01, "test/model", nil),
						runtime.NewTokenUsageEvent(testSessionID, "root", &runtime.Usage{ContextLength: 42, ContextLimit: 1000, Cost: 0.01}),
						runtime.AgentChoice("root", "done", testSessionID),
					},
				},
			}
			rt.summary = func(_ context.Context, sess *session.Session, _ string, sink runtime.EventSink) {
				sink.Emit(runtime.SessionCompaction(sess.ID, "started", "root"))
				sink.Emit(runtime.SessionSummaryWithID(sess.ID, "cmp-live-command", "private command summary", "root", 0, 0.02, "test/model", nil))
				sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
				sink.Emit(runtime.NewTokenUsageEvent(sess.ID, "root", &runtime.Usage{ContextLength: 20, ContextLimit: 1000, Cost: 0.03}))
			}

			sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
			sess.AddMessage(session.UserMessage("before"))
			sess.ApplyCompaction(20, 0, session.Item{
				CompactionID: "cmp-stored-replay",
				Summary:      "private stored summary",
				Compaction: &chat.CompactionResult{
					Provider: "anthropic",
					Summary:  "private native summary",
					Block:    json.RawMessage(`{"type":"compaction","content":"secret-native-block"}`),
				},
			})
			require.NoError(t, store.AddSession(t.Context(), sess))

			acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
			_, stored, err := registerTestSession(t.Context(), a, acpSess)
			require.NoError(t, err)
			require.True(t, stored)

			// 1. Live Prompt stream compaction.
			resp, err := a.Prompt(t.Context(), promptRequest("hello"))
			require.NoError(t, err)
			assert.Equal(t, acpsdk.StopReasonEndTurn, resp.StopReason)

			updates := replayUpdates(t, out, testSessionID)
			var sawUsage bool
			for _, u := range updates {
				if u.UsageUpdate != nil && u.UsageUpdate.Used == 42 {
					sawUsage = true
				}
			}
			assert.True(t, sawUsage, "usage update must remain intact")

			rawCompactions := rawCompactionUpdates(t, out, testSessionID)
			if negotiated {
				require.Len(t, rawCompactions, 1)
				assertStrictCompactionUpdateWire(t, rawCompactions[0], "cmp-live-stream")
			} else {
				assert.Empty(t, rawCompactions)
			}

			// 2. Manual /compact command.
			out.mu.Lock()
			out.buf.Reset()
			out.mu.Unlock()
			resp, err = a.Prompt(t.Context(), promptRequest("/compact keep secret hook instructions"))
			require.NoError(t, err)
			assert.Equal(t, acpsdk.StopReasonEndTurn, resp.StopReason)

			rawCompactions = rawCompactionUpdates(t, out, testSessionID)
			if negotiated {
				require.Len(t, rawCompactions, 1)
				assertStrictCompactionUpdateWire(t, rawCompactions[0], "cmp-live-command")
			} else {
				assert.Empty(t, rawCompactions)
			}

			// 3. session/load replay.
			out.mu.Lock()
			out.buf.Reset()
			out.mu.Unlock()
			_, err = a.LoadSession(t.Context(), loadRequest(acpSess))
			require.NoError(t, err)

			rawCompactions = rawCompactionUpdates(t, out, testSessionID)
			if negotiated {
				require.Len(t, rawCompactions, 1)
				assertStrictCompactionUpdateWire(t, rawCompactions[0], "cmp-stored-replay")
			} else {
				assert.Empty(t, rawCompactions)
			}

			wire := strings.Join(out.lines(), "\n")
			for _, secret := range []string{"private stream summary", "private command summary", "private stored summary", "private native summary", "secret-native-block", "secret hook instructions"} {
				assert.NotContains(t, wire, secret)
			}
		})
	}
}

type scriptedCompactionProvider struct {
	mu        sync.Mutex
	responses []string
	idx       int
}

func (p *scriptedCompactionProvider) ID() modelsdev.ID { return modelsdev.ParseIDOrZero("test/mock") }
func (p *scriptedCompactionProvider) MaxTokens() int   { return 4096 }
func (p *scriptedCompactionProvider) BaseConfig() base.Config {
	return base.Config{
		ModelConfig: latest.ModelConfig{
			Provider:      "test",
			Model:         "mock",
			ContextWindow: new(int64(100_000)),
		},
		RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) {
			return p, nil
		},
	}
}

func (p *scriptedCompactionProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	text := "fallback"
	if p.idx < len(p.responses) {
		text = p.responses[p.idx]
		p.idx++
	}
	return &scriptedStream{text: text}, nil
}

type scriptedStream struct {
	text string
	step int
}

func (s *scriptedStream) Recv() (chat.MessageStreamResponse, error) {
	s.step++
	switch s.step {
	case 1:
		return chat.MessageStreamResponse{
			Choices: []chat.MessageStreamChoice{{Index: 0, Delta: chat.MessageDelta{Content: s.text}}},
		}, nil
	case 2:
		return chat.MessageStreamResponse{
			Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonStop}},
			Usage:   &chat.Usage{InputTokens: 25, OutputTokens: 10},
		}, nil
	default:
		return chat.MessageStreamResponse{}, io.EOF
	}
}

func (s *scriptedStream) Close() {}

func TestCompactionLiveAndSQLiteReopenReplayOrderAndMatchingID(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "acp-compaction.db")
	wd := t.TempDir()

	openStore := func(t *testing.T) *session.SQLiteSessionStore {
		t.Helper()
		return sqlitestoretest.OpenFile(t, dbPath)
	}

	prov := &scriptedCompactionProvider{
		responses: []string{
			"first answer",
			"PRIVATE_MODEL_SUMMARY_DO_NOT_LEAK",
			"second answer",
		},
	}
	makeTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test agent", agent.WithModel(prov))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}

	// Process 1: create session, prompt, compact, prompt again.
	store1 := openStore(t)
	a1, out1 := initializeCompactionAgent(t, store1, wd, makeTeam, true)
	created, err := a1.NewSession(t.Context(), acpsdk.NewSessionRequest{Cwd: wd, McpServers: []acpsdk.McpServer{}})
	require.NoError(t, err)
	sid := string(created.SessionId)

	resp, err := a1.Prompt(t.Context(), acpsdk.PromptRequest{
		SessionId: created.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("first question")},
	})
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, resp.StopReason)

	out1.mu.Lock()
	out1.buf.Reset()
	out1.mu.Unlock()

	resp, err = a1.Prompt(t.Context(), acpsdk.PromptRequest{
		SessionId: created.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("/compact PRIVATE_INSTRUCTION")},
	})
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, resp.StopReason)

	liveCompactions := rawCompactionUpdates(t, out1, sid)
	require.Len(t, liveCompactions, 1)
	assertStrictCompactionUpdateWire(t, liveCompactions[0], "")
	liveID, ok := liveCompactions[0]["compactionId"].(string)
	require.True(t, ok)
	require.NotEmpty(t, liveID)
	assert.NotContains(t, strings.Join(out1.lines(), "\n"), "PRIVATE_MODEL_SUMMARY_DO_NOT_LEAK")

	resp, err = a1.Prompt(t.Context(), acpsdk.PromptRequest{
		SessionId: created.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("second question")},
	})
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, resp.StopReason)

	require.NoError(t, a1.Stop(t.Context()))
	require.NoError(t, store1.Close())

	// Process 2: reopen SQLite store on a fresh Agent and load the session.
	store2 := openStore(t)
	t.Cleanup(func() { require.NoError(t, store2.Close()) })
	a2, out2 := initializeCompactionAgent(t, store2, wd, makeTeam, true)

	_, err = a2.LoadSession(t.Context(), acpsdk.LoadSessionRequest{
		SessionId:  created.SessionId,
		Cwd:        wd,
		McpServers: []acpsdk.McpServer{},
	})
	require.NoError(t, err)

	updates := replayUpdates(t, out2, sid)
	require.Len(t, updates, 6)
	require.NotNil(t, updates[0].UserMessageChunk)
	assert.Equal(t, "first question", updates[0].UserMessageChunk.Content.Text.Text)
	require.NotNil(t, updates[1].AgentMessageChunk)
	assert.Equal(t, "first answer", updates[1].AgentMessageChunk.Content.Text.Text)
	require.NotNil(t, updates[2].CompactionUpdate)
	assert.Equal(t, acpsdk.CompactionId(liveID), updates[2].CompactionUpdate.CompactionId)
	assert.Equal(t, acpsdk.CompactionStatusCompleted, updates[2].CompactionUpdate.Status)
	require.NotNil(t, updates[3].UserMessageChunk)
	assert.Equal(t, "second question", updates[3].UserMessageChunk.Content.Text.Text)
	require.NotNil(t, updates[4].AgentMessageChunk)
	assert.Equal(t, "second answer", updates[4].AgentMessageChunk.Content.Text.Text)
	require.NotNil(t, updates[5].AvailableCommandsUpdate)

	replayedRaw := rawCompactionUpdates(t, out2, sid)
	require.Len(t, replayedRaw, 1)
	assertStrictCompactionUpdateWire(t, replayedRaw[0], liveID)

	wire := strings.Join(out2.lines(), "\n")
	assert.NotContains(t, wire, "PRIVATE_MODEL_SUMMARY_DO_NOT_LEAK")
	assert.NotContains(t, wire, "PRIVATE_INSTRUCTION")
}

func TestCompactionSuppressesFailedSyntheticAndChildEvents(t *testing.T) {
	t.Parallel()

	wd := t.TempDir()
	store := session.NewInMemorySessionStore()
	loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
		return &teamloader.LoadResult{Team: team.New()}, nil
	}
	a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

	rt := &commandRuntime{
		current:  "root",
		commands: map[string]types.Commands{"root": {}},
		fakeRuntime: fakeRuntime{
			events: []runtime.Event{
				// Synthetic summary without compaction ID.
				runtime.SessionSummary(testSessionID, "Session compacted successfully", "root", 0, 0, "", nil),
				// Child session compaction with ID.
				runtime.SessionSummaryWithID("child-session", "cmp-child-live", "child summary", "worker", 0, 0, "", nil),
				// Untagged summary with ID.
				runtime.SessionSummaryWithID("", "cmp-untagged", "untagged summary", "root", 0, 0, "", nil),
				runtime.AgentChoice("root", "ok", testSessionID),
			},
		},
	}

	sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
	child := session.New(session.WithID("child-session"), session.WithWorkingDir(wd))
	child.AddMessage(session.UserMessage("child work"))
	child.ApplyCompaction(5, 0, session.Item{CompactionID: "cmp-child-stored", Summary: "child stored summary"})
	sess.AddSubSession(child)
	require.NoError(t, store.AddSession(t.Context(), sess))

	acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
	_, stored, err := registerTestSession(t.Context(), a, acpSess)
	require.NoError(t, err)
	require.True(t, stored)

	// Live prompt stream: synthetic, child, and untagged summary events must not emit compaction_update.
	resp, err := a.Prompt(t.Context(), promptRequest("hello"))
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, resp.StopReason)
	assert.Empty(t, rawCompactionUpdates(t, out, testSessionID))

	// /compact with failed compaction, skipped compaction, synthetic summary, and child summary.
	for _, tc := range []struct {
		name    string
		wantErr bool
		emit    func(sess *session.Session, sink runtime.EventSink)
	}{
		{
			name:    "failed",
			wantErr: true,
			emit: func(sess *session.Session, sink runtime.EventSink) {
				sink.Emit(runtime.SessionCompaction(sess.ID, "started", "root"))
				sink.Emit(runtime.ErrorForSession(sess.ID, "store failure"))
				sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeFailed, "root"))
			},
		},
		{
			name: "skipped",
			emit: func(sess *session.Session, sink runtime.EventSink) {
				sink.Emit(runtime.SessionCompaction(sess.ID, "started", "root"))
				sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeSkipped, "root"))
			},
		},
		{
			name: "synthetic-and-child",
			emit: func(sess *session.Session, sink runtime.EventSink) {
				sink.Emit(runtime.SessionSummary(sess.ID, "Session compacted successfully", "root", 0, 0, "", nil))
				sink.Emit(runtime.SessionSummaryWithID("child-session", "cmp-child-cmd", "child summary", "worker", 0, 0, "", nil))
				sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out.mu.Lock()
			out.buf.Reset()
			out.mu.Unlock()
			rt.summary = func(_ context.Context, sess *session.Session, _ string, sink runtime.EventSink) {
				tc.emit(sess, sink)
			}
			_, err := a.Prompt(t.Context(), promptRequest("/compact"))
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, rawCompactionUpdates(t, out, testSessionID))
		})
	}

	// Stored sub-session compaction must not emit a root compaction_update on LoadSession.
	out.mu.Lock()
	out.buf.Reset()
	out.mu.Unlock()
	_, err = a.LoadSession(t.Context(), loadRequest(acpSess))
	require.NoError(t, err)
	assert.Empty(t, rawCompactionUpdates(t, out, testSessionID))
	assert.NotContains(t, strings.Join(out.lines(), "\n"), "child stored summary")
}

func TestCompactionResumeDoesNotReplay(t *testing.T) {
	t.Parallel()

	wd := t.TempDir()
	store := session.NewInMemorySessionStore()
	loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "mock")}))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}
	a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

	sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
	sess.AddMessage(session.UserMessage("before"))
	sess.ApplyCompaction(10, 0, session.Item{CompactionID: "cmp-no-resume", Summary: "private summary"})
	require.NoError(t, store.AddSession(t.Context(), sess))

	_, err := a.ResumeSession(t.Context(), acpsdk.ResumeSessionRequest{
		SessionId:  acpsdk.SessionId(testSessionID),
		Cwd:        wd,
		McpServers: []acpsdk.McpServer{},
	})
	require.NoError(t, err)

	updates := replayUpdates(t, out, testSessionID)
	assert.Empty(t, rawCompactionUpdates(t, out, testSessionID))
	for _, u := range updates {
		assert.Nil(t, u.UserMessageChunk)
		assert.Nil(t, u.AgentMessageChunk)
		assert.Nil(t, u.CompactionUpdate)
	}
}

func openSeededCompactionSQLiteDB(t *testing.T, dbPath string) (*sql.DB, *session.SQLiteSessionStore) {
	t.Helper()

	sqlitestoretest.SeedFile(t, dbPath)
	db, err := sqliteutil.OpenDB(t.Context(), dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "PRAGMA synchronous = OFF")
	require.NoError(t, err)
	store, err := session.NewSQLiteSessionStoreFromDB(t.Context(), db)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return db, store
}

func TestCompactionLegacySQLiteRowsReplayStableOpaqueID(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "legacy-acp.db")
	wd := t.TempDir()
	db, store := openSeededCompactionSQLiteDB(t, dbPath)

	sess := session.New(session.WithID("legacy-session-secret-id"), session.WithWorkingDir(wd))
	require.NoError(t, store.AddSession(t.Context(), sess))
	_, err := store.AddMessage(t.Context(), sess.ID, session.UserMessage("turn 1"))
	require.NoError(t, err)

	// Insert pre-change plain summary row (compaction_id defaults to '').
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO session_items (session_id, position, item_type, summary_text) VALUES (?, 1, 'summary', 'LEGACY_PLAIN_SUMMARY')`,
		sess.ID)
	require.NoError(t, err)

	_, err = store.AddMessage(t.Context(), sess.ID, session.UserMessage("turn 2"))
	require.NoError(t, err)

	// Insert pre-change provider-native summary row (compaction_id defaults to '').
	nativeJSON, err := json.Marshal(&chat.CompactionResult{
		Provider: "anthropic",
		Summary:  "LEGACY_NATIVE_SUMMARY",
		Block:    json.RawMessage(`{"type":"compaction","content":"LEGACY_NATIVE_OPAQUE_BLOCK"}`),
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO session_items (session_id, position, item_type, summary_text, message_json) VALUES (?, 3, 'summary', 'LEGACY_NATIVE_SUMMARY', ?)`,
		sess.ID, string(nativeJSON))
	require.NoError(t, err)

	_, err = store.AddMessage(t.Context(), sess.ID, session.UserMessage("turn 3"))
	require.NoError(t, err)

	loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "mock")}))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}
	a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

	loadOnce := func() []string {
		out.mu.Lock()
		out.buf.Reset()
		out.mu.Unlock()
		_, err := a.LoadSession(t.Context(), acpsdk.LoadSessionRequest{
			SessionId:  acpsdk.SessionId(sess.ID),
			Cwd:        wd,
			McpServers: []acpsdk.McpServer{},
		})
		require.NoError(t, err)

		updates := replayUpdates(t, out, sess.ID)
		require.Len(t, updates, 6)
		assert.Equal(t, "turn 1", updates[0].UserMessageChunk.Content.Text.Text)
		require.NotNil(t, updates[1].CompactionUpdate)
		assert.Equal(t, acpsdk.CompactionStatusCompleted, updates[1].CompactionUpdate.Status)
		assert.Equal(t, "turn 2", updates[2].UserMessageChunk.Content.Text.Text)
		require.NotNil(t, updates[3].CompactionUpdate)
		assert.Equal(t, acpsdk.CompactionStatusCompleted, updates[3].CompactionUpdate.Status)
		assert.Equal(t, "turn 3", updates[4].UserMessageChunk.Content.Text.Text)
		require.NotNil(t, updates[5].AvailableCommandsUpdate)

		rawCompactions := rawCompactionUpdates(t, out, sess.ID)
		require.Len(t, rawCompactions, 2)
		assertStrictCompactionUpdateWire(t, rawCompactions[0], "")
		assertStrictCompactionUpdateWire(t, rawCompactions[1], "")

		wire := strings.Join(out.lines(), "\n")
		for _, secret := range []string{"LEGACY_PLAIN_SUMMARY", "LEGACY_NATIVE_SUMMARY", "LEGACY_NATIVE_OPAQUE_BLOCK"} {
			assert.NotContains(t, wire, secret)
		}
		id0 := string(updates[1].CompactionUpdate.CompactionId)
		id1 := string(updates[3].CompactionUpdate.CompactionId)
		assert.NotContains(t, id0, sess.ID)
		assert.NotContains(t, id1, sess.ID)
		assert.NotEqual(t, id0, id1)
		return []string{id0, id1}
	}

	firstIDs := loadOnce()
	secondIDs := loadOnce()
	assert.Equal(t, firstIDs, secondIDs, "legacy compaction replay IDs must be deterministic across reloads")
}

func TestCompactionLegacySQLiteIDsSurviveDeletedChildSubsession(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "legacy-shift.db")
	wd := t.TempDir()
	db, store := openSeededCompactionSQLiteDB(t, dbPath)

	sess := session.New(session.WithID("legacy-shift-root"), session.WithWorkingDir(wd))
	child := session.New(session.WithID("legacy-shift-child"), session.WithWorkingDir(wd))
	child.AddMessage(session.UserMessage("child msg"))
	sess.AddSubSession(child)
	require.NoError(t, store.AddSession(t.Context(), sess))

	// Insert two legacy summary rows after the child sub-session (compaction_id = '').
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO session_items (session_id, position, item_type, summary_text) VALUES (?, 1, 'summary', 'LEGACY_A')`,
		sess.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO session_items (session_id, position, item_type, summary_text) VALUES (?, 2, 'summary', 'LEGACY_B')`,
		sess.ID)
	require.NoError(t, err)

	loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "mock")}))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}
	a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

	loadIDs := func() []string {
		out.mu.Lock()
		out.buf.Reset()
		out.mu.Unlock()
		_, err := a.LoadSession(t.Context(), acpsdk.LoadSessionRequest{
			SessionId:  acpsdk.SessionId(sess.ID),
			Cwd:        wd,
			McpServers: []acpsdk.McpServer{},
		})
		require.NoError(t, err)
		raw := rawCompactionUpdates(t, out, sess.ID)
		require.Len(t, raw, 2)
		assertStrictCompactionUpdateWire(t, raw[0], "")
		assertStrictCompactionUpdateWire(t, raw[1], "")
		return []string{raw[0]["compactionId"].(string), raw[1]["compactionId"].(string)}
	}

	beforeIDs := loadIDs()
	require.NotEqual(t, beforeIDs[0], beforeIDs[1])

	// Delete the child session so loadSessionItems skips the subsession row and shifts slice indices.
	_, err = db.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = ?`, child.ID)
	require.NoError(t, err)

	afterIDs := loadIDs()
	assert.Equal(t, beforeIDs, afterIDs, "legacy summary IDs must stay invariant when earlier subsession rows are skipped")
}

func TestCompactionLegacyWithoutStoredIdentityIsExcluded(t *testing.T) {
	t.Parallel()

	wd := t.TempDir()
	store := session.NewInMemorySessionStore()
	loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "mock")}))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}
	a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

	sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
	sess.AddMessage(session.UserMessage("before"))
	// Legacy summary in memory with neither CompactionID nor SQLite RowID.
	sess.ApplyCompaction(5, 0, session.Item{Summary: "ephemeral legacy summary"})
	require.NoError(t, store.AddSession(t.Context(), sess))

	_, err := a.LoadSession(t.Context(), acpsdk.LoadSessionRequest{
		SessionId:  acpsdk.SessionId(testSessionID),
		Cwd:        wd,
		McpServers: []acpsdk.McpServer{},
	})
	require.NoError(t, err)
	assert.Empty(t, rawCompactionUpdates(t, out, testSessionID))
}

func TestCompactionCancelledTurnStillEmitsCommittedMarker(t *testing.T) {
	t.Parallel()

	t.Run("prompt stream cancelled before summary event delivery", func(t *testing.T) {
		t.Parallel()
		wd := t.TempDir()
		store := session.NewInMemorySessionStore()
		loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
			return &teamloader.LoadResult{Team: team.New()}, nil
		}
		a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

		rt := &commandRuntime{
			current:  "root",
			commands: map[string]types.Commands{"root": {}},
			fakeRuntime: fakeRuntime{
				events: []runtime.Event{
					runtime.SessionSummaryWithID(testSessionID, "cmp-cancelled-prompt-1", "private summary 1", "root", 0, 0, "", nil),
					runtime.SessionSummaryWithID(testSessionID, "cmp-cancelled-prompt-2", "private summary 2", "root", 0, 0, "", nil),
				},
			},
		}

		sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
		require.NoError(t, store.AddSession(t.Context(), sess))
		acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
		_, stored, err := registerTestSession(t.Context(), a, acpSess)
		require.NoError(t, err)
		require.True(t, stored)

		rt.onRunStream = func() {
			require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)}))
		}

		resp, err := a.Prompt(t.Context(), promptRequest("hello"))
		require.NoError(t, err)
		assert.Equal(t, acpsdk.StopReasonCancelled, resp.StopReason)

		raw := rawCompactionUpdates(t, out, testSessionID)
		require.Len(t, raw, 2)
		assertStrictCompactionUpdateWire(t, raw[0], "cmp-cancelled-prompt-1")
		assertStrictCompactionUpdateWire(t, raw[1], "cmp-cancelled-prompt-2")
	})

	t.Run("cancelled prompt with slow pending tool cleanup still delivers marker", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			wd := t.TempDir()
			store := session.NewInMemorySessionStore()
			loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
				return &teamloader.LoadResult{Team: team.New()}, nil
			}
			a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

			toolCall := tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "read_file"}}
			toolDef := tools.Tool{Name: "read_file"}

			rt := &commandRuntime{
				current:  "root",
				commands: map[string]types.Commands{"root": {}},
				fakeRuntime: fakeRuntime{
					events: []runtime.Event{
						runtime.ToolCall(toolCall, toolDef, "root"),
						runtime.ToolCallResponse("call-1", toolDef, &tools.ToolCallResult{Output: "done"}, "done", "root"),
						runtime.SessionSummaryWithID(testSessionID, "cmp-after-slow-tool", "private summary", "root", 0, 0, "", nil),
					},
				},
			}

			sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
			require.NoError(t, store.AddSession(t.Context(), sess))
			acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
			_, stored, err := registerTestSession(t.Context(), a, acpSess)
			require.NoError(t, err)
			require.True(t, stored)

			// Write 1: available_commands_update. Write 2: tool_call start (cancel right after).
			// Write 3: toolCalls.interrupt final tool_call_update (consume the entire 2s cleanupCtx).
			out.failOn = func(n int) error {
				switch n {
				case 2:
					require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)}))
				case 3:
					time.Sleep(2*time.Second + time.Millisecond) //nolint:forbidigo // advances fake synctest clock past toolCalls.interrupt timeout
				}
				return nil
			}

			resp, err := a.Prompt(t.Context(), promptRequest("hello"))
			require.NoError(t, err)
			assert.Equal(t, acpsdk.StopReasonCancelled, resp.StopReason)

			raw := rawCompactionUpdates(t, out, testSessionID)
			require.Len(t, raw, 1)
			assertStrictCompactionUpdateWire(t, raw[0], "cmp-after-slow-tool")
		})
	})

	t.Run("compact command cancelled before summary event delivery", func(t *testing.T) {
		t.Parallel()
		wd := t.TempDir()
		store := session.NewInMemorySessionStore()
		loadTeam := func(context.Context, string) (*teamloader.LoadResult, error) {
			return &teamloader.LoadResult{Team: team.New()}, nil
		}
		a, out := initializeCompactionAgent(t, store, wd, loadTeam, true)

		started := make(chan struct{})
		rt := &commandRuntime{
			current:  "root",
			commands: map[string]types.Commands{"root": {}},
			summary: func(ctx context.Context, sess *session.Session, _ string, sink runtime.EventSink) {
				close(started)
				<-ctx.Done()
				sink.Emit(runtime.SessionSummaryWithID(sess.ID, "cmp-cancelled-compact", "private summary", "root", 0, 0, "", nil))
				sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
			},
		}

		sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
		require.NoError(t, store.AddSession(t.Context(), sess))
		acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
		_, stored, err := registerTestSession(t.Context(), a, acpSess)
		require.NoError(t, err)
		require.True(t, stored)

		done := promptAsync(a, t.Context(), promptRequest("/compact"))
		<-started
		require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)}))
		res := <-done
		require.NoError(t, res.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, res.response.StopReason)

		raw := rawCompactionUpdates(t, out, testSessionID)
		require.Len(t, raw, 1)
		assertStrictCompactionUpdateWire(t, raw[0], "cmp-cancelled-compact")
	})
}

type stallingCompactionWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	stalled chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *stallingCompactionWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"compaction_update"`)) {
		w.once.Do(func() { close(w.stalled) })
		<-w.release
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type deadlineStallingWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	deadline time.Time
	notify   chan struct{}
	stalled  chan struct{}
	once     sync.Once
}

func newDeadlineStallingWriter() *deadlineStallingWriter {
	return &deadlineStallingWriter{
		notify:  make(chan struct{}, 1),
		stalled: make(chan struct{}),
	}
}

func (w *deadlineStallingWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = t
	select {
	case w.notify <- struct{}{}:
	default:
	}
	return nil
}

func (w *deadlineStallingWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"compaction_update"`)) {
		w.once.Do(func() { close(w.stalled) })
		for {
			w.mu.Lock()
			d := w.deadline
			w.mu.Unlock()
			if !d.IsZero() {
				rem := time.Until(d)
				if rem <= 0 {
					return 0, os.ErrDeadlineExceeded
				}
				timer := time.NewTimer(rem)
				select {
				case <-timer.C:
					return 0, os.ErrDeadlineExceeded
				case <-w.notify:
					timer.Stop()
				}
				continue
			}
			<-w.notify
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *deadlineStallingWriter) snapshot() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestCompactionStalledTeardownWriteReleasesTurnAndWriter(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name              string
		command           bool
		cancelDuringWrite bool
	}{
		{name: "prompt_stream_teardown_stall", command: false, cancelDuringWrite: false},
		{name: "compact_command_teardown_stall", command: true, cancelDuringWrite: false},
		{name: "prompt_stream_live_write_cancelled", command: false, cancelDuringWrite: true},
		{name: "compact_command_live_write_cancelled", command: true, cancelDuringWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				wd := t.TempDir()
				store := session.NewInMemorySessionStore()
				a := NewAgent(nil, testRuntimeConfig(), store)
				a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
					return &teamloader.LoadResult{Team: team.New()}, nil
				}
				staller := &stallingCompactionWriter{
					stalled: make(chan struct{}),
					release: make(chan struct{}),
				}
				peerReader, peerWriter := io.Pipe()
				t.Cleanup(func() {
					close(staller.release)
					_ = peerWriter.Close()
					_ = peerReader.Close()
				})
				conn := a.NewConnection(staller, peerReader)
				_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
					ProtocolVersion: acpsdk.ProtocolVersionNumber,
					ClientCapabilities: acpsdk.ClientCapabilities{
						Session: &acpsdk.ClientSessionCapabilities{
							Compaction: &acpsdk.CompactionCapabilities{},
						},
					},
				})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

				rt := &commandRuntime{
					current:  "root",
					commands: map[string]types.Commands{"root": {}},
				}
				if !tc.command {
					rt.events = []runtime.Event{
						runtime.SessionSummaryWithID(testSessionID, "cmp-stalled-prompt", "private summary", "root", 0, 0, "", nil),
					}
					if !tc.cancelDuringWrite {
						rt.onRunStream = func() {
							require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)}))
						}
					}
				} else {
					started := make(chan struct{})
					rt.summary = func(ctx context.Context, sess *session.Session, _ string, sink runtime.EventSink) {
						close(started)
						if !tc.cancelDuringWrite {
							<-ctx.Done()
						}
						sink.Emit(runtime.SessionSummaryWithID(sess.ID, "cmp-stalled-compact", "private summary", "root", 0, 0, "", nil))
						sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
					}
					if !tc.cancelDuringWrite {
						go func() {
							<-started
							_ = a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)})
						}()
					}
				}

				sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
				require.NoError(t, store.AddSession(t.Context(), sess))
				acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
				_, stored, err := registerTestSession(t.Context(), a, acpSess)
				require.NoError(t, err)
				require.True(t, stored)

				// Send an actual JSON-RPC session/prompt over the wire so the SDK runs the
				// handler with its real cancel-only context and writes the JSON-RPC response.
				promptText := "hello"
				if tc.command {
					promptText = "/compact"
				}
				reqLine, err := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"method":  "session/prompt",
					"params": map[string]any{
						"sessionId": testSessionID,
						"prompt":    []map[string]any{{"type": "text", "text": promptText}},
					},
				})
				require.NoError(t, err)
				_, err = peerWriter.Write(append(reqLine, '\n'))
				require.NoError(t, err)

				// Wait until the marker write itself is stalled in the transport.
				<-staller.stalled
				if tc.cancelDuringWrite {
					// Cancel AFTER the live marker write has already started.
					cancelLine, err := json.Marshal(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/cancel",
						"params":  map[string]any{"sessionId": testSessionID},
					})
					require.NoError(t, err)
					_, err = peerWriter.Write(append(cancelLine, '\n'))
					require.NoError(t, err)
				}

				// Advance synctest past the 2s teardown deadline so the SDK handler finishes
				// and sends its prompt response WITHOUT releasing staller.release.
				if !tc.cancelDuringWrite {
					time.Sleep(2*time.Second + time.Millisecond) //nolint:forbidigo // advances fake synctest clock past 2s teardown timeout
				}
				synctest.Wait()

				// The connection must terminate (closing conn.Done()) even while stdin stays open
				// and the stalled transport write has not been released.
				select {
				case <-conn.Done():
				default:
					t.Fatal("connection must terminate on fatal stalled write while stdin remains open")
				}

				// The session turn token must already be released while the transport is still stalled.
				select {
				case <-acpSess.turns:
					acpSess.turns <- struct{}{}
				default:
					t.Fatal("session turn token must be released even while the transport remains stalled")
				}

				// Subsequent writes on the SDK connection must fail promptly without deadlocking on writeMu.
				writeErr := a.conn.SessionUpdate(t.Context(), acpsdk.SessionNotification{
					SessionId: acpsdk.SessionId(testSessionID),
					Update:    acpsdk.UpdateAgentMessageText("after stall"),
				})
				require.Error(t, writeErr)
			})
		})
	}

	t.Run("write_deadliner_live_cancel_delivers_cancelled_wire_response", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			wd := t.TempDir()
			store := session.NewInMemorySessionStore()
			a := NewAgent(nil, testRuntimeConfig(), store)
			a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
				return &teamloader.LoadResult{Team: team.New()}, nil
			}
			staller := newDeadlineStallingWriter()
			peerReader, peerWriter := io.Pipe()
			t.Cleanup(func() {
				_ = peerWriter.Close()
				_ = peerReader.Close()
			})
			a.NewConnection(staller, peerReader)
			_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
				ProtocolVersion: acpsdk.ProtocolVersionNumber,
				ClientCapabilities: acpsdk.ClientCapabilities{
					Session: &acpsdk.ClientSessionCapabilities{
						Compaction: &acpsdk.CompactionCapabilities{},
					},
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

			rt := &commandRuntime{
				current:  "root",
				commands: map[string]types.Commands{"root": {}},
				fakeRuntime: fakeRuntime{
					events: []runtime.Event{
						runtime.SessionSummaryWithID(testSessionID, "cmp-deadline-prompt", "private summary", "root", 0, 0, "", nil),
					},
				},
			}

			sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
			require.NoError(t, store.AddSession(t.Context(), sess))
			acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
			_, stored, err := registerTestSession(t.Context(), a, acpSess)
			require.NoError(t, err)
			require.True(t, stored)

			reqLine, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      7,
				"method":  "session/prompt",
				"params": map[string]any{
					"sessionId": testSessionID,
					"prompt":    []map[string]any{{"type": "text", "text": "hello"}},
				},
			})
			require.NoError(t, err)
			_, err = peerWriter.Write(append(reqLine, '\n'))
			require.NoError(t, err)

			// Wait until the live marker write has started, then cancel via wire notification.
			<-staller.stalled
			cancelLine, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/cancel",
				"params":  map[string]any{"sessionId": testSessionID},
			})
			require.NoError(t, err)
			_, err = peerWriter.Write(append(cancelLine, '\n'))
			require.NoError(t, err)

			// Advance fake synctest clock past the 2s teardown retry timeout.
			time.Sleep(2*time.Second + time.Millisecond) //nolint:forbidigo // advances fake synctest clock past 2s teardown timeout
			synctest.Wait()

			// Parse every newline-delimited JSON-RPC frame and verify the cancelled prompt response.
			var sawCancelledResp bool
			for line := range strings.SplitSeq(strings.TrimSpace(staller.snapshot()), "\n") {
				var frame struct {
					ID     *int `json:"id"`
					Result struct {
						StopReason string `json:"stopReason"`
					} `json:"result"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &frame), "every wire line must be valid JSON")
				if frame.ID != nil && *frame.ID == 7 && frame.Result.StopReason == string(acpsdk.StopReasonCancelled) {
					sawCancelledResp = true
				}
			}
			assert.True(t, sawCancelledResp, "expected valid JSON-RPC cancelled response on the wire")

			// Subsequent turns succeed normally.
			rt.events = []runtime.Event{runtime.AgentChoice("root", testSessionID, "next ok")}
			nextResp, err := a.Prompt(t.Context(), promptRequest("next"))
			require.NoError(t, err)
			assert.Equal(t, acpsdk.StopReasonEndTurn, nextResp.StopReason)
			assert.Contains(t, staller.snapshot(), "next ok")
		})
	})

	t.Run("partial_write_on_deadliner_fails_connection_without_corrupting_frames", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			wd := t.TempDir()
			store := session.NewInMemorySessionStore()
			a := NewAgent(nil, testRuntimeConfig(), store)
			a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
				return &teamloader.LoadResult{Team: team.New()}, nil
			}
			partial := &partialDeadlineWriter{
				deadlineStallingWriter: newDeadlineStallingWriter(),
				prefixBytes:            16,
			}
			peerReader, peerWriter := io.Pipe()
			t.Cleanup(func() {
				_ = peerWriter.Close()
				_ = peerReader.Close()
			})
			conn := a.NewConnection(partial, peerReader)
			_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
				ProtocolVersion: acpsdk.ProtocolVersionNumber,
				ClientCapabilities: acpsdk.ClientCapabilities{
					Session: &acpsdk.ClientSessionCapabilities{
						Compaction: &acpsdk.CompactionCapabilities{},
					},
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

			rt := &commandRuntime{
				current:  "root",
				commands: map[string]types.Commands{"root": {}},
				fakeRuntime: fakeRuntime{
					events: []runtime.Event{
						runtime.SessionSummaryWithID(testSessionID, "cmp-partial-prompt", "private summary", "root", 0, 0, "", nil),
					},
				},
			}

			sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
			require.NoError(t, store.AddSession(t.Context(), sess))
			acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
			_, stored, err := registerTestSession(t.Context(), a, acpSess)
			require.NoError(t, err)
			require.True(t, stored)

			reqLine, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      9,
				"method":  "session/prompt",
				"params": map[string]any{
					"sessionId": testSessionID,
					"prompt":    []map[string]any{{"type": "text", "text": "hello"}},
				},
			})
			require.NoError(t, err)
			_, err = peerWriter.Write(append(reqLine, '\n'))
			require.NoError(t, err)

			<-partial.stalled
			cancelLine, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/cancel",
				"params":  map[string]any{"sessionId": testSessionID},
			})
			require.NoError(t, err)
			_, err = peerWriter.Write(append(cancelLine, '\n'))
			require.NoError(t, err)

			synctest.Wait()

			// Partial frame write must fail the connection immediately and close conn.Done().
			select {
			case <-conn.Done():
			default:
				t.Fatal("partial compaction marker write must terminate the connection")
			}

			// The turn token must be released.
			select {
			case <-acpSess.turns:
				acpSess.turns <- struct{}{}
			default:
				t.Fatal("session turn token must be released after partial-write connection failure")
			}

			// Nothing may be appended after the unterminated 16-byte partial prefix.
			raw := partial.snapshot()
			lines := strings.Split(raw, "\n")
			require.GreaterOrEqual(t, len(lines), 2)
			for _, complete := range lines[:len(lines)-1] {
				assert.True(t, json.Valid([]byte(complete)), "complete frames before partial write must remain valid JSON")
			}
			assert.Len(t, lines[len(lines)-1], 16, "no retry or response frame may be concatenated onto the unterminated partial marker")
		})
	})
}

type partialDeadlineWriter struct {
	*deadlineStallingWriter

	prefixBytes int
}

func (w *partialDeadlineWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"compaction_update"`)) {
		w.once.Do(func() { close(w.stalled) })
		for {
			w.mu.Lock()
			d := w.deadline
			w.mu.Unlock()
			if !d.IsZero() {
				rem := time.Until(d)
				if rem <= 0 {
					n := min(w.prefixBytes, len(p))
					w.mu.Lock()
					_, _ = w.buf.Write(p[:n])
					w.mu.Unlock()
					return n, os.ErrDeadlineExceeded
				}
				timer := time.NewTimer(rem)
				select {
				case <-timer.C:
					n := min(w.prefixBytes, len(p))
					w.mu.Lock()
					_, _ = w.buf.Write(p[:n])
					w.mu.Unlock()
					return n, os.ErrDeadlineExceeded
				case <-w.notify:
					timer.Stop()
				}
				continue
			}
			<-w.notify
		}
	}
	return w.deadlineStallingWriter.Write(p)
}

type synchronizedDeadlineReader struct {
	mu          sync.Mutex
	deadline    time.Time
	notify      chan struct{}
	reading     chan struct{}
	readOnce    sync.Once
	onClearZero func()
}

func newSynchronizedDeadlineReader(onClearZero func()) *synchronizedDeadlineReader {
	return &synchronizedDeadlineReader{
		notify:      make(chan struct{}, 1),
		reading:     make(chan struct{}),
		onClearZero: onClearZero,
	}
}

func (r *synchronizedDeadlineReader) SetReadDeadline(t time.Time) error {
	if t.IsZero() && r.onClearZero != nil {
		r.onClearZero()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deadline = t
	select {
	case r.notify <- struct{}{}:
	default:
	}
	return nil
}

func (r *synchronizedDeadlineReader) Read(_ []byte) (int, error) {
	r.readOnce.Do(func() { close(r.reading) })
	for {
		r.mu.Lock()
		d := r.deadline
		r.mu.Unlock()
		if !d.IsZero() {
			rem := time.Until(d)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(rem)
			select {
			case <-timer.C:
				return 0, os.ErrDeadlineExceeded
			case <-r.notify:
				timer.Stop()
			}
			continue
		}
		<-r.notify
	}
}

func TestAbortableReaderDeadlineSynchronization(t *testing.T) {
	t.Parallel()

	t.Run("abort during zero-deadline setup still interrupts read", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			abortStarted := make(chan struct{})
			var ar *abortableReader
			var triggerOnce sync.Once
			dr := newSynchronizedDeadlineReader(func() {
				triggerOnce.Do(func() {
					// Launch abort concurrently right as prepareDeadlineRead clears the deadline.
					// Because abort and prepareDeadlineRead serialize on ar.mu, abort's expired
					// deadline must apply strictly after this zero deadline.
					go func() {
						close(abortStarted)
						ar.abort(context.DeadlineExceeded)
					}()
					<-abortStarted
				})
			})
			ar = newAbortableReader(dr)

			buf := make([]byte, 16)
			_, err := ar.Read(buf)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	})

	t.Run("abort while blocked in deadline-capable read unblocks immediately", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dr := newSynchronizedDeadlineReader(nil)
			ar := newAbortableReader(dr)

			errCh := make(chan error, 1)
			go func() {
				buf := make([]byte, 16)
				_, err := ar.Read(buf)
				errCh <- err
			}()

			<-dr.reading
			ar.abort(context.Canceled)
			require.ErrorIs(t, <-errCh, context.Canceled)
		})
	})
}

type patternStallingWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	pattern []byte
	stalled chan struct{}
	release chan struct{}
	once    sync.Once
	onMatch func([]byte)
}

func (w *patternStallingWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, w.pattern) {
		w.once.Do(func() { close(w.stalled) })
		<-w.release
	}
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if w.onMatch != nil {
		w.onMatch(p)
	}
	return n, err
}

func (w *patternStallingWriter) snapshot() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type gatedStreamRuntime struct {
	*commandRuntime

	streamFn func(ctx context.Context, sess *session.Session) <-chan runtime.Event
}

func (r *gatedStreamRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	if r.streamFn != nil {
		return r.streamFn(ctx, sess)
	}
	return r.commandRuntime.RunStream(ctx, sess)
}

func TestCompactionStalledEarlierFrameReleasesTurnByDeadline(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		command     bool
		pendingTool bool
	}{
		{name: "prompt_stream", command: false},
		{name: "prompt_stream_with_pending_tool_cleanup", command: false, pendingTool: true},
		{name: "compact_command", command: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wd := t.TempDir()
			store := session.NewInMemorySessionStore()
			a := NewAgent(nil, testRuntimeConfig(), store)
			a.compactionTeardownTimeout = 50 * time.Millisecond
			a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
				return &teamloader.LoadResult{Team: team.New()}, nil
			}
			staller := &patternStallingWriter{
				pattern: []byte("STALL_ORDINARY_FRAME"),
				stalled: make(chan struct{}),
				release: make(chan struct{}),
			}
			peerReader, peerWriter := io.Pipe()
			t.Cleanup(func() {
				close(staller.release)
				_ = peerWriter.Close()
				_ = peerReader.Close()
			})
			conn := a.NewConnection(staller, peerReader)
			_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
				ProtocolVersion: acpsdk.ProtocolVersionNumber,
				ClientCapabilities: acpsdk.ClientCapabilities{
					Session: &acpsdk.ClientSessionCapabilities{
						Compaction: &acpsdk.CompactionCapabilities{},
					},
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

			ordinaryDone := make(chan error, 1)
			startStalledOrdinaryFrame := func() {
				go func() {
					ordinaryDone <- a.conn.SessionUpdate(t.Context(), acpsdk.SessionNotification{
						SessionId: acpsdk.SessionId("other-session"),
						Update:    acpsdk.UpdateAgentMessageText("STALL_ORDINARY_FRAME"),
					})
				}()
				<-staller.stalled
			}

			var sessionRT runtime.Runtime
			rt := &commandRuntime{
				current:  "root",
				commands: map[string]types.Commands{"root": {}},
			}
			sessionRT = rt
			if !tc.command {
				if tc.pendingTool {
					toolCall := tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "read_file", Arguments: `{}`}}
					toolDef := tools.Tool{Name: "read_file"}
					toolCallWritten := make(chan struct{})
					var toolOnce sync.Once
					staller.onMatch = func(p []byte) {
						if bytes.Contains(p, []byte(`"tool_call"`)) {
							toolOnce.Do(func() { close(toolCallWritten) })
						}
					}
					sessionRT = &gatedStreamRuntime{
						commandRuntime: rt,
						streamFn: func(_ context.Context, _ *session.Session) <-chan runtime.Event {
							ch := make(chan runtime.Event, 3)
							go func() {
								defer close(ch)
								ch <- runtime.ToolCall(toolCall, toolDef, "root")
								<-toolCallWritten
								// Stall an earlier ordinary frame holding writeMu, then cancel so both
								// toolCalls.interrupt and the committed compaction marker are pending.
								startStalledOrdinaryFrame()
								_ = a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)})
								ch <- runtime.ToolCallResponse("call-1", toolDef, &tools.ToolCallResult{Output: "done"}, "done", "root")
								ch <- runtime.SessionSummaryWithID(testSessionID, "cmp-blocked-by-ordinary-with-tool", "private summary", "root", 0, 0, "", nil)
							}()
							return ch
						},
					}
				} else {
					rt.events = []runtime.Event{
						runtime.SessionSummaryWithID(testSessionID, "cmp-blocked-by-ordinary-prompt", "private summary", "root", 0, 0, "", nil),
					}
					rt.onRunStream = func() {
						startStalledOrdinaryFrame()
						require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)}))
					}
				}
			} else {
				started := make(chan struct{})
				rt.summary = func(ctx context.Context, sess *session.Session, _ string, sink runtime.EventSink) {
					close(started)
					<-ctx.Done()
					startStalledOrdinaryFrame()
					sink.Emit(runtime.SessionSummaryWithID(sess.ID, "cmp-blocked-by-ordinary-compact", "private summary", "root", 0, 0, "", nil))
					sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
				}
				go func() {
					<-started
					_ = a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)})
				}()
			}

			sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
			require.NoError(t, store.AddSession(t.Context(), sess))
			acpSess := &Session{id: testSessionID, sess: sess, rt: sessionRT, workingDir: wd}
			_, stored, err := registerTestSession(t.Context(), a, acpSess)
			require.NoError(t, err)
			require.True(t, stored)

			promptText := "hello"
			if tc.command {
				promptText = "/compact"
			}
			resp, err := a.Prompt(t.Context(), promptRequest(promptText))
			require.NoError(t, err)
			assert.Equal(t, acpsdk.StopReasonCancelled, resp.StopReason)
			require.Error(t, <-ordinaryDone)

			// Connection must terminate and turn token must be released while the earlier frame stays stalled.
			select {
			case <-conn.Done():
			case <-time.After(time.Second):
				t.Fatal("connection must terminate when teardown marker deadline expires behind a stalled ordinary frame")
			}
			select {
			case <-acpSess.turns:
				acpSess.turns <- struct{}{}
			default:
				t.Fatal("session turn token must be released by the teardown deadline while an earlier non-marker frame is stalled")
			}
		})
	}
}

func TestCompactionLiveMarkerQueuedBehindEarlierFrameSurvivesCancel(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		command      bool
		compactionID string
	}{
		{name: "prompt_stream", command: false, compactionID: "cmp-queued-live-prompt"},
		{name: "compact_command", command: true, compactionID: "cmp-queued-live-compact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wd := t.TempDir()
			store := session.NewInMemorySessionStore()
			a := NewAgent(nil, testRuntimeConfig(), store)
			a.compactionTeardownTimeout = 2 * time.Second
			a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
				return &teamloader.LoadResult{Team: team.New()}, nil
			}
			staller := &patternStallingWriter{
				pattern: []byte("BRIEF_ORDINARY_FRAME"),
				stalled: make(chan struct{}),
				release: make(chan struct{}),
			}
			peerReader, peerWriter := io.Pipe()
			t.Cleanup(func() {
				_ = peerWriter.Close()
				_ = peerReader.Close()
			})
			conn := a.NewConnection(staller, peerReader)
			_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
				ProtocolVersion: acpsdk.ProtocolVersionNumber,
				ClientCapabilities: acpsdk.ClientCapabilities{
					Session: &acpsdk.ClientSessionCapabilities{
						Compaction: &acpsdk.CompactionCapabilities{},
					},
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

			ordinaryDone := make(chan error, 1)
			startBriefOrdinaryFrame := func() {
				go func() {
					ordinaryDone <- a.conn.SessionUpdate(t.Context(), acpsdk.SessionNotification{
						SessionId: acpsdk.SessionId("other-session"),
						Update:    acpsdk.UpdateAgentMessageText("BRIEF_ORDINARY_FRAME"),
					})
				}()
				<-staller.stalled
			}

			rt := &commandRuntime{
				current:  "root",
				commands: map[string]types.Commands{"root": {}},
			}
			if !tc.command {
				rt.events = []runtime.Event{
					runtime.SessionSummaryWithID(testSessionID, tc.compactionID, "private summary", "root", 0, 0, "", nil),
				}
				rt.onRunStream = startBriefOrdinaryFrame
			} else {
				rt.summary = func(_ context.Context, sess *session.Session, _ string, sink runtime.EventSink) {
					startBriefOrdinaryFrame()
					sink.Emit(runtime.SessionSummaryWithID(sess.ID, tc.compactionID, "private summary", "root", 0, 0, "", nil))
					sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
				}
			}

			sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
			require.NoError(t, store.AddSession(t.Context(), sess))
			acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
			_, stored, err := registerTestSession(t.Context(), a, acpSess)
			require.NoError(t, err)
			require.True(t, stored)

			promptText := "hello"
			if tc.command {
				promptText = "/compact"
			}
			reqLine, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      11,
				"method":  "session/prompt",
				"params": map[string]any{
					"sessionId": testSessionID,
					"prompt":    []map[string]any{{"type": "text", "text": promptText}},
				},
			})
			require.NoError(t, err)
			_, err = peerWriter.Write(append(reqLine, '\n'))
			require.NoError(t, err)

			// Wait until the earlier ordinary frame holds writeMu and the live marker is queued behind it.
			<-staller.stalled
			require.Eventually(t, func() bool {
				return a.boundedWriter.hasGuards()
			}, time.Second, time.Millisecond)

			// Cancel the turn while the live marker is still queued behind the ordinary frame.
			cancelLine, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/cancel",
				"params":  map[string]any{"sessionId": testSessionID},
			})
			require.NoError(t, err)
			_, err = peerWriter.Write(append(cancelLine, '\n'))
			require.NoError(t, err)

			// Wait until the turn context is actually cancelled while the earlier frame still holds writeMu,
			// then release the earlier frame well within the 2s teardown budget.
			require.Eventually(t, func() bool {
				done := func() <-chan struct{} {
					a.boundedWriter.mu.Lock()
					defer a.boundedWriter.mu.Unlock()
					return a.boundedWriter.guards[tc.compactionID].done
				}()
				if done == nil {
					return false
				}
				select {
				case <-done:
					return true
				default:
					return false
				}
			}, time.Second, time.Millisecond)
			close(staller.release)
			require.NoError(t, <-ordinaryDone)

			// Both the committed compaction_update marker and the JSON-RPC cancelled response
			// must arrive on the same healthy connection.
			require.Eventually(t, func() bool {
				var sawMarker, sawCancelled bool
				for line := range strings.SplitSeq(strings.TrimSpace(staller.snapshot()), "\n") {
					if line == "" {
						continue
					}
					var frame struct {
						ID     *int   `json:"id"`
						Method string `json:"method"`
						Params struct {
							SessionID string `json:"sessionId"`
							Update    struct {
								Kind         string `json:"sessionUpdate"`
								CompactionID string `json:"compactionId"`
								Status       string `json:"status"`
							} `json:"update"`
						} `json:"params"`
						Result struct {
							StopReason string `json:"stopReason"`
						} `json:"result"`
					}
					if json.Unmarshal([]byte(line), &frame) != nil {
						continue
					}
					if frame.Method == "session/update" && frame.Params.SessionID == testSessionID &&
						frame.Params.Update.Kind == "compaction_update" &&
						frame.Params.Update.CompactionID == tc.compactionID &&
						frame.Params.Update.Status == "completed" {
						sawMarker = true
					}
					if frame.ID != nil && *frame.ID == 11 && frame.Result.StopReason == string(acpsdk.StopReasonCancelled) {
						sawCancelled = true
					}
				}
				return sawMarker && sawCancelled
			}, time.Second, 5*time.Millisecond)

			// Connection must still be alive (conn.Done() not closed).
			select {
			case <-conn.Done():
				t.Fatal("connection must stay alive when earlier frame clears within teardown budget")
			default:
			}
		})
	}
}

func TestCompactionExpiredMarkerDoesNotFailHealthyConnection(t *testing.T) {
	t.Parallel()

	store := session.NewInMemorySessionStore()
	a := NewAgent(nil, testRuntimeConfig(), store)
	a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
		return &teamloader.LoadResult{Team: team.New()}, nil
	}
	out := &captureWriter{}
	peerReader, peerWriter := io.Pipe()
	t.Cleanup(func() {
		_ = peerWriter.Close()
		_ = peerReader.Close()
	})
	conn := a.NewConnection(out, peerReader)
	_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientCapabilities: acpsdk.ClientCapabilities{
			Session: &acpsdk.ClientSessionCapabilities{
				Compaction: &acpsdk.CompactionCapabilities{},
			},
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

	expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	for range 10 {
		err := a.emitCompactionCompleted(expiredCtx, testSessionID, "cmp-already-expired")
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}

	assert.NoError(t, a.boundedWriter.failed(), "expired marker on an idle connection must not poison boundedWriter")
	select {
	case <-conn.Done():
		t.Fatal("expired marker on an idle connection must not close the connection")
	default:
	}

	// Subsequent marker on the same healthy connection must succeed.
	require.NoError(t, a.emitCompactionCompleted(t.Context(), testSessionID, "cmp-after-expired"))
	raw := rawCompactionUpdates(t, out, testSessionID)
	require.Len(t, raw, 1)
	assertStrictCompactionUpdateWire(t, raw[0], "cmp-after-expired")
}

func TestCompactionWatchdogCatchesStallAfterEmptySlotGap(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"marker_watchdog", "teardown_watchdog"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				staller := &patternStallingWriter{
					pattern: []byte("SECOND_FRAME_STALLS"),
					stalled: make(chan struct{}),
					release: make(chan struct{}),
				}
				t.Cleanup(func() { close(staller.release) })

				failedCh := make(chan error, 1)
				bw := newBoundedWriter(staller, func(err error) {
					failedCh <- err
				})
				defer bw.registerGuard("cmp-gap", t.Context().Done(), time.Now())()

				var finished atomic.Bool
				stopWatch := make(chan struct{})
				watchDone := make(chan struct{})
				go func() {
					defer close(watchDone)
					if mode == "marker_watchdog" {
						bw.interruptWaiting("cmp-gap", stopWatch, &finished, context.DeadlineExceeded)
					} else {
						bw.interruptUntilDone(stopWatch, &finished, context.DeadlineExceeded)
					}
				}()

				// Wait until the watchdog has observed the empty slot and is parked on slotEntered.
				synctest.Wait()
				require.NoError(t, bw.failed(), "idle writer must not be failed while slot is empty")

				// Now start an ordinary frame that stalls in output.Write (simulating the second
				// write inside sessionCommandOrderWriter after the empty-slot gap).
				writeDone := make(chan error, 1)
				go func() {
					_, err := bw.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"note":"SECOND_FRAME_STALLS"}}` + "\n"))
					writeDone <- err
				}()

				// The still-armed watchdog must catch the slot acquisition, fail the writer,
				// unblock the stalled write, and invoke onFail.
				require.ErrorIs(t, <-writeDone, context.DeadlineExceeded)
				require.ErrorIs(t, <-failedCh, context.DeadlineExceeded)

				finished.Store(true)
				close(stopWatch)
				<-watchDone
			})
		})
	}

	t.Run("concurrent_watchers_one_finishes_as_next_write_stalls", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			staller := &patternStallingWriter{
				pattern: []byte("CONCURRENT_FRAME_STALLS"),
				stalled: make(chan struct{}),
				release: make(chan struct{}),
			}
			t.Cleanup(func() { close(staller.release) })

			failedCh := make(chan error, 1)
			bw := newBoundedWriter(staller, func(err error) {
				failedCh <- err
			})
			defer bw.registerGuard("cmp-session-a", t.Context().Done(), time.Now())()
			defer bw.registerGuard("cmp-session-b", t.Context().Done(), time.Now())()

			var finishedA, finishedB atomic.Bool
			stopA, stopB := make(chan struct{}), make(chan struct{})
			doneA, doneB := make(chan struct{}), make(chan struct{})

			go func() {
				defer close(doneA)
				bw.interruptWaiting("cmp-session-a", stopA, &finishedA, context.DeadlineExceeded)
			}()
			go func() {
				defer close(doneB)
				bw.interruptWaiting("cmp-session-b", stopB, &finishedB, context.DeadlineExceeded)
			}()

			// Both watchdogs are parked on the broadcast channel while slot is empty.
			synctest.Wait()
			require.NoError(t, bw.failed())

			// Session A's send finishes right as an ordinary write stalls in output.Write.
			// Even if A wakes on the broadcast and exits on finishedA, B must still wake
			// and interrupt the stalled write.
			finishedA.Store(true)
			close(stopA)

			writeDone := make(chan error, 1)
			go func() {
				_, err := bw.Write([]byte(`{"jsonrpc":"2.0","method":"session/update","params":{"note":"CONCURRENT_FRAME_STALLS"}}` + "\n"))
				writeDone <- err
			}()

			require.ErrorIs(t, <-writeDone, context.DeadlineExceeded)
			require.ErrorIs(t, <-failedCh, context.DeadlineExceeded)
			<-doneA
			<-doneB
			close(stopB)
		})
	})
}

func TestCompactionAbsentCapabilityDoesNotArmTeardownWatchdog(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		wd := t.TempDir()
		store := session.NewInMemorySessionStore()
		a := NewAgent(nil, testRuntimeConfig(), store)
		a.compactionTeardownTimeout = 20 * time.Millisecond
		a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
			return &teamloader.LoadResult{Team: team.New()}, nil
		}

		toolUpdateDelayed := make(chan struct{})
		releaseToolUpdate := make(chan struct{})
		staller := &patternStallingWriter{
			pattern: []byte(`"tool_call_update"`),
			stalled: toolUpdateDelayed,
			release: releaseToolUpdate,
		}
		peerReader, peerWriter := io.Pipe()
		t.Cleanup(func() {
			_ = peerWriter.Close()
			_ = peerReader.Close()
		})
		conn := a.NewConnection(staller, peerReader)
		// Initialize WITHOUT ClientCapabilities.Session.Compaction.
		_, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{
			ProtocolVersion:    acpsdk.ProtocolVersionNumber,
			ClientCapabilities: acpsdk.ClientCapabilities{},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, a.Stop(t.Context())) })

		toolCall := tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "read_file", Arguments: `{}`}}
		toolDef := tools.Tool{Name: "read_file"}
		toolCallWritten := make(chan struct{})
		var toolOnce sync.Once
		staller.onMatch = func(p []byte) {
			if bytes.Contains(p, []byte(`"tool_call"`)) {
				toolOnce.Do(func() { close(toolCallWritten) })
			}
		}

		rt := &gatedStreamRuntime{
			commandRuntime: &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {}}},
			streamFn: func(_ context.Context, _ *session.Session) <-chan runtime.Event {
				ch := make(chan runtime.Event, 3)
				go func() {
					defer close(ch)
					ch <- runtime.ToolCall(toolCall, toolDef, "root")
					<-toolCallWritten
					_ = a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: acpsdk.SessionId(testSessionID)})
					ch <- runtime.ToolCallResponse("call-1", toolDef, &tools.ToolCallResult{Output: "done"}, "done", "root")
					ch <- runtime.SessionSummaryWithID(testSessionID, "cmp-no-cap", "private summary", "root", 0, 0, "", nil)
				}()
				return ch
			},
		}

		sess := session.New(session.WithID(testSessionID), session.WithWorkingDir(wd))
		require.NoError(t, store.AddSession(t.Context(), sess))
		acpSess := &Session{id: testSessionID, sess: sess, rt: rt, workingDir: wd}
		_, stored, err := registerTestSession(t.Context(), a, acpSess)
		require.NoError(t, err)
		require.True(t, stored)

		promptDone := make(chan struct {
			resp acpsdk.PromptResponse
			err  error
		}, 1)
		go func() {
			resp, err := a.Prompt(t.Context(), promptRequest("hello"))
			promptDone <- struct {
				resp acpsdk.PromptResponse
				err  error
			}{resp: resp, err: err}
		}()

		// Wait until toolCalls.interrupt is writing tool_call_update, then advance past
		// compactionTeardownTimeout (20ms) before releasing it.
		<-toolUpdateDelayed
		time.Sleep(100 * time.Millisecond) //nolint:forbidigo // advances fake synctest clock past 20ms compactionTeardownTimeout
		synctest.Wait()
		require.NoError(t, a.boundedWriter.failed(), "absent compaction capability must not arm teardown watchdog")
		select {
		case <-conn.Done():
			t.Fatal("absent compaction capability must not disconnect peer during tool cleanup")
		default:
		}

		close(releaseToolUpdate)
		res := <-promptDone
		require.NoError(t, res.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, res.resp.StopReason)
		assert.Contains(t, staller.snapshot(), `"tool_call_update"`)
		assert.NotContains(t, staller.snapshot(), `"compaction_update"`)
	})
}
