package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/api"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

// summaryModel is a scripted provider for the compaction summary call: it
// answers every request with reply, or fails with err when set. It can be
// cloned (the compactor clones the agent model with summary options).
type summaryModel struct {
	reply string
	err   error
	calls atomic.Int32

	// When gate is set, each call signals entered and then blocks until
	// gate is closed or the request context is canceled.
	gate    chan struct{}
	entered chan struct{}
}

func (m *summaryModel) ID() modelsdev.ID { return modelsdev.ParseIDOrZero("test/summary-model") }

func (m *summaryModel) CreateChatCompletionStream(ctx context.Context, _ []chat.Message, _ []tools.Tool) (chat.MessageStream, error) {
	m.calls.Add(1)
	if m.gate != nil {
		select {
		case m.entered <- struct{}{}:
		default:
		}
		select {
		case <-m.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if m.err != nil {
		return nil, m.err
	}
	return &oneShotStream{reply: m.reply}, nil
}

func (m *summaryModel) BaseConfig() base.Config {
	cfg := base.Config{}
	cfg.RebuildProvider = func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) { return m, nil }
	return cfg
}

func (m *summaryModel) MaxTokens() int { return 0 }

// knownContextStore reports a fixed context window so LLM compaction can
// size its budget, and no pricing.
type knownContextStore struct{ runtime.ModelStore }

func (knownContextStore) GetModel(context.Context, modelsdev.ID) (*modelsdev.Model, error) {
	return &modelsdev.Model{Limit: modelsdev.Limit{Context: 128_000, Output: 8_000}}, nil
}

// compactServer is a server whose session is attached to a real
// LocalRuntime backed by a scripted summary model, so the endpoint
// exercises the exact compaction path the TUI's /compact uses.
type compactServer struct {
	addr  string
	sm    *SessionManager
	store session.Store
	sess  *session.Session
	model *summaryModel
	rt    *runtime.LocalRuntime
	att   *RuntimeAttachment
}

func newCompactServer(t *testing.T, model *summaryModel, sess *session.Session) *compactServer {
	t.Helper()
	return newCompactServerWith(t, model, sess, nil)
}

// gatedSummaryModel returns a summary model whose calls block until the
// returned release func is called.
func gatedSummaryModel(reply string) (*summaryModel, func()) {
	m := &summaryModel{reply: reply, gate: make(chan struct{}), entered: make(chan struct{}, 1)}
	var once sync.Once
	return m, func() { once.Do(func() { close(m.gate) }) }
}

func newCompactServerWith(t *testing.T, model *summaryModel, sess *session.Session, agentOpts []agent.Opt, rtOpts ...runtime.Opt) *compactServer {
	t.Helper()
	ctx := t.Context()

	store := session.NewInMemorySessionStore()
	require.NoError(t, store.AddSession(ctx, sess))

	tm := team.New(team.WithAgents(agent.New("root", "root", append([]agent.Opt{agent.WithModel(model)}, agentOpts...)...)))
	rt, err := runtime.NewLocalRuntime(ctx, tm, append([]runtime.Opt{
		runtime.WithSessionCompaction(false),
		runtime.WithModelStore(knownContextStore{}),
		runtime.WithSessionStore(store),
	}, rtOpts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	att := sm.AttachRuntime(ctx, sess.ID, rt, sess)
	return &compactServer{
		addr:  startAttachedServer(t, ctx, sm),
		sm:    sm,
		store: store,
		sess:  sess,
		model: model,
		rt:    rt,
		att:   att,
	}
}

func conversationSession() *session.Session {
	sess := session.New(session.WithNonInteractive(true))
	sess.AddMessage(session.UserMessage("Please refactor the parser."))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "Done: the parser now uses a table."}))
	sess.AddMessage(session.UserMessage("Now add tests."))
	sess.AddMessage(session.NewAgentMessage("root", &chat.Message{Role: chat.MessageRoleAssistant, Content: "Added table-driven tests."}))
	sess.SetUsage(12_000, 3_000)
	return sess
}

// postCompact POSTs to /compact and returns the status code and body.
// A nil payload sends no body at all (like the remote runtime client).
func postCompact(t *testing.T, addr, sessionID string, payload any, contentType string) (int, []byte) {
	t.Helper()
	var body io.Reader = http.NoBody
	if payload != nil {
		buf, err := json.Marshal(payload)
		require.NoError(t, err)
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, addr+"/api/sessions/"+sessionID+"/compact", body)
	require.NoError(t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := newTestHTTPClient(t).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, out
}

func TestCompactSession_Compacts(t *testing.T) {
	t.Parallel()

	s := newCompactServer(t, &summaryModel{reply: "Refactored the parser and added tests."}, conversationSession())

	status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
	require.Equal(t, http.StatusOK, status, string(body))

	var got api.CompactSessionResponse
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, s.sess.ID, got.SessionID)
	assert.Equal(t, api.CompactionStatusCompacted, got.Status)
	assert.Empty(t, got.Reason)
	assert.Equal(t, "Refactored the parser and added tests.", got.Summary)
	assert.Equal(t, int64(12_000), got.InputTokensBefore)
	assert.Equal(t, int64(3_000), got.OutputTokensBefore)
	assert.Less(t, got.InputTokensAfter, got.InputTokensBefore, "the summary must replace the history's input tally")
	assert.Zero(t, got.OutputTokensAfter)
	assert.Equal(t, int32(1), s.model.calls.Load())

	// The runtime persisted the summary through the server's store.
	stored, err := s.store.GetSession(t.Context(), s.sess.ID)
	require.NoError(t, err)
	var summaries []string
	for _, item := range stored.Messages {
		if item.Summary != "" {
			summaries = append(summaries, item.Summary)
		}
	}
	assert.Equal(t, []string{"Refactored the parser and added tests."}, summaries)

	// Compaction events reach /events subscribers through the session's log.
	types := loggedEventTypes(t, s.sm, s.sess.ID)
	assert.Contains(t, types, "*runtime.SessionCompactionEvent")
	assert.Contains(t, types, "*runtime.SessionSummaryEvent")
	assert.Contains(t, types, "*runtime.TokenUsageEvent")
}

// loggedEventTypes replays the session's event log and returns the Go types
// of the events appended so far.
func loggedEventTypes(t *testing.T, sm *SessionManager, sessionID string) []string {
	t.Helper()
	last, ok := sm.LastEventSeq(sessionID)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var types []string
	sm.StreamEvents(ctx, sessionID, nil, func(seq uint64, event any) {
		types = append(types, fmt.Sprintf("%T", event))
		if seq >= last {
			cancel()
		}
	})
	return types
}

func TestCompactSession_ForwardsAdditionalPrompt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := conversationSession()
	require.NoError(t, store.AddSession(ctx, sess))
	fake := &compactingRuntime{}
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	sm.AttachRuntime(ctx, sess.ID, fake, sess)
	addr := startAttachedServer(t, ctx, sm)

	status, body := postCompact(t, addr, sess.ID, api.CompactSessionRequest{AdditionalPrompt: "focus on tests"}, "application/json")
	require.Equal(t, http.StatusOK, status, string(body))
	assert.Equal(t, "focus on tests", fake.prompt.Load())

	// A body that is not JSON is rejected like on other JSON endpoints.
	status, _ = postCompact(t, addr, sess.ID, api.CompactSessionRequest{}, "text/plain")
	assert.Equal(t, http.StatusUnsupportedMediaType, status)
}

func TestCompactSession_EmptySessionIsSkipped(t *testing.T) {
	t.Parallel()

	s := newCompactServer(t, &summaryModel{reply: "should not be used"}, session.New(session.WithNonInteractive(true)))

	status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
	require.Equal(t, http.StatusOK, status, string(body))

	var got api.CompactSessionResponse
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, api.CompactionStatusSkipped, got.Status)
	assert.Equal(t, skipReasonNoop, got.Reason)
	assert.Empty(t, got.Summary)
	assert.Zero(t, s.model.calls.Load(), "an empty session must not reach the model")
}

func TestCompactSession_ModelFailureIs500(t *testing.T) {
	t.Parallel()

	s := newCompactServer(t, &summaryModel{err: errors.New("provider exploded")}, conversationSession())

	status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Contains(t, string(body), "provider exploded")

	stored, err := s.store.GetSession(t.Context(), s.sess.ID)
	require.NoError(t, err)
	for _, item := range stored.Messages {
		assert.Empty(t, item.Summary, "a failed compaction must not write a summary")
	}
}

func TestCompactSession_UnknownSessionIs404(t *testing.T) {
	t.Parallel()

	s := newCompactServer(t, &summaryModel{reply: "unused"}, conversationSession())

	status, body := postCompact(t, s.addr, "does-not-exist", nil, "")
	assert.Equal(t, http.StatusNotFound, status, string(body))
}

func TestCompactSession_StoredSessionWithoutRuntimeIs409(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := conversationSession()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	addr := startAttachedServer(t, ctx, sm)

	status, body := postCompact(t, addr, sess.ID, nil, "")
	assert.Equal(t, http.StatusConflict, status, string(body))
	assert.Contains(t, string(body), ErrSessionNotRunning.Error())
}

func TestCompactSession_StreamingSessionIs409(t *testing.T) {
	t.Parallel()

	s := newCompactServer(t, &summaryModel{reply: "unused"}, conversationSession())

	// Hold the stream guard exactly like an in-flight RunStream does.
	s.att.Lock()
	status, body := postCompact(t, s.addr, s.sess.ID, nil, "")
	s.att.Unlock()
	assert.Equal(t, http.StatusConflict, status, string(body))
	assert.Contains(t, string(body), ErrSessionBusy.Error())
	assert.Zero(t, s.model.calls.Load())

	// Once the stream is done the compaction goes through.
	status, body = postCompact(t, s.addr, s.sess.ID, nil, "")
	assert.Equal(t, http.StatusOK, status, string(body))
}

func TestCompactSession_CompactionInProgressIs409(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store := session.NewInMemorySessionStore()
	sess := conversationSession()
	require.NoError(t, store.AddSession(ctx, sess))
	sm := NewSessionManager(ctx, config.Sources{}, store, 0, &config.RuntimeConfig{})
	sm.AttachRuntime(ctx, sess.ID, &compactingRuntime{err: runtime.ErrCompactionInProgress}, sess)
	addr := startAttachedServer(t, ctx, sm)

	status, body := postCompact(t, addr, sess.ID, nil, "")
	assert.Equal(t, http.StatusConflict, status, string(body))
}

// compactingRuntime implements the sessionCompactor capability without a
// model: it records the prompt and either fails or applies a canned summary.
type compactingRuntime struct {
	fakeRuntime

	err    error
	prompt atomic.Value
}

func (f *compactingRuntime) CompactSession(_ context.Context, sess *session.Session, additionalPrompt string, events runtime.EventSink, _ ...runtime.CompactOption) (*runtime.CompactionResult, error) {
	f.prompt.Store(additionalPrompt)
	if f.err != nil {
		return nil, f.err
	}
	events.Emit(runtime.SessionCompaction(sess.ID, "started", "root"))
	events.Emit(runtime.SessionSummary(sess.ID, "canned summary", "root", 0, 0, "", nil))
	events.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
	return &runtime.CompactionResult{Status: runtime.CompactionCompacted, Summary: "canned summary"}, nil
}

var _ sessionCompactor = (*compactingRuntime)(nil)
