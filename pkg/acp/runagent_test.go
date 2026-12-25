package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentpkg "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/effort"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/runtime/modelcatalog"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/sessiontitle"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
	"github.com/docker/docker-agent/pkg/tools/builtin/todo"
	mcptools "github.com/docker/docker-agent/pkg/tools/mcp"
)

const testSessionID = "acp-test-session"

// fakeRuntime is a minimal runtime.Runtime for driving runAgent, adapted from
// the mock in pkg/app/app_test.go: RunStream replays the configured events and
// Resume records the requests it receives.
type fakeRuntime struct {
	events []runtime.Event
	// onRunStream runs synchronously when RunStream is called, before any
	// event is delivered (e.g. to cancel the turn context).
	onRunStream func()

	mu          sync.Mutex
	resumeCalls []runtime.ResumeRequest
}

var _ runtime.Runtime = (*fakeRuntime)(nil)

// RunStream returns a pre-filled closed channel so no producer goroutine can
// leak when runAgent returns before draining all events.
func (f *fakeRuntime) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	if f.onRunStream != nil {
		f.onRunStream()
	}
	ch := make(chan runtime.Event, len(f.events))
	for _, e := range f.events {
		ch <- e
	}
	close(ch)
	return ch
}

func (f *fakeRuntime) Resume(_ context.Context, req runtime.ResumeRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumeCalls = append(f.resumeCalls, req)
}

func (f *fakeRuntime) resumeRequests() []runtime.ResumeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.resumeCalls)
}

func (f *fakeRuntime) CurrentAgentInfo(context.Context) runtime.CurrentAgentInfo {
	return runtime.CurrentAgentInfo{}
}
func (f *fakeRuntime) CurrentAgentName(context.Context) string                 { return "fake" }
func (f *fakeRuntime) SetCurrentAgent(context.Context, string) error           { return nil }
func (f *fakeRuntime) CurrentAgentTools(context.Context) ([]tools.Tool, error) { return nil, nil }
func (f *fakeRuntime) CurrentAgentToolsetStatuses() []tools.ToolsetStatus      { return nil }
func (f *fakeRuntime) RestartToolset(context.Context, string) error            { return nil }
func (f *fakeRuntime) EmitStartupInfo(context.Context, *session.Session, runtime.EventSink) {
}
func (f *fakeRuntime) EmitAgentInfo(context.Context, runtime.EventSink) {}
func (f *fakeRuntime) ResetStartupInfo()                                {}
func (f *fakeRuntime) Run(context.Context, *session.Session) ([]session.Message, error) {
	return nil, nil
}

func (f *fakeRuntime) ResumeElicitation(context.Context, tools.ElicitationAction, map[string]any, ...string) error {
	return nil
}
func (f *fakeRuntime) SessionStore() session.Store { return nil }
func (f *fakeRuntime) Summarize(context.Context, *session.Session, string, runtime.EventSink) {
}
func (f *fakeRuntime) PermissionsInfo() *runtime.PermissionsInfo      { return nil }
func (f *fakeRuntime) CurrentAgentSkillsToolset() *skillstool.ToolSet { return nil }
func (f *fakeRuntime) RunSkillFork(context.Context, *session.Session, skillstool.RunSkillArgs, runtime.EventSink) (*tools.ToolCallResult, error) {
	return nil, nil
}

func (f *fakeRuntime) CurrentMCPPrompts(context.Context) map[string]mcptools.PromptInfo {
	return nil
}

func (f *fakeRuntime) ExecuteMCPPrompt(context.Context, string, map[string]string) (string, error) {
	return "", nil
}

func (f *fakeRuntime) UpdateSessionTitle(context.Context, *session.Session, string) error {
	return nil
}
func (f *fakeRuntime) TitleGenerator(context.Context) *sessiontitle.Generator { return nil }
func (f *fakeRuntime) Steer(context.Context, runtime.QueuedMessage) error     { return nil }
func (f *fakeRuntime) FollowUp(context.Context, runtime.QueuedMessage) error  { return nil }
func (f *fakeRuntime) QueueStatus() runtime.QueueStatus                       { return runtime.QueueStatus{} }
func (f *fakeRuntime) TogglePause(context.Context) (bool, error)              { return false, nil }
func (f *fakeRuntime) SetAgentModel(context.Context, string, string) error    { return nil }
func (f *fakeRuntime) CycleAgentThinkingLevel(context.Context, string) (effort.Level, error) {
	return "", runtime.ErrUnsupported
}

func (f *fakeRuntime) SetAgentThinkingLevel(context.Context, string, effort.Level) (effort.Level, error) {
	return "", runtime.ErrUnsupported
}
func (f *fakeRuntime) AvailableModels(context.Context) []modelcatalog.ModelChoice { return nil }
func (f *fakeRuntime) SupportsModelSwitching() bool                               { return false }
func (f *fakeRuntime) OnToolsChanged(func(runtime.Event))                         {}
func (f *fakeRuntime) OnBackgroundEvent(func(runtime.Event))                      {}
func (f *fakeRuntime) OnElicitationRequest(func(runtime.Event))                   {}
func (f *fakeRuntime) Close() error                                               { return nil }

type blockingPromptRuntime struct {
	fakeRuntime

	started       chan int
	firstCanceled chan struct{}
	releaseFirst  chan struct{}
	calls         atomic.Int32
	active        atomic.Int32
	max           atomic.Int32
}

func (r *blockingPromptRuntime) RunStream(ctx context.Context, _ *session.Session) <-chan runtime.Event {
	call := int(r.calls.Add(1))
	current := int(r.active.Add(1))
	for {
		old := r.max.Load()
		if int32(current) <= old || r.max.CompareAndSwap(old, int32(current)) {
			break
		}
	}
	r.started <- call
	ch := make(chan runtime.Event)
	go func() {
		defer close(ch)
		defer r.active.Add(-1)
		<-ctx.Done()
		if call == 1 && r.releaseFirst != nil {
			close(r.firstCanceled)
			<-r.releaseFirst
		}
	}()
	return ch
}

func newPromptTestAgent(t *testing.T, rt runtime.Runtime) (*Agent, *Session, *peerResponder) {
	t.Helper()
	fixture := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
	fixture.agent.sessions = make(map[string]*Session)
	sess := &Session{id: testSessionID, sess: session.New(), rt: rt}
	sess.sess.ID = testSessionID
	fixture.agent.sessions[testSessionID] = sess
	return fixture.agent, sess, fixture.peer
}

func promptRequest(text string) acpsdk.PromptRequest {
	return acpsdk.PromptRequest{
		SessionId: acpsdk.SessionId(testSessionID),
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock(text)},
	}
}

type escapingMediaProvider struct {
	requested string
}

func (p *escapingMediaProvider) ID() modelsdev.ID        { return modelsdev.ParseIDOrZero("test/media") }
func (p *escapingMediaProvider) BaseConfig() base.Config { return base.Config{} }
func (p *escapingMediaProvider) MaxTokens() int          { return 0 }
func (p *escapingMediaProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return &escapingMediaStream{responses: []chat.MessageStreamResponse{
		{Choices: []chat.MessageStreamChoice{{Index: 0, Delta: chat.MessageDelta{
			Content: "completed",
			Media:   []chat.MediaDelta{{Data: []byte("png"), MimeType: "image/png", Name: "provider.png", RequestedPath: p.requested, Size: 3}},
		}}}},
		{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1}},
	}}, nil
}

type escapingMediaStream struct {
	responses []chat.MessageStreamResponse
	index     int
}

func (s *escapingMediaStream) Recv() (chat.MessageStreamResponse, error) {
	if s.index == len(s.responses) {
		return chat.MessageStreamResponse{}, io.EOF
	}
	response := s.responses[s.index]
	s.index++
	return response, nil
}

func (*escapingMediaStream) Close() {}

func TestPrompt_EscapingGeneratedMediaCompletesWithoutElicitation(t *testing.T) {
	workspace := t.TempDir()
	external := filepath.Join(t.TempDir(), "cat.png")
	store := session.NewInMemorySessionStore()
	root := agentpkg.New("root", "You are a test agent", agentpkg.WithModel(&escapingMediaProvider{requested: external}))
	rt, err := runtime.New(t.Context(), team.New(team.WithAgents(root)),
		runtime.WithSessionCompaction(false), runtime.WithSessionStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	rt.OnElicitationRequest(func(runtime.Event) { t.Error("generated media escape must not elicit") })
	agent, sess, peer := newPromptTestAgent(t, rt)
	sess.sess.ID = testSessionID
	sess.sess.WorkingDir = workspace

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	response, err := agent.Prompt(ctx, promptRequest("save the generated image"))
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, response.StopReason)
	assert.NoFileExists(t, external)
	assert.Equal(t, []byte("png"), mustReadACPFile(t, filepath.Join(workspace, "cat.png")))
	stored, err := store.GetSession(t.Context(), testSessionID)
	require.NoError(t, err)
	require.Len(t, stored.GetAllMessages(), 2)
	assistant := stored.GetAllMessages()[1].Message
	assert.Equal(t, "completed", assistant.Content)
	require.Len(t, assistant.MultiContent, 2)
	document := assistant.MultiContent[1].Document
	require.NotNil(t, document)
	assert.Equal(t, "cat.png", document.Source.ArtifactPath)
	assert.Equal(t, chat.ArtifactRootWorkspace, document.Source.ArtifactRoot)
	assert.Equal(t, testSessionID, document.Source.ArtifactOwnerSessionID)
	out, ok := peer.out.(*captureWriter)
	require.True(t, ok)
	assert.Contains(t, strings.Join(out.lines(), "\n"), "outside the workspace")
	assert.Empty(t, peer.recordedRequests())
}

func mustReadACPFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return b
}

func TestPromptReplacementCancelsQueuedTurnWithoutSideEffects(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rt := &blockingPromptRuntime{
			started:       make(chan int, 2),
			firstCanceled: make(chan struct{}),
			releaseFirst:  make(chan struct{}),
		}
		agent, sess, peer := newPromptTestAgent(t, rt)
		agent.clientFS.ReadTextFile = true
		peer.readTextFile = func(req acpsdk.ReadTextFileRequest) acpsdk.ReadTextFileResponse {
			return acpsdk.ReadTextFileResponse{Content: "resource contents"}
		}

		firstDone := promptAsync(agent, t.Context(), promptRequest("first"))
		require.Equal(t, 1, <-rt.started)

		second := promptRequest("second")
		second.Prompt = []acpsdk.ContentBlock{{ResourceLink: &acpsdk.ContentBlockResourceLink{
			Type: "resource_link", Name: "second.txt", Uri: "second.txt",
		}}}
		secondDone := promptAsync(agent, t.Context(), second)
		<-rt.firstCanceled

		thirdDone := promptAsync(agent, t.Context(), promptRequest("third"))
		secondResult := <-secondDone
		require.NoError(t, secondResult.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, secondResult.response.StopReason)

		assert.Equal(t, int32(1), rt.calls.Load())
		assert.Empty(t, peer.recordedReadRequests())
		assert.Equal(t, []string{"first"}, sessionUserMessages(sess.sess))

		close(rt.releaseFirst)
		firstResult := <-firstDone
		require.NoError(t, firstResult.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, firstResult.response.StopReason)
		require.Equal(t, 2, <-rt.started)

		require.NoError(t, agent.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: testSessionID}))
		thirdResult := <-thirdDone
		require.NoError(t, thirdResult.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, thirdResult.response.StopReason)
		assert.Equal(t, int32(1), rt.max.Load())
		assert.Equal(t, []string{"first", "third"}, sessionUserMessages(sess.sess))
	})
}

func TestPromptRejectsCanceledContextBeforeAdmission(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rt := &blockingPromptRuntime{started: make(chan int, 1)}
		agent, sess, _ := newPromptTestAgent(t, rt)

		firstDone := promptAsync(agent, t.Context(), promptRequest("first"))
		<-rt.started

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		result := <-promptAsync(agent, ctx, promptRequest("canceled"))
		require.NoError(t, result.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, result.response.StopReason)
		assert.Equal(t, int32(1), rt.calls.Load())
		assert.Equal(t, []string{"first"}, sessionUserMessages(sess.sess))

		select {
		case result := <-firstDone:
			t.Fatalf("canceled prompt superseded the active turn: %+v", result)
		case <-time.After(50 * time.Millisecond):
		}

		require.NoError(t, agent.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: testSessionID}))
		firstResult := <-firstDone
		require.NoError(t, firstResult.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, firstResult.response.StopReason)
	})
}

func TestCloseSessionCancelsActiveAndQueuedPrompts(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rt := &blockingPromptRuntime{
			started:       make(chan int, 1),
			firstCanceled: make(chan struct{}),
			releaseFirst:  make(chan struct{}),
		}
		agent, sess, _ := newPromptTestAgent(t, rt)

		firstDone := promptAsync(agent, t.Context(), promptRequest("first"))
		<-rt.started
		secondDone := promptAsync(agent, t.Context(), promptRequest("second"))
		<-rt.firstCanceled

		closeDone := closeSessionAsync(agent, t.Context(), testSessionID)
		secondResult := <-secondDone
		require.ErrorContains(t, secondResult.err, "not found")
		assert.Empty(t, secondResult.response.StopReason)
		assert.Equal(t, int32(1), rt.calls.Load())
		assert.Equal(t, []string{"first"}, sessionUserMessages(sess.sess))

		close(rt.releaseFirst)
		firstResult := <-firstDone
		require.NoError(t, firstResult.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, firstResult.response.StopReason)
		require.NoError(t, <-closeDone)
		assert.Empty(t, agent.sessions)
	})
}

type promptResult struct {
	response acpsdk.PromptResponse
	err      error
}

func promptAsync(agent *Agent, ctx context.Context, req acpsdk.PromptRequest) <-chan promptResult {
	done := make(chan promptResult, 1)
	go func() {
		response, err := agent.Prompt(ctx, req)
		done <- promptResult{response: response, err: err}
	}()
	return done
}

func sessionUserMessages(sess *session.Session) []string {
	var messages []string
	for _, item := range sess.GetAllMessages() {
		if item.Message.Role == chat.MessageRoleUser {
			messages = append(messages, item.Message.Content)
		}
	}
	return messages
}

// captureWriter is a goroutine-safe sink for the connection's outbound
// line-delimited JSON-RPC messages. failOn, when set, is called with the
// 1-based write index and can inject write failures.
type captureWriter struct {
	failOn func(n int) error

	mu     sync.Mutex
	writes int
	buf    bytes.Buffer
}

func (w *captureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	if w.failOn != nil {
		if err := w.failOn(w.writes); err != nil {
			return 0, err
		}
	}
	return w.buf.Write(p)
}

func (w *captureWriter) lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var lines []string
	for line := range strings.SplitSeq(w.buf.String(), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// peerResponder plays the ACP client side of the connection's outbound
// stream. Notifications pass through to the capture writer; supported requests
// are decoded, recorded, and answered on the peer pipe.
type peerResponder struct {
	t            *testing.T
	out          io.Writer // outbound notifications, usually a captureWriter
	peer         io.Writer // write half of the connection's inbound peer pipe
	respond      func(req acpsdk.RequestPermissionRequest) any
	readTextFile func(req acpsdk.ReadTextFileRequest) acpsdk.ReadTextFileResponse

	mu           sync.Mutex
	requests     []acpsdk.RequestPermissionRequest
	readRequests []acpsdk.ReadTextFileRequest
}

// Write receives exactly one line-delimited JSON-RPC message per call: the
// SDK marshals each message and writes it in a single call under its write
// mutex. A batched write would fail to parse and fail the test loudly.
func (p *peerResponder) Write(b []byte) (int, error) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(b, &msg); err != nil {
		p.t.Errorf("peer received malformed JSON-RPC message %q: %v", b, err)
		return 0, err
	}
	if len(msg.ID) == 0 {
		return p.out.Write(b)
	}
	if msg.Method == acpsdk.ClientMethodFsReadTextFile && p.readTextFile != nil {
		var req acpsdk.ReadTextFileRequest
		if err := json.Unmarshal(msg.Params, &req); err != nil {
			p.t.Errorf("peer failed to decode %s params: %v", msg.Method, err)
			return 0, err
		}
		p.mu.Lock()
		p.readRequests = append(p.readRequests, req)
		p.mu.Unlock()
		if err := p.reply(msg.ID, p.readTextFile(req)); err != nil {
			p.t.Errorf("peer failed to answer %s: %v", msg.Method, err)
			return 0, err
		}
		return len(b), nil
	}
	if msg.Method != "session/request_permission" || p.respond == nil {
		err := fmt.Errorf("peer cannot answer JSON-RPC request %q (id %s)", msg.Method, msg.ID)
		p.t.Error(err)
		return 0, err
	}

	var req acpsdk.RequestPermissionRequest
	if err := json.Unmarshal(msg.Params, &req); err != nil {
		p.t.Errorf("peer failed to decode %s params: %v", msg.Method, err)
		return 0, err
	}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	if err := p.reply(msg.ID, p.respond(req)); err != nil {
		p.t.Errorf("peer failed to answer %s: %v", msg.Method, err)
		return 0, err
	}
	return len(b), nil
}

// reply writes a JSON-RPC response with the given request ID and result into
// the peer pipe. The pipe write only blocks until the connection's receive
// loop consumes the line, which it does continuously until cleanup.
func (p *peerResponder) reply(id json.RawMessage, result any) error {
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("marshal result: %w", err)
	}
	response, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
	}{JSONRPC: "2.0", ID: id, Result: resultJSON})
	if err != nil {
		return fmt.Errorf("marshal response: %w", err)
	}
	_, err = p.peer.Write(append(response, '\n'))
	return err
}

func (p *peerResponder) recordedRequests() []acpsdk.RequestPermissionRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

func (p *peerResponder) recordedReadRequests() []acpsdk.ReadTextFileRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.readRequests)
}

// permissionSelected is the JSON-RPC result for a user picking optionID.
func permissionSelected(optionID string) acpsdk.RequestPermissionResponse {
	return acpsdk.RequestPermissionResponse{Outcome: acpsdk.RequestPermissionOutcome{
		Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: acpsdk.PermissionOptionId(optionID)},
	}}
}

// permissionCancelled is the JSON-RPC result for a cancelled prompt turn.
func permissionCancelled() acpsdk.RequestPermissionResponse {
	return acpsdk.RequestPermissionResponse{Outcome: acpsdk.RequestPermissionOutcome{
		Cancelled: &acpsdk.RequestPermissionOutcomeCancelled{},
	}}
}

// runAgentFixture wires an Agent to a real SDK AgentSideConnection whose
// outbound messages flow through a peerResponder: notifications land in the
// captureWriter, and session/request_permission requests are answered over
// the peer pipe. Without a respond function the peer stays idle and only
// keeps the connection's receive loop alive until cleanup.
type runAgentFixture struct {
	agent *Agent
	sess  *Session
	rt    *fakeRuntime
	out   *captureWriter
	peer  *peerResponder
}

func newRunAgentFixture(t *testing.T, rt *fakeRuntime, out *captureWriter) *runAgentFixture {
	t.Helper()
	return newRunAgentFixtureWithPermissions(t, rt, out, nil)
}

// newRunAgentFixtureWithPermissions additionally installs respond as the
// peer-side handler for session/request_permission requests; its return
// value is marshaled as the JSON-RPC result the client answers with.
func newRunAgentFixtureWithPermissions(t *testing.T, rt *fakeRuntime, out *captureWriter, respond func(acpsdk.RequestPermissionRequest) any) *runAgentFixture {
	t.Helper()

	acpAgent := &Agent{sessions: make(map[string]*Session)}
	peerReader, peerWriter := io.Pipe()
	peer := &peerResponder{t: t, out: out, peer: peerWriter, respond: respond}
	conn := acpsdk.NewAgentSideConnection(acpAgent, peer, peerReader)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	acpAgent.SetAgentConnection(conn)

	t.Cleanup(func() {
		_ = peerWriter.Close()
		select {
		case <-conn.Done():
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for ACP connection shutdown")
		}
	})

	sess := session.New()
	sess.ID = testSessionID
	return &runAgentFixture{
		agent: acpAgent,
		sess:  &Session{id: testSessionID, sess: sess, rt: rt},
		rt:    rt,
		out:   out,
		peer:  peer,
	}
}

func (f *runAgentFixture) runAgent(ctx context.Context, s *Session) error {
	_, err := f.agent.runAgent(ctx, s)
	return err
}

// sessionUpdates parses the captured JSON-RPC notifications and returns the
// decoded session updates in emission order.
func (f *runAgentFixture) sessionUpdates(t *testing.T) []acpsdk.SessionUpdate {
	t.Helper()

	var updates []acpsdk.SessionUpdate
	for _, line := range f.out.lines() {
		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &msg))
		require.Equal(t, "2.0", msg.JSONRPC)
		require.Equal(t, "session/update", msg.Method)

		var notification acpsdk.SessionNotification
		require.NoError(t, json.Unmarshal(msg.Params, &notification))
		require.Equal(t, acpsdk.SessionId(testSessionID), notification.SessionId)
		updates = append(updates, notification.Update)
	}
	return updates
}

func requireAvailableCommands(t *testing.T, update acpsdk.SessionUpdate) {
	t.Helper()

	require.NotNil(t, update.AvailableCommandsUpdate)
	names := make([]string, 0, len(update.AvailableCommandsUpdate.AvailableCommands))
	for _, cmd := range update.AvailableCommandsUpdate.AvailableCommands {
		names = append(names, cmd.Name)
	}
	assert.Equal(t, []string{"compact", "usage"}, names)
}

func agentMessageText(t *testing.T, update acpsdk.SessionUpdate) string {
	t.Helper()

	require.NotNil(t, update.AgentMessageChunk)
	require.NotNil(t, update.AgentMessageChunk.Content.Text)
	return update.AgentMessageChunk.Content.Text.Text
}

func TestRunAgent_EmitsAvailableCommandsFirst(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})

		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := f.sessionUpdates(t)
		require.Len(t, updates, 1)
		requireAvailableCommands(t, updates[0])
	})
}

func TestRunAgent_StreamsAssistantAndDiagnosticEvents(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.AgentChoice("root", testSessionID, "Hello"),
			runtime.AgentChoiceReasoning("root", testSessionID, "pondering"),
			runtime.Error("boom"),
			runtime.Warning("careful", "root"),
			runtime.ModelFallback("root", "gpt-5", "gpt-4o", "rate limited", 1, 3),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})

		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := f.sessionUpdates(t)
		require.Len(t, updates, 6)
		requireAvailableCommands(t, updates[0])

		assert.Equal(t, "Hello", agentMessageText(t, updates[1]))

		require.NotNil(t, updates[2].AgentThoughtChunk)
		require.NotNil(t, updates[2].AgentThoughtChunk.Content.Text)
		assert.Equal(t, "pondering", updates[2].AgentThoughtChunk.Content.Text.Text)

		assert.Equal(t, "\n\nError: boom\n", agentMessageText(t, updates[3]))
		assert.Equal(t, "\nWarning: careful\n", agentMessageText(t, updates[4]))
		assert.Equal(t, "\nModel gpt-5 failed, falling back to gpt-4o (rate limited)\n", agentMessageText(t, updates[5]))

		assert.Empty(t, rt.resumeRequests())
	})
}

func TestRunAgent_SessionTitleUpdate(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.SessionTitle(testSessionID, "Refactor plan"),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})

		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := f.sessionUpdates(t)
		require.Len(t, updates, 2)
		require.NotNil(t, updates[1].SessionInfoUpdate)
		require.NotNil(t, updates[1].SessionInfoUpdate.Title)
		assert.Equal(t, "Refactor plan", *updates[1].SessionInfoUpdate.Title)
	})
}

func TestRunAgent_TokenUsageUpdates(t *testing.T) {
	t.Parallel()

	t.Run("with cost", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.NewTokenUsageEvent(testSessionID, "root", &runtime.Usage{
					ContextLength: 1234,
					ContextLimit:  200000,
					Cost:          0.75,
				}),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})

			require.NoError(t, f.runAgent(t.Context(), f.sess))

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 2)
			require.NotNil(t, updates[1].UsageUpdate)
			assert.Equal(t, 200000, updates[1].UsageUpdate.Size)
			assert.Equal(t, 1234, updates[1].UsageUpdate.Used)
			require.NotNil(t, updates[1].UsageUpdate.Cost)
			assert.Equal(t, acpsdk.Cost{Amount: 0.75, Currency: "USD"}, *updates[1].UsageUpdate.Cost)
		})
	})

	t.Run("without cost", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.NewTokenUsageEvent(testSessionID, "root", &runtime.Usage{
					ContextLength: 42,
					ContextLimit:  1000,
				}),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})

			require.NoError(t, f.runAgent(t.Context(), f.sess))

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 2)
			require.NotNil(t, updates[1].UsageUpdate)
			assert.Equal(t, 1000, updates[1].UsageUpdate.Size)
			assert.Equal(t, 42, updates[1].UsageUpdate.Used)
			assert.Nil(t, updates[1].UsageUpdate.Cost)
		})
	})

	t.Run("nil usage emits nothing", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.NewTokenUsageEvent(testSessionID, "root", nil),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})

			require.NoError(t, f.runAgent(t.Context(), f.sess))

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 1)
			requireAvailableCommands(t, updates[0])
		})
	})
}

func TestRunAgent_ToolCallLifecycle(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		shellTool := tools.Tool{Name: "shell", Annotations: tools.ToolAnnotations{Title: "Run Shell"}}
		editTool := tools.Tool{Name: "edit_file"}
		wd := t.TempDir()
		editPath := filepath.Join(wd, "f.go")
		editResult := &tools.ToolCallResult{Output: "ok", Meta: &fileChange{path: editPath, oldText: new("a"), newText: "b"}}
		editArgs := `{"path":"/tmp/f.go","edits":[{"oldText":"a","newText":"b"}]}`

		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCall(tools.ToolCall{
				ID:       "call-1",
				Function: tools.FunctionCall{Name: "shell", Arguments: `{"command":"ls","path":"."}`},
			}, shellTool, "root"),
			runtime.ToolCallResponse("call-1", shellTool, tools.ResultSuccess("file.txt"), "file.txt", "root"),
			runtime.ToolCall(tools.ToolCall{
				ID:       "call-2",
				Function: tools.FunctionCall{Name: "shell", Arguments: `{"command":"rm"}`},
			}, shellTool, "root"),
			runtime.ToolCallResponse("call-2", shellTool, tools.ResultError("denied"), "denied", "root"),
			runtime.ToolCall(tools.ToolCall{
				ID:       "call-3",
				Function: tools.FunctionCall{Name: "edit_file", Arguments: editArgs},
			}, editTool, "root"),
			runtime.ToolCallResponse("call-3", editTool, editResult, "ok", "root"),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})
		f.sess.workingDir = wd

		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := f.sessionUpdates(t)
		require.Len(t, updates, 7)
		requireAvailableCommands(t, updates[0])

		start := updates[1].ToolCall
		require.NotNil(t, start)
		assert.NotEmpty(t, start.ToolCallId)
		assert.Equal(t, "Run Shell: ls", start.Title)
		assert.Equal(t, acpsdk.ToolKindExecute, start.Kind)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, start.Status)
		assert.Equal(t, map[string]any{"command": "ls", "path": "."}, start.RawInput)
		assert.Equal(t, []acpsdk.ToolCallLocation{{Path: wd}}, start.Locations)

		completed := updates[2].ToolCallUpdate
		require.NotNil(t, completed)
		assert.Equal(t, start.ToolCallId, completed.ToolCallId)
		require.NotNil(t, completed.Status)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *completed.Status)
		require.Len(t, completed.Content, 1)
		require.NotNil(t, completed.Content[0].Content)
		require.NotNil(t, completed.Content[0].Content.Content.Text)
		assert.Equal(t, "file.txt", completed.Content[0].Content.Content.Text.Text)
		assert.Equal(t, map[string]any{"content": "file.txt"}, completed.RawOutput)

		require.NotNil(t, updates[3].ToolCall)
		failed := updates[4].ToolCallUpdate
		require.NotNil(t, failed)
		assert.Equal(t, updates[3].ToolCall.ToolCallId, failed.ToolCallId)
		require.NotNil(t, failed.Status)
		assert.Equal(t, acpsdk.ToolCallStatusFailed, *failed.Status)

		editStart := updates[5].ToolCall
		require.NotNil(t, editStart)
		assert.Equal(t, acpsdk.ToolKindEdit, editStart.Kind)

		editDone := updates[6].ToolCallUpdate
		require.NotNil(t, editDone)
		require.NotNil(t, editDone.Status)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *editDone.Status)
		require.Len(t, editDone.Content, 2)
		diff := editDone.Content[1].Diff
		require.NotNil(t, diff)
		assert.Equal(t, editPath, diff.Path)
		assert.Equal(t, "b", diff.NewText)
		require.NotNil(t, diff.OldText)
		assert.Equal(t, "a", *diff.OldText)

		assert.Empty(t, rt.resumeRequests())
	})
}

func TestRunAgent_ToolCallResponseWithoutStartCreatesTerminalCall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		for _, failed := range []bool{false, true} {
			result := tools.ResultSuccess("result")
			status := acpsdk.ToolCallStatusCompleted
			if failed {
				result = tools.ResultError("rejected")
				status = acpsdk.ToolCallStatusFailed
			}
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.ToolCallResponse("orphan", tools.Tool{Name: "shell"}, result, result.Output, "root"),
				runtime.AgentChoice("root", testSessionID, "continued"),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})
			require.NoError(t, f.runAgent(t.Context(), f.sess))
			updates := f.sessionUpdates(t)
			require.Len(t, updates, 3)
			require.NotNil(t, updates[1].ToolCall)
			assert.Equal(t, status, updates[1].ToolCall.Status)
			assert.Equal(t, "shell", updates[1].ToolCall.Title)
			assert.Nil(t, updates[1].ToolCall.RawInput)
			assert.Equal(t, "continued", agentMessageText(t, updates[2]))
		}
	})
}

func TestRunAgent_ToolCallConfirmationRequestFields(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		tool := tools.Tool{Name: "shell", Annotations: tools.ToolAnnotations{Title: "Run Shell"}}
		call := tools.ToolCall{
			ID:       "confirm-1",
			Function: tools.FunctionCall{Name: "shell", Arguments: `{"command":"rm -rf /tmp/scratch"}`},
		}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCallConfirmation(call, tool, "root", nil),
			runtime.AgentChoice("root", testSessionID, "approved"),
		}}
		f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any {
			return permissionSelected("allow")
		})

		require.NoError(t, f.runAgent(t.Context(), f.sess))

		reqs := f.peer.recordedRequests()
		require.Len(t, reqs, 1)
		req := reqs[0]
		assert.Equal(t, acpsdk.SessionId(testSessionID), req.SessionId)
		assert.NotEmpty(t, req.ToolCall.ToolCallId)
		require.NotNil(t, req.ToolCall.Title)
		assert.Equal(t, "Run Shell: rm -rf /tmp/scratch", *req.ToolCall.Title)
		require.NotNil(t, req.ToolCall.Kind)
		assert.Equal(t, acpsdk.ToolKindExecute, *req.ToolCall.Kind)
		require.NotNil(t, req.ToolCall.Status)
		assert.Equal(t, acpsdk.ToolCallStatusPending, *req.ToolCall.Status)
		assert.Equal(t, map[string]any{"command": "rm -rf /tmp/scratch"}, req.ToolCall.RawInput)
		assert.Equal(t, []acpsdk.PermissionOption{
			{Kind: acpsdk.PermissionOptionKindAllowOnce, Name: "Allow this action", OptionId: "allow"},
			{Kind: acpsdk.PermissionOptionKindAllowAlways, Name: "Always allow this tool for this session", OptionId: "allow-always"},
			{Kind: acpsdk.PermissionOptionKindRejectOnce, Name: "Skip this action", OptionId: "reject"},
		}, req.Options)

		assert.Equal(t, []runtime.ResumeRequest{{Type: runtime.ResumeTypeApprove}}, rt.resumeRequests())

		// The turn keeps streaming after the permission round trip and the
		// interleaved request does not disturb the captured notifications.
		updates := f.sessionUpdates(t)
		require.Len(t, updates, 4)
		requireAvailableCommands(t, updates[0])
		require.NotNil(t, updates[1].ToolCall)
		assert.Equal(t, req.ToolCall.ToolCallId, updates[1].ToolCall.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusPending, updates[1].ToolCall.Status)
		assert.Equal(t, "approved", agentMessageText(t, updates[2]))
		assert.Equal(t, req.ToolCall.ToolCallId, updates[3].ToolCallUpdate.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusFailed, *updates[3].ToolCallUpdate.Status)
	})
}

func TestRunAgent_ToolCallConfirmationOutcomes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		result     any
		wantResume []runtime.ResumeRequest
	}{
		{
			name:       "allow approves once",
			result:     permissionSelected("allow"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeApprove}},
		},
		{
			name:       "allow-always approves only this tool",
			result:     permissionSelected("allow-always"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeApproveTool, ToolName: "shell"}},
		},
		{
			name:       "reject rejects",
			result:     permissionSelected("reject"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
		{
			name:       "cancelled rejects",
			result:     permissionCancelled(),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				rt := &fakeRuntime{events: []runtime.Event{
					runtime.ToolCallConfirmation(
						tools.ToolCall{ID: "confirm-1", Function: tools.FunctionCall{Name: "shell", Arguments: `{"command":"ls"}`}},
						tools.Tool{Name: "shell"},
						"root",
						nil,
					),
				}}
				f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any {
					return tt.result
				})

				require.NoError(t, f.runAgent(t.Context(), f.sess))

				assert.Equal(t, tt.wantResume, rt.resumeRequests())
				assert.Len(t, f.peer.recordedRequests(), 1)
			})
		})
	}
}

type approvalTestProvider struct {
	mockProvider

	toolNames []string
	next      int
}

func (p *approvalTestProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	if p.next == len(p.toolNames) {
		return &mockStream{responses: []chat.MessageStreamResponse{{
			Choices: []chat.MessageStreamChoice{{
				Delta:        chat.MessageDelta{Content: "Done"},
				FinishReason: chat.FinishReasonStop,
			}},
		}}}, nil
	}
	name := p.toolNames[p.next]
	p.next++
	return &mockStream{responses: []chat.MessageStreamResponse{{
		Choices: []chat.MessageStreamChoice{{
			Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{
				ID:       fmt.Sprintf("call-%d", p.next),
				Type:     "function",
				Function: tools.FunctionCall{Name: name, Arguments: "{}"},
			}}},
			FinishReason: chat.FinishReasonToolCalls,
		}},
	}}}, nil
}

func TestRunAgent_AlwaysAllowKeepsOtherToolsGated(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var executed []string
		handler := func(_ context.Context, call tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
			executed = append(executed, call.Function.Name)
			return tools.ResultSuccess("ok"), nil
		}
		prov := &approvalTestProvider{
			mockProvider: mockProvider{id: modelsdev.NewID("test", "approval")},
			toolNames:    []string{"allowed_tool", "allowed_tool", "other_tool"},
		}
		root := agentpkg.New("root", "You are a test agent", agentpkg.WithModel(prov), agentpkg.WithTools(
			tools.Tool{Name: "allowed_tool", Parameters: map[string]any{"type": "object"}, Handler: handler},
			tools.Tool{Name: "other_tool", Parameters: map[string]any{"type": "object"}, Handler: handler},
		))
		rt, err := runtime.New(t.Context(), team.New(team.WithAgents(root)), runtime.WithSessionCompaction(false))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		f := newRunAgentFixtureWithPermissions(t, &fakeRuntime{}, &captureWriter{}, func(req acpsdk.RequestPermissionRequest) any {
			synctest.Wait()
			if req.ToolCall.Title != nil && *req.ToolCall.Title == "allowed_tool" {
				return permissionSelected("allow-always")
			}
			return permissionSelected("allow")
		})
		f.sess.rt = rt
		f.sess.sess = session.New(
			session.WithUserMessage("Run the tools"),
			session.WithSafetyPolicy(session.SafetyPolicyStrict),
		)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, f.runAgent(ctx, f.sess))

		assert.Equal(t, []string{"allowed_tool", "allowed_tool", "other_tool"}, executed)
		reqs := f.peer.recordedRequests()
		require.Len(t, reqs, 2)
		assert.Equal(t, "allowed_tool", *reqs[0].ToolCall.Title)
		assert.Equal(t, "other_tool", *reqs[1].ToolCall.Title)
		assert.NotEqual(t, reqs[0].ToolCall.ToolCallId, reqs[1].ToolCall.ToolCallId)
		assert.Equal(t, session.SafetyPolicyStrict, f.sess.sess.GetSafetyPolicy())
		perms := f.sess.sess.ClonePermissions()
		require.NotNil(t, perms)
		assert.Equal(t, []string{"allowed_tool"}, perms.Allow)
	})
}

func TestRunAgent_ToolCallConfirmationBadOutcomeFailsRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		result  any
		wantErr string
	}{
		{
			name:    "unexpected selected option",
			result:  permissionSelected("maybe"),
			wantErr: "unexpected permission option: maybe",
		},
		{
			// An empty result leaves both outcome union variants nil.
			name:    "missing outcome",
			result:  map[string]any{},
			wantErr: "unexpected permission outcome",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				rt := &fakeRuntime{events: []runtime.Event{
					runtime.ToolCallConfirmation(
						tools.ToolCall{ID: "confirm-1", Function: tools.FunctionCall{Name: "shell", Arguments: `{"command":"ls"}`}},
						tools.Tool{Name: "shell"},
						"root",
						nil,
					),
					runtime.AgentChoice("root", testSessionID, "never emitted"),
				}}
				f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any {
					return tt.result
				})

				err := f.runAgent(t.Context(), f.sess)
				require.EqualError(t, err, tt.wantErr)

				assert.Empty(t, rt.resumeRequests())
				// The failure must stop the loop before later events are mapped.
				updates := f.sessionUpdates(t)
				require.Len(t, updates, 3)
				requireAvailableCommands(t, updates[0])
				require.NotNil(t, updates[1].ToolCall)
				assert.Equal(t, acpsdk.ToolCallStatusPending, updates[1].ToolCall.Status)
				require.NotNil(t, updates[2].ToolCallUpdate)
				assert.Equal(t, acpsdk.ToolCallStatusFailed, *updates[2].ToolCallUpdate.Status)
			})
		})
	}
}

func TestRunAgent_MaxIterationsReachedRequestFields(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.MaxIterationsReached(25),
		}}
		f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any {
			return permissionSelected("continue")
		})

		require.NoError(t, f.runAgent(t.Context(), f.sess))

		reqs := f.peer.recordedRequests()
		require.Len(t, reqs, 1)
		req := reqs[0]
		assert.Equal(t, acpsdk.SessionId(testSessionID), req.SessionId)
		assert.Equal(t, acpsdk.ToolCallId("max_iterations"), req.ToolCall.ToolCallId)
		require.NotNil(t, req.ToolCall.Title)
		assert.Equal(t, "Maximum iterations (25) reached", *req.ToolCall.Title)
		require.NotNil(t, req.ToolCall.Kind)
		assert.Equal(t, acpsdk.ToolKindExecute, *req.ToolCall.Kind)
		require.NotNil(t, req.ToolCall.Status)
		assert.Equal(t, acpsdk.ToolCallStatusPending, *req.ToolCall.Status)
		assert.Nil(t, req.ToolCall.RawInput)
		assert.Equal(t, []acpsdk.PermissionOption{
			{Kind: acpsdk.PermissionOptionKindAllowOnce, Name: "Continue", OptionId: "continue"},
			{Kind: acpsdk.PermissionOptionKindRejectOnce, Name: "Stop", OptionId: "stop"},
		}, req.Options)

		assert.Equal(t, []runtime.ResumeRequest{{Type: runtime.ResumeTypeApprove}}, rt.resumeRequests())
	})
}

func TestRunAgent_MaxIterationsReachedOutcomes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		result     any
		wantResume []runtime.ResumeRequest
	}{
		{
			name:       "continue approves",
			result:     permissionSelected("continue"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeApprove}},
		},
		{
			name:       "stop rejects",
			result:     permissionSelected("stop"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
		{
			name:       "unknown option rejects",
			result:     permissionSelected("maybe"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
		{
			name:       "empty option rejects",
			result:     permissionSelected(""),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
		{
			name:       "tool approval option rejects",
			result:     permissionSelected("allow"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
		{
			name:       "option IDs are case sensitive",
			result:     permissionSelected("Continue"),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
		{
			name:       "cancelled rejects",
			result:     permissionCancelled(),
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
		{
			// Unlike tool confirmations, a missing selection rejects
			// instead of failing the run.
			name:       "missing selection rejects",
			result:     map[string]any{},
			wantResume: []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				rt := &fakeRuntime{events: []runtime.Event{runtime.MaxIterationsReached(3)}}
				f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any {
					return tt.result
				})

				require.NoError(t, f.runAgent(t.Context(), f.sess))

				assert.Equal(t, tt.wantResume, rt.resumeRequests())
				assert.Len(t, f.peer.recordedRequests(), 1)
			})
		})
	}
}

func TestRunAgent_TodoToolEmitsPlanUpdate(t *testing.T) {
	t.Parallel()

	todoTool := tools.Tool{Name: todo.ToolNameCreateTodos}
	todoCall := tools.ToolCall{
		ID:       "call-1",
		Function: tools.FunctionCall{Name: todo.ToolNameCreateTodos, Arguments: `{"descriptions":["write tests"]}`},
	}

	t.Run("todo metadata becomes a plan", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			result := &tools.ToolCallResult{
				Output: "ok",
				Meta: []todo.Todo{
					{ID: "1", Description: "write tests", Status: "in-progress"},
					{ID: "2", Description: "review", Status: "pending"},
				},
			}
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.ToolCall(todoCall, todoTool, "root"),
				runtime.ToolCallResponse("call-1", todoTool, result, "ok", "root"),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})

			require.NoError(t, f.runAgent(t.Context(), f.sess))

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 4)
			require.NotNil(t, updates[1].ToolCall)
			require.NotNil(t, updates[2].ToolCallUpdate)

			plan := updates[3].Plan
			require.NotNil(t, plan)
			assert.Equal(t, []acpsdk.PlanEntry{
				{Content: "write tests", Status: acpsdk.PlanEntryStatusInProgress, Priority: acpsdk.PlanEntryPriorityMedium},
				{Content: "review", Status: acpsdk.PlanEntryStatusPending, Priority: acpsdk.PlanEntryPriorityMedium},
			}, plan.Entries)
		})
	})

	t.Run("unexpected metadata emits no plan", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			result := &tools.ToolCallResult{Output: "ok", Meta: "not-todos"}
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.ToolCall(todoCall, todoTool, "root"),
				runtime.ToolCallResponse("call-1", todoTool, result, "ok", "root"),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})

			require.NoError(t, f.runAgent(t.Context(), f.sess))

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 3)
			assert.Nil(t, updates[2].Plan)
		})
	})
}

func TestRunAgent_SendUpdateFailureStopsRun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		out := &captureWriter{failOn: func(n int) error {
			if n >= 2 {
				return errors.New("peer gone")
			}
			return nil
		}}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.AgentChoice("root", testSessionID, "one"),
			runtime.AgentChoice("root", testSessionID, "two"),
		}}
		f := newRunAgentFixture(t, rt, out)

		err := f.runAgent(t.Context(), f.sess)
		require.ErrorContains(t, err, "peer gone")

		updates := f.sessionUpdates(t)
		require.Len(t, updates, 1)
		requireAvailableCommands(t, updates[0])
	})
}

func TestRunAgent_AvailableCommandsFailureIsNonFatal(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		out := &captureWriter{failOn: func(n int) error {
			if n == 1 {
				return errors.New("transient failure")
			}
			return nil
		}}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.AgentChoice("root", testSessionID, "hello"),
		}}
		f := newRunAgentFixture(t, rt, out)

		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := f.sessionUpdates(t)
		require.Len(t, updates, 1)
		assert.Equal(t, "hello", agentMessageText(t, updates[0]))
	})
}

func TestRunAgent_ContextCancellationStopsEventLoop(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.AgentChoice("root", testSessionID, "never emitted"),
		}}
		// Cancel the turn after available commands were emitted but before the
		// first event is consumed.
		rt.onRunStream = cancel
		f := newRunAgentFixture(t, rt, &captureWriter{})

		err := f.runAgent(ctx, f.sess)
		require.ErrorIs(t, err, context.Canceled)

		updates := f.sessionUpdates(t)
		require.Len(t, updates, 1)
		requireAvailableCommands(t, updates[0])
		assert.Empty(t, rt.resumeRequests())
	})
}

func (f *fakeRuntime) ReadSkillContent(context.Context, *session.Session, string) (string, error) {
	return "", nil
}

func TestRunAgentBackgroundBudgetWarning(t *testing.T) {
	t.Parallel()
	f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
	provider := func(id string, tokens int64) *mockProvider {
		return &mockProvider{id: modelsdev.NewID("test", id), stream: &mockStream{responses: []chat.MessageStreamResponse{
			{Choices: []chat.MessageStreamChoice{{Index: 0, Delta: chat.MessageDelta{Content: "reply"}}}},
			{Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: tokens}},
		}}}
	}
	worker := agentpkg.New("worker", "Worker", agentpkg.WithModel(provider("worker", 20)))
	root := agentpkg.New("root", "Root", agentpkg.WithModel(provider("root", 80)), agentpkg.WithSubAgents(worker))
	tm := team.New(team.WithAgents(root, worker))
	rt, err := runtime.NewLocalRuntime(t.Context(), tm, runtime.WithSessionCompaction(false), runtime.WithBudget(&latest.BudgetConfig{MaxTokens: 100}), runtime.WithModelStore(budgetWarningModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	f.sess.rt = rt
	f.sess.team = tm
	// Exactly the detached callback ACP installs on a loaded session.
	rt.OnBackgroundEvent(f.sess.retainUsage)
	f.sess.sess.AddMessage(session.UserMessage("start"))
	require.NoError(t, f.runAgent(t.Context(), f.sess))
	result := rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "worker", Task: "do work", ParentSession: f.sess.sess})
	require.Empty(t, result.ErrMsg)
	f.sess.sess.AddMessage(session.UserMessage("continue"))
	require.ErrorContains(t, f.runAgent(t.Context(), f.sess), "budget_exceeded")
	var warnings int
	for _, update := range f.sessionUpdates(t) {
		if update.AgentMessageChunk != nil && update.AgentMessageChunk.Content.Text != nil && strings.Contains(agentMessageText(t, update), "Warning: Approaching the configured budget.max_tokens limit") {
			warnings++
		}
	}
	assert.Equal(t, 1, warnings)
}

type budgetWarningModelStore struct{ runtime.ModelStore }

func (budgetWarningModelStore) GetModel(context.Context, modelsdev.ID) (*modelsdev.Model, error) {
	return &modelsdev.Model{Limit: modelsdev.Limit{Context: 100_000}, Cost: &modelsdev.Cost{}}, nil
}

func (budgetWarningModelStore) GetDatabase(context.Context) (*modelsdev.Database, error) {
	return &modelsdev.Database{}, nil
}
