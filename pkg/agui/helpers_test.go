package agui

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dagent "github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/internal/sqlitestoretest"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/servesafety"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
	agenttool "github.com/docker/docker-agent/pkg/tools/builtin/agent"
)

const testWorkspaceRoot = "/srv/agui-workspace"

// mockStream replays a fixed sequence of completion chunks.
type mockStream struct {
	responses []chat.MessageStreamResponse
	idx       int
	// err ends the stream instead of io.EOF.
	err error
}

func (m *mockStream) Recv() (chat.MessageStreamResponse, error) {
	if m.idx >= len(m.responses) {
		return chat.MessageStreamResponse{}, cmp.Or(m.err, io.EOF)
	}
	resp := m.responses[m.idx]
	m.idx++
	return resp, nil
}

func (m *mockStream) Close() {}

// scriptedProvider plays one scripted stream per model call and records the
// messages each call received.
type scriptedProvider struct {
	mu      sync.Mutex
	streams [][]chat.MessageStreamResponse
	err     error
	calls   [][]chat.Message
	// offered are the tool names each call received.
	offered [][]string
	// cuts ends the n-th scripted stream with an error.
	cuts   map[int]error
	served int
	// caps are the declared input capabilities; nil means text only.
	caps *latest.CapabilitiesConfig
	// id overrides the default test/mock-model ID when valid.
	id modelsdev.ID
}

func script(streams ...[]chat.MessageStreamResponse) *scriptedProvider {
	return &scriptedProvider{streams: streams}
}

func (p *scriptedProvider) ID() modelsdev.ID {
	if p.id.IsValid() {
		return p.id
	}
	return modelsdev.NewID("test", "mock-model")
}

func (p *scriptedProvider) CreateChatCompletionStream(_ context.Context, messages []chat.Message, offered []tools.Tool) (chat.MessageStream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.calls = append(p.calls, messages)
	names := make([]string, 0, len(offered))
	for _, t := range offered {
		names = append(names, t.Name)
	}
	p.offered = append(p.offered, names)
	if p.err != nil {
		return nil, p.err
	}
	if len(p.streams) == 0 {
		return &mockStream{responses: stop()}, nil
	}
	next := p.streams[0]
	p.streams = p.streams[1:]
	p.served++
	return &mockStream{responses: next, err: p.cuts[p.served-1]}, nil
}

func (p *scriptedProvider) BaseConfig() base.Config {
	return base.Config{ModelConfig: latest.ModelConfig{Capabilities: p.caps}}
}
func (p *scriptedProvider) MaxTokens() int { return 0 }

func (p *scriptedProvider) setErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

// conversation returns the user and assistant messages of the n-th model call.
func (p *scriptedProvider) conversation(n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	var out []string
	for _, m := range p.calls[n] {
		if m.Role == chat.MessageRoleUser || m.Role == chat.MessageRoleAssistant {
			out = append(out, string(m.Role)+": "+m.Content)
		}
	}
	return out
}

func (p *scriptedProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func delta(d chat.MessageDelta) chat.MessageStreamResponse {
	return chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Index: 0, Delta: d}}}
}

func stop() []chat.MessageStreamResponse {
	return []chat.MessageStreamResponse{{
		Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonStop}},
		Usage:   &chat.Usage{InputTokens: 3, OutputTokens: 7},
	}}
}

// text streams the chunks as assistant content, then stops.
func text(chunks ...string) []chat.MessageStreamResponse {
	var out []chat.MessageStreamResponse
	for _, chunk := range chunks {
		out = append(out, delta(chat.MessageDelta{Content: chunk}))
	}
	return append(out, stop()...)
}

// toolCall streams the tool call "call-1", whose arguments arrive in several
// deltas.
func toolCall(name string, argChunks ...string) []chat.MessageStreamResponse {
	const id = "call-1"
	out := []chat.MessageStreamResponse{delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{{
		ID: id, Type: "function", Function: tools.FunctionCall{Name: name},
	}}})}
	for _, chunk := range argChunks {
		out = append(out, delta(chat.MessageDelta{ToolCalls: []tools.ToolCall{{
			ID: id, Function: tools.FunctionCall{Arguments: chunk},
		}}}))
	}
	return append(out, chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{Index: 0, FinishReason: chat.FinishReasonToolCalls}},
	})
}

func singleAgentTeam(prov *scriptedProvider, opts ...dagent.Opt) *team.Team {
	root := dagent.New("root", "You are a test agent", append([]dagent.Opt{dagent.WithModel(prov)}, opts...)...)
	return team.New(team.WithAgents(root))
}

var autonomous = servesafety.Resolved{Policy: session.SafetyPolicyAutonomous}

func listen(t *testing.T) net.Listener {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return ln
}

// sqliteDBPath returns a fresh per-test SQLite path seeded with the migrated schema.
func sqliteDBPath(t *testing.T) string {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "session.db")
	sqlitestoretest.SeedFile(t, dbPath)
	return dbPath
}

// sqliteStore opens an isolated in-memory SQLite store seeded with the
// production schema.
func sqliteStore(t *testing.T) session.Store {
	t.Helper()

	return sqlitestoretest.OpenMemory(t)
}

// newTestServer creates a server with an in-memory models.dev catalog so tests
// do not unmarshal the on-disk catalog on every request.
func newTestServer(tm *team.Team, store session.Store, safety servesafety.Resolved, workingDir string) *server {
	srv := newServer(tm, "root", store, safety, workingDir)
	srv.modelStore = modelsdev.NewDatabaseStore(&modelsdev.Database{})
	return srv
}

// testRuntimeConfig returns a RuntimeConfig with an in-memory models.dev store
// and dummy API key so tests can run in parallel without touching disk or env.
func testRuntimeConfig() *config.RuntimeConfig {
	return &config.RuntimeConfig{
		ModelsDevStoreOverride: modelsdev.NewDatabaseStore(&modelsdev.Database{}),
		EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "DUMMY"}),
	}
}

type testServer struct {
	url   string
	srv   *server
	store session.Store
}

// startServer serves tm over AG-UI on a loopback port until the test ends.
func startServer(t *testing.T, tm *team.Team, store session.Store, options RunOptions) *testServer {
	t.Helper()
	return startServerWithSafety(t, tm, store, session.SafetyPolicyAutonomous, options)
}

// setup adjusts the server before its handler is built.
func startServerWithSafety(t *testing.T, tm *team.Team, store session.Store, policy session.SafetyPolicy, options RunOptions, setup ...func(*server)) *testServer {
	t.Helper()

	ln := listen(t)
	srv := newTestServer(tm, store, servesafety.Resolved{Policy: policy}, testWorkspaceRoot)
	srv.approvals = newApprovals(options.ToolApproval)
	srv.approvals.elicitation = options.Elicitation
	srv.sharedState = options.SharedState
	for _, f := range setup {
		f(srv)
	}
	handler, err := srv.handler(options, ln.Addr())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- srv.serve(ctx, &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}, ln) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	return &testServer{url: "http://" + ln.Addr().String() + Path, srv: srv, store: store}
}

// userInput builds a RunAgentInput body, as an AG-UI client sends it, whose
// history is the given user messages ("id:text").
func userInput(threadID, runID string, messages ...string) string {
	history := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		id, content, _ := strings.Cut(m, ":")
		history = append(history, map[string]any{"id": id, "role": "user", "content": content})
	}
	body, err := json.Marshal(map[string]any{
		"threadId":       threadID,
		"runId":          runID,
		"state":          map[string]any{},
		"messages":       history,
		"tools":          []any{},
		"context":        []any{},
		"forwardedProps": map[string]any{},
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// transcript returns the user and assistant messages stored for thread-1.
func (s *testServer) transcript(t *testing.T) []string {
	t.Helper()

	sess, err := s.store.GetSession(t.Context(), sessionIDFor("thread-1"))
	require.NoError(t, err)
	var out []string
	for _, m := range sess.GetAllMessages() {
		if m.Message.Role == chat.MessageRoleUser || m.Message.Role == chat.MessageRoleAssistant {
			out = append(out, string(m.Message.Role)+": "+m.Message.Content)
		}
	}
	return out
}

type wireEvent map[string]any

func (e wireEvent) kind() string { return fmt.Sprint(e["type"]) }

// reply is a fully read HTTP response.
type reply struct {
	status int
	header http.Header
	// events are the decoded SSE events of a 200 response.
	events []wireEvent
	// body is the raw body of any other response.
	body string
}

// request describes one HTTP exchange with the server.
type request struct {
	method  string
	body    string
	headers map[string]string
	// onEvent, when set, is called for each event as it arrives.
	onEvent func(wireEvent)
}

// exchange sends req and reads the whole response. It makes no assertion, so
// it may run outside the test goroutine.
func (s *testServer) exchange(ctx context.Context, req request) (*reply, error) {
	httpReq, err := http.NewRequestWithContext(ctx, cmp.Or(req.method, http.MethodPost), s.url, strings.NewReader(req.body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for key, value := range req.headers {
		httpReq.Header.Set(key, value)
	}
	if host := req.headers["Host"]; host != "" {
		httpReq.Host = host
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	out := &reply{status: resp.StatusCode, header: resp.Header}
	if resp.StatusCode != http.StatusOK {
		raw, err := io.ReadAll(resp.Body)
		out.body = string(raw)
		return out, err
	}
	out.events, err = readEvents(resp.Body, req.onEvent)
	return out, err
}

// post sends a raw body and returns the HTTP status with the decoded SSE
// events (or the error body when the status is not 200).
func (s *testServer) post(t *testing.T, body string) (int, []wireEvent, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := s.exchange(ctx, request{body: body})
	require.NoError(t, err)
	if got.status == http.StatusOK {
		require.Equal(t, "text/event-stream", got.header.Get("Content-Type"))
	}
	return got.status, got.events, got.body
}

// run posts a valid input and returns the stream without CUSTOM events, whose
// position depends on runtime timing.
func (s *testServer) run(t *testing.T, body string) []string {
	t.Helper()

	status, events, errBody := s.post(t, body)
	require.Equal(t, http.StatusOK, status, errBody)
	return render(events)
}

// pendingToolCalls applies the rule of the AG-UI clients: a call the run
// started that got no TOOL_CALL_RESULT is pending once the run succeeds.
func pendingToolCalls(events []wireEvent) []string {
	var started []string
	answered := map[string]bool{}
	for _, event := range events {
		id := fmt.Sprint(event["toolCallId"])
		switch event.kind() {
		case "TOOL_CALL_START":
			started = append(started, id)
		case "TOOL_CALL_RESULT":
			answered[id] = true
		}
	}
	var pending []string
	for _, id := range started {
		if !answered[id] {
			pending = append(pending, id)
		}
	}
	return pending
}

// readEvents decodes SSE frames until the stream ends. onEvent, when set, is
// called for each event as it arrives.
func readEvents(r io.Reader, onEvent func(wireEvent)) ([]wireEvent, error) {
	var events []wireEvent
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		data, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data: "))
		if !ok {
			if line := scanner.Text(); line != "" && !strings.HasPrefix(line, "id: ") {
				return events, fmt.Errorf("unexpected SSE line %q", line)
			}
			continue
		}
		var event wireEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return events, err
		}
		events = append(events, event)
		if onEvent != nil {
			onEvent(event)
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return events, err
	}
	return events, nil
}

// render turns wire events into comparable lines such as
// "TEXT_MESSAGE_CONTENT delta=Hi messageId=m1". CUSTOM events, timestamps,
// the version declaration and token usage (see conformance_test.go) are
// dropped, and runtime-generated message IDs are replaced by m1, m2, ... in
// order of appearance.
func render(events []wireEvent) []string {
	aliases := map[string]string{}
	alias := func(id string) string {
		if strings.HasSuffix(id, "-result") {
			return id
		}
		suffix := ""
		if base, ok := strings.CutSuffix(id, "-reasoning"); ok {
			id, suffix = base, "-reasoning"
		}
		if _, ok := aliases[id]; !ok {
			aliases[id] = fmt.Sprintf("m%d", len(aliases)+1)
		}
		return aliases[id] + suffix
	}

	var out []string
	for _, event := range events {
		if event.kind() == "CUSTOM" {
			continue
		}
		keys := make([]string, 0, len(event))
		for key := range event {
			if key != "type" && key != "timestamp" && key != "protocolVersion" && key != "usage" {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		var line strings.Builder
		line.WriteString(event.kind())
		for _, key := range keys {
			value := fmt.Sprint(event[key])
			if key == "messageId" {
				value = alias(value)
			}
			line.WriteString(" " + key + "=" + value)
		}
		out = append(out, line.String())
	}
	return out
}

func TestAGUIBackgroundBudgetWarning(t *testing.T) {
	t.Parallel()
	replies := func(tokens int64) []chat.MessageStreamResponse {
		res := text("reply")
		res[len(res)-1].Usage = &chat.Usage{InputTokens: tokens}
		return res
	}
	worker := dagent.New("worker", "Worker", dagent.WithModel(script(replies(20))))
	root := dagent.New("root", "Root", dagent.WithModel(script(replies(80))), dagent.WithSubAgents(worker))
	rt, err := runtime.NewLocalRuntime(t.Context(), team.New(team.WithAgents(root, worker)), runtime.WithSessionCompaction(false), runtime.WithBudget(&latest.BudgetConfig{MaxTokens: 100}), runtime.WithModelStore(budgetWarningModelStore{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	sess := session.New(session.WithUserMessage("start"))
	srv := &server{}
	initial := srv.startRun(t.Context(), rt, sess, func() {})
	for range initial.events {
	}
	initial.cancel()
	// startRun installed AG-UI's real onClosed filter. It must not own warnings.
	result := rt.RunAgent(t.Context(), agenttool.RunParams{AgentName: "worker", Task: "do work", ParentSession: sess})
	require.Empty(t, result.ErrMsg)
	sess.AddMessage(session.UserMessage("continue"))
	run := srv.startRun(t.Context(), rt, sess, func() {})
	defer run.cancel()
	translator := newTranslator(sess.ID, "thread", "run")
	warnings := 0
	for event := range run.events {
		for _, translated := range translator.translate(event) {
			data, err := json.Marshal(translated)
			require.NoError(t, err)
			if bytes.Contains(data, []byte("docker-agent.warning")) && bytes.Contains(data, []byte("budget.max_tokens")) {
				warnings++
			}
		}
	}
	require.Equal(t, 1, warnings)
}

type budgetWarningModelStore struct{ runtime.ModelStore }

func (budgetWarningModelStore) GetModel(context.Context, modelsdev.ID) (*modelsdev.Model, error) {
	return &modelsdev.Model{Limit: modelsdev.Limit{Context: 100_000}, Cost: &modelsdev.Cost{}}, nil
}

func (budgetWarningModelStore) GetDatabase(context.Context) (*modelsdev.Database, error) {
	return &modelsdev.Database{}, nil
}
