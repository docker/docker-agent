package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/config/types"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/teamloader"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
	skillstool "github.com/docker/docker-agent/pkg/tools/builtin/skills"
)

type commandRuntime struct {
	fakeRuntime

	current   string
	commands  map[string]types.Commands
	runs      int
	toolLists int
	summary   func(context.Context, *session.Session, string, runtime.EventSink)
}

func (r *commandRuntime) CurrentAgentInfo(context.Context) runtime.CurrentAgentInfo {
	return runtime.CurrentAgentInfo{Name: r.current, Commands: r.commands[r.current]}
}
func (r *commandRuntime) CurrentAgentName(context.Context) string { return r.current }
func (r *commandRuntime) SetCurrentAgent(_ context.Context, name string) error {
	if _, ok := r.commands[name]; !ok {
		return errors.New("unknown agent")
	}
	r.current = name
	return nil
}

func (r *commandRuntime) CurrentAgentTools(context.Context) ([]tools.Tool, error) {
	r.toolLists++
	return nil, errors.New("command discovery must not start tools")
}

func (r *commandRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	r.runs++
	return r.fakeRuntime.RunStream(ctx, sess)
}

func (r *commandRuntime) Summarize(ctx context.Context, sess *session.Session, instruction string, sink runtime.EventSink) {
	if r.summary != nil {
		r.summary(ctx, sess, instruction, sink)
	}
}

func TestCommandDiscoveryIsMetadataOnly(t *testing.T) {
	t.Parallel()
	rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {
		"zebra": {Instruction: "literal"}, "alpha": {Description: "Alpha description", Instruction: "alpha"}, "switch": {Agent: "worker"},
		"usage": {Instruction: "collision"}, "new": {Instruction: "collision"}, "compact": {Instruction: "collision"},
		"script": {Instruction: "${shell({cmd: 'touch marker'})}"}, "bang": {Instruction: "!shell(cmd='touch marker')"}, "url": {URL: "https://example.com"},
	}}}
	commands := availableCommands(configuredCommands(t.Context(), &Session{rt: rt}), commandSkillToolset(&Session{rt: rt}))
	var names []string
	for _, cmd := range commands {
		names = append(names, cmd.Name)
	}
	assert.Equal(t, []string{"compact", "usage", "alpha", "switch", "zebra"}, names)
	assert.Equal(t, "Alpha description", commands[2].Description)
	assert.Equal(t, "Switch to worker", commands[3].Description)
	assert.NotNil(t, commands[0].Input)
	assert.NotNil(t, commands[2].Input)
	assert.Zero(t, rt.toolLists)
	assert.Zero(t, rt.runs)
}

func TestPromptDispatchesLiteralCommandPreservingContent(t *testing.T) {
	t.Parallel()
	rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {"explain": {Instruction: "Explain carefully"}}}}
	a, s, peer := newPromptTestAgent(t, rt)
	request := promptRequest("")
	request.Prompt = []acpsdk.ContentBlock{acpsdk.TextBlock("/ex"), acpsdk.TextBlock("plain argument ${literal}"), acpsdk.ImageBlock(testPNGBase64(t, 1), "image/png"), acpsdk.TextBlock("after image")}
	response, err := a.Prompt(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, response.StopReason)
	assert.Equal(t, 1, rt.runs)
	messages := s.sess.OwnMessages()
	require.Len(t, messages, 1)
	assert.Equal(t, "Explain carefully argument ${literal}after image", messages[0].Message.Content)
	require.Len(t, messages[0].Message.MultiContent, 3)
	assert.Equal(t, chat.MessagePartTypeDocument, messages[0].Message.MultiContent[1].Type)
	assert.Zero(t, rt.toolLists)
	assert.Empty(t, peer.recordedReadRequests())
}

func TestCommandsNeverInterpretResourceContents(t *testing.T) {
	t.Parallel()
	rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {}}}
	a, s, _ := newPromptTestAgent(t, rt)
	request := promptRequest("")
	request.Prompt = []acpsdk.ContentBlock{acpsdk.ResourceBlock(acpsdk.EmbeddedResourceResource{TextResourceContents: &acpsdk.TextResourceContents{Uri: "file:///note.txt", Text: "/compact"}}), acpsdk.TextBlock("/usage")}
	_, err := a.Prompt(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, 1, rt.runs)
	assert.Equal(t, "/compact", s.sess.OwnMessages()[0].Message.MultiContent[0].Document.Source.InlineText)
}

func TestCommandsRejectUnsupportedWithoutSideEffects(t *testing.T) {
	t.Parallel()
	for _, input := range []string{"/new", "/usage argument", "/script", "/bang", "/backtick", "/url", "/missing-agent"} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {
				"script": {Instruction: "${shell({cmd: 'bad'})}"}, "bang": {Instruction: "!shell(cmd=bad)"}, "backtick": {Instruction: "!`bad`"}, "url": {URL: "https://example.com"}, "missing-agent": {Agent: "missing"},
			}}}
			a, s, _ := newPromptTestAgent(t, rt)
			s.sess.AddMessage(session.UserMessage("existing history"))
			_, err := a.Prompt(t.Context(), promptRequest(input))
			var rpcErr *acpsdk.RequestError
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, -32602, rpcErr.Code)
			assert.Zero(t, rt.runs)
			assert.Zero(t, rt.toolLists)
			assert.Equal(t, "root", rt.current)
			assert.Equal(t, []string{"existing history"}, sessionUserMessages(s.sess))
		})
	}
}

func TestBuiltinsRejectAttachmentsBeforeReading(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"/usage", "/compact"} {
		rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {}}}
		a, s, peer := newPromptTestAgent(t, rt)
		a.clientFS.ReadTextFile = true
		peer.readTextFile = func(acpsdk.ReadTextFileRequest) acpsdk.ReadTextFileResponse {
			t.Error("builtin must not read attachment")
			return acpsdk.ReadTextFileResponse{}
		}
		req := promptRequest(name)
		req.Prompt = append(req.Prompt, acpsdk.ResourceLinkBlock("file", "file:///file.txt"))
		_, err := a.Prompt(t.Context(), req)
		require.Error(t, err)
		assert.Zero(t, rt.runs)
		assert.Empty(t, s.sess.OwnMessages())
		assert.Empty(t, peer.recordedReadRequests())
	}
}

func TestAgentSwitchCommandUsesOriginalDefinition(t *testing.T) {
	t.Parallel()
	rt := &commandRuntime{current: "root", commands: map[string]types.Commands{
		"root":   {"switch": {Agent: "worker"}, "review": {Agent: "worker", Instruction: "Review from root"}},
		"worker": {"review": {Instruction: "Wrong definition"}},
	}}
	a, s, peer := newPromptTestAgent(t, rt)
	_, err := a.Prompt(t.Context(), promptRequest("/switch"))
	require.NoError(t, err)
	assert.Equal(t, "worker", rt.current)
	assert.Zero(t, rt.runs)
	assert.Empty(t, s.sess.OwnMessages())
	assert.Contains(t, strings.Join(peer.out.(*captureWriter).lines(), "\n"), "Wrong definition")
	rt.current = "root"
	_, err = a.Prompt(t.Context(), promptRequest("/review changes"))
	require.NoError(t, err)
	assert.Equal(t, "worker", rt.current)
	assert.Equal(t, []string{"Review from root changes"}, sessionUserMessages(s.sess))
	_, err = a.Prompt(t.Context(), promptRequest("/unknown text"))
	require.NoError(t, err)
	assert.Equal(t, []string{"Review from root changes", "/unknown text"}, sessionUserMessages(s.sess))
}

func TestUsageCommandDoesNotChangeHistory(t *testing.T) {
	t.Parallel()
	rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {}}}
	a, s, peer := newPromptTestAgent(t, rt)
	s.sess.SetUsage(120, 30)
	s.recordUsage(&runtime.TokenUsageEvent{SessionID: s.sess.ID, AgentContext: runtime.AgentContext{AgentName: "root"}, Usage: &runtime.Usage{ContextLimit: 1000}})
	s.recordUsage(&runtime.TokenUsageEvent{SessionID: "child", Usage: &runtime.Usage{ContextLimit: 5}})
	_, err := a.Prompt(t.Context(), promptRequest("/usage"))
	require.NoError(t, err)
	assert.Zero(t, rt.runs)
	assert.Empty(t, s.sess.OwnMessages())
	output := strings.Join(peer.out.(*captureWriter).lines(), "\n")
	assert.Contains(t, output, "150 tokens (last reported limit 1000)")
	rt.current = "worker"
	_, err = a.Prompt(t.Context(), promptRequest("/usage"))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(peer.out.(*captureWriter).lines(), "\n"), "context limit unknown")
}

func TestCompactCommandOutcomes(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{runtime.CompactionOutcomeApplied, runtime.CompactionOutcomeSkipped, runtime.CompactionOutcomeFailed, "veto", "error"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {}}}
			a, s, peer := newPromptTestAgent(t, rt)
			s.sess.AddMessage(session.UserMessage("history"))
			rt.summary = func(ctx context.Context, sess *session.Session, instruction string, sink runtime.EventSink) {
				assert.Equal(t, "focus on changes", instruction)
				sid, ok := getSessionID(ctx)
				assert.True(t, ok)
				assert.Equal(t, s.id, sid)
				sink.Emit(runtime.ErrorForSession("child", "not root failure"))
				switch outcome {
				case "veto":
					return
				case "error":
					sink.Emit(runtime.ErrorForSession(sess.ID, "compaction failed"))
				default:
					sink.Emit(runtime.SessionCompactionCompleted(sess.ID, outcome, "root"))
				}
			}
			response, err := a.Prompt(t.Context(), promptRequest("/compact focus on changes"))
			if outcome == runtime.CompactionOutcomeFailed || outcome == "error" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, acpsdk.StopReasonEndTurn, response.StopReason)
				want := "Compaction skipped."
				if outcome == runtime.CompactionOutcomeApplied {
					want = "Session history compacted."
				}
				assert.Contains(t, strings.Join(peer.out.(*captureWriter).lines(), "\n"), want)
			}
			assert.Zero(t, rt.runs)
			assert.Equal(t, []string{"history"}, sessionUserMessages(s.sess))
		})
	}
}

func TestCompactCommandDrainsAfterCancelOrSendFailure(t *testing.T) {
	t.Parallel()
	for _, sendFail := range []bool{false, true} {
		t.Run(strconv.FormatBool(sendFail), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {}}}
				a, _, peer := newPromptTestAgent(t, rt)
				started, release := make(chan struct{}), make(chan struct{})
				if sendFail {
					peer.out.(*captureWriter).failOn = func(n int) error {
						if n > 1 {
							return io.ErrClosedPipe
						}
						return nil
					}
				}
				rt.summary = func(ctx context.Context, _ *session.Session, _ string, sink runtime.EventSink) {
					close(started)
					if sendFail {
						sink.Emit(runtime.Warning("notice", "root"))
					}
					<-ctx.Done()
					<-release
				}
				done := promptAsync(a, t.Context(), promptRequest("/compact"))
				<-started
				if !sendFail {
					require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: testSessionID}))
				}
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("returned before summarize finished")
				default:
				}
				close(release)
				result := <-done
				if sendFail {
					require.ErrorContains(t, result.err, io.ErrClosedPipe.Error())
				} else {
					require.NoError(t, result.err)
					assert.Equal(t, acpsdk.StopReasonCancelled, result.response.StopReason)
				}
			})
		})
	}
}

type commandProbeToolset struct{ calls atomic.Int32 }

func (t *commandProbeToolset) Tools(context.Context) ([]tools.Tool, error) {
	t.calls.Add(1)
	return nil, nil
}
func (t *commandProbeToolset) Start(context.Context) error { t.calls.Add(1); return nil }
func (*commandProbeToolset) Stop(context.Context) error    { return nil }

func TestCommandsAdvertisedOnSessionSetupWithoutTools(t *testing.T) {
	t.Parallel()
	a := NewAgent(nil, &config.RuntimeConfig{}, session.NewInMemorySessionStore())
	a.team = team.New()
	probe := &commandProbeToolset{}
	a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "commands")}), agent.WithToolSets(probe), agent.WithCommands(types.Commands{"explain": {Instruction: "Explain"}, "danger": {Instruction: "${shell({cmd: 'bad'})}"}}))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}
	f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
	a.SetAgentConnection(f.agent.conn)
	defer func() { require.NoError(t, a.Stop(t.Context())) }()
	wd := t.TempDir()
	created, err := a.NewSession(t.Context(), acpsdk.NewSessionRequest{Cwd: wd})
	require.NoError(t, err)
	assert.Zero(t, probe.calls.Load())
	require.Len(t, f.out.lines(), 1)
	assert.Contains(t, f.out.lines()[0], "explain")
	assert.NotContains(t, f.out.lines()[0], "danger")
	_, err = a.ResumeSession(t.Context(), acpsdk.ResumeSessionRequest{SessionId: created.SessionId, Cwd: wd})
	require.NoError(t, err)
	require.Len(t, f.out.lines(), 2)
	_, err = a.CloseSession(t.Context(), acpsdk.CloseSessionRequest{SessionId: created.SessionId})
	require.NoError(t, err)
	_, err = a.ResumeSession(t.Context(), acpsdk.ResumeSessionRequest{SessionId: created.SessionId, Cwd: wd})
	require.NoError(t, err)
	require.Len(t, f.out.lines(), 3)
	assert.Zero(t, probe.calls.Load())
}

func TestCommandUnicodeWhitespace(t *testing.T) {
	t.Parallel()
	for _, separator := range []string{"\u00a0", "\u2003", "\t", "\n"} {
		rt := &commandRuntime{current: "root", commands: map[string]types.Commands{"root": {"explain": {Instruction: "Explain"}, "bad" + separator + "name": {Instruction: "hidden"}}}}
		a, s, _ := newPromptTestAgent(t, rt)
		_, err := a.Prompt(t.Context(), promptRequest("/explain"+separator+"argument"))
		require.NoError(t, err)
		assert.Equal(t, []string{"Explain argument"}, sessionUserMessages(s.sess))
		_, err = a.Prompt(t.Context(), promptRequest("/usage"+separator))
		require.NoError(t, err)
		assert.Len(t, availableCommands(configuredCommands(t.Context(), &Session{rt: rt}), commandSkillToolset(&Session{rt: rt})), 3)
	}
}

type nativeCommandCompactor struct {
	mockProvider

	seen           []chat.Message
	instructions   string
	conversationID string
	httpSessionID  string
}

func (p *nativeCommandCompactor) BaseConfig() base.Config {
	window := int64(1000)
	return base.Config{ModelConfig: latest.ModelConfig{ProviderOpts: map[string]any{"native_compaction": true}, ContextWindow: &window}}
}

func (p *nativeCommandCompactor) CompactConversation(ctx context.Context, messages []chat.Message, _ []tools.Tool, instructions string) (*chat.CompactionResult, error) {
	p.seen = messages
	p.instructions = instructions
	p.conversationID = genai.ConversationIDFromContext(ctx)
	p.httpSessionID = httpclient.SessionIDFromContext(ctx)
	return &chat.CompactionResult{Summary: "persisted summary", Provider: "test", Block: json.RawMessage(`{"summary":"persisted summary"}`)}, nil
}

type failingCompactStore struct{ session.Store }

func (failingCompactStore) PersistCompaction(context.Context, *session.Session, int64, int64, session.Item) error {
	return errors.New("persistence failed")
}

func TestCompactCommandPersistsAndUsesRuntimeScope(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(strconv.FormatBool(fail), func(t *testing.T) {
			t.Parallel()
			store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "session.db"))
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			a := NewAgent(nil, &config.RuntimeConfig{}, store)
			if fail {
				a.sessionStore = failingCompactStore{store}
			}
			a.team = team.New()
			var compactors []*nativeCommandCompactor
			outcomes := make(chan elicitationOutcome, 2)
			a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
				p := &nativeCommandCompactor{mockProvider: mockProvider{id: modelsdev.NewID("test", "compact")}}
				compactors = append(compactors, p)
				probe := &acpElicitingToolset{atStart: true, request: &mcp.ElicitParams{Message: "startup input", Mode: "form"}, outcomes: outcomes}
				root := agent.New("root", "test", agent.WithModel(p), agent.WithToolSets(probe))
				return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
			}
			f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
			a.SetAgentConnection(f.agent.conn)
			defer func() { require.NoError(t, a.Stop(t.Context())) }()
			wd := t.TempDir()
			created, err := a.NewSession(t.Context(), acpsdk.NewSessionRequest{Cwd: wd})
			require.NoError(t, err)
			s := a.sessions[string(created.SessionId)]
			message := session.UserMessage("history to compact")
			s.sess.AddMessage(message)
			_, err = store.AddMessage(t.Context(), s.id, message)
			require.NoError(t, err)
			for turn := range 2 {
				if turn == 1 {
					_, err := a.CloseSession(t.Context(), acpsdk.CloseSessionRequest{SessionId: created.SessionId})
					require.NoError(t, err)
					_, err = a.ResumeSession(t.Context(), acpsdk.ResumeSessionRequest{SessionId: created.SessionId, Cwd: wd})
					require.NoError(t, err)
				}
				_, err := a.Prompt(t.Context(), acpsdk.PromptRequest{SessionId: created.SessionId, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock("/compact focus on changes")}})
				if fail {
					require.ErrorContains(t, err, "persistence failed")
				} else {
					require.NoError(t, err)
				}
				select {
				case outcome := <-outcomes:
					require.NoError(t, outcome.err)
					assert.Equal(t, tools.ElicitationActionDecline, outcome.result.Action)
				default:
					t.Fatal("native compaction must install a request-scoped handler before starting tools")
				}
				assert.Equal(t, "focus on changes", compactors[turn].instructions)
				assert.Equal(t, s.id, compactors[turn].conversationID)
				assert.Equal(t, s.id, compactors[turn].httpSessionID)
				persisted, err := store.GetSession(t.Context(), s.id)
				require.NoError(t, err)
				var count int
				for _, item := range persisted.Messages {
					if item.Summary != "" {
						count++
					}
					if item.Message != nil {
						assert.NotContains(t, item.Message.Message.Content, "/compact")
					}
				}
				if fail {
					assert.Zero(t, count)
					assert.Empty(t, persisted.LastSummary())
				} else {
					assert.Equal(t, turn+1, count, "exactly one persisted summary per invocation")
					assert.Equal(t, "persisted summary", persisted.LastSummary())
					if turn == 1 {
						assert.Contains(t, fmt.Sprint(compactors[turn].seen), "persisted summary")
					}
				}
			}
		})
	}
}

type orderedCommandRuntime struct {
	fakeRuntime

	calls        atomic.Int32
	firstEntered chan struct{}
	releaseFirst chan struct{}
}

func (r *orderedCommandRuntime) CurrentAgentInfo(context.Context) runtime.CurrentAgentInfo {
	if r.calls.Add(1) == 1 {
		close(r.firstEntered)
		<-r.releaseFirst
		return runtime.CurrentAgentInfo{Commands: types.Commands{"old": {Instruction: "old"}}}
	}
	return runtime.CurrentAgentInfo{Commands: types.Commands{"newer": {Instruction: "newer"}}}
}

func TestCommandAdvertisementsCannotOvertakeEachOther(t *testing.T) {
	t.Parallel()
	rt := &orderedCommandRuntime{firstEntered: make(chan struct{}), releaseFirst: make(chan struct{})}
	a, s, peer := newPromptTestAgent(t, rt)
	done := make(chan error, 2)
	go func() { done <- a.emitAvailableCommands(t.Context(), s) }()
	<-rt.firstEntered
	started := make(chan struct{})
	go func() { close(started); done <- a.emitAvailableCommands(t.Context(), s) }()
	<-started
	close(rt.releaseFirst)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	lines := peer.out.(*captureWriter).lines()
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], `"name":"old"`)
	assert.Contains(t, lines[1], `"name":"newer"`)
}

func TestCommandDiscoveryFailureDoesNotFailSessionSetup(t *testing.T) {
	t.Parallel()
	a := NewAgent(nil, &config.RuntimeConfig{}, session.NewInMemorySessionStore())
	a.team = team.New()
	a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "discovery")}))
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}
	out := &captureWriter{failOn: func(int) error { return io.ErrClosedPipe }}
	f := newRunAgentFixture(t, &fakeRuntime{}, out)
	a.SetAgentConnection(f.agent.conn)
	defer func() { require.NoError(t, a.Stop(t.Context())) }()
	wd := t.TempDir()
	created, err := a.NewSession(t.Context(), acpsdk.NewSessionRequest{Cwd: wd})
	require.NoError(t, err)
	_, err = a.ResumeSession(t.Context(), acpsdk.ResumeSessionRequest{SessionId: created.SessionId, Cwd: wd})
	require.NoError(t, err)
	_, err = a.CloseSession(t.Context(), acpsdk.CloseSessionRequest{SessionId: created.SessionId})
	require.NoError(t, err)
	_, err = a.ResumeSession(t.Context(), acpsdk.ResumeSessionRequest{SessionId: created.SessionId, Cwd: wd})
	require.NoError(t, err)
	s := a.sessions[string(created.SessionId)]
	require.NotNil(t, s)
	assert.Empty(t, s.sess.OwnMessages())
	assert.Empty(t, out.lines())
}

type skillCommandRuntime struct {
	commandRuntime

	skillsets     map[string]*skillstool.ToolSet
	reads         []string
	realSkillRead bool
}

func (r *skillCommandRuntime) CurrentAgentSkillsToolset() *skillstool.ToolSet {
	return r.skillsets[r.current]
}

func (r *skillCommandRuntime) ReadSkillContent(ctx context.Context, _ *session.Session, name string) (string, error) {
	r.reads = append(r.reads, name)
	if r.realSkillRead {
		return r.CurrentAgentSkillsToolset().ReadSkillContent(ctx, name, nil)
	}
	return "Skill body", nil
}

func (r *skillCommandRuntime) RunSkillFork(context.Context, *session.Session, skillstool.RunSkillArgs, runtime.EventSink) (*tools.ToolCallResult, error) {
	return nil, runtime.ErrUnsupported
}

type commandMCPProvider struct {
	skills.MCPSkillProvider

	origin   string
	started  chan struct{}
	release  chan struct{}
	finished chan error
	notReady atomic.Bool
}

func (p *commandMCPProvider) SkillOrigin() string     { return p.origin }
func (p *commandMCPProvider) SupportsMCPSkills() bool { return !p.notReady.Load() }

func (p *commandMCPProvider) ReadMCPSkill(_ context.Context, uri string) (string, error) {
	if uri != "skill://remote/review" {
		return "", fmt.Errorf("unexpected skill URI %s", uri)
	}
	return "Skill body", nil
}

func (p *commandMCPProvider) ListMCPSkills(ctx context.Context) ([]skills.MCPSkillSummary, error) {
	p.started <- struct{}{}
	select {
	case <-p.release:
		p.finished <- nil
		return []skills.MCPSkillSummary{{Name: "review", URI: "skill://remote/review", Description: "Review code"}}, nil
	case <-ctx.Done():
		p.finished <- ctx.Err()
		return nil, ctx.Err()
	}
}

func TestUsageWhileRemoteSkillDiscoveryIsStalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := skillstool.New([]skills.Skill{{Name: "local-skill"}}, t.TempDir())
		p := &commandMCPProvider{origin: "remote", started: make(chan struct{}, 2), release: make(chan struct{}), finished: make(chan error, 2)}
		healthy := &commandMCPProvider{origin: "healthy", started: make(chan struct{}, 2), release: make(chan struct{}), finished: make(chan error, 2)}
		close(healthy.release)
		st.SetMCPProviders([]skills.MCPSkillProvider{p, healthy})
		rt := &skillCommandRuntime{
			commandRuntime: commandRuntime{current: "root"},
			skillsets:      map[string]*skillstool.ToolSet{"root": st},
			realSkillRead:  true,
		}
		a, s, peer := newPromptTestAgent(t, rt)
		done := make(chan error, 1)
		go func() {
			_, err := a.Prompt(t.Context(), promptRequest("/usage"))
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			close(p.release)
			t.Fatal("/usage waited for remote skill discovery")
		}
		require.Len(t, p.started, 1)
		assert.Contains(t, strings.Join(peer.out.(*captureWriter).lines(), "\n"), "context limit unknown")
		assert.Contains(t, strings.Join(peer.out.(*captureWriter).lines(), "\n"), "healthy:review")
		require.NoError(t, <-healthy.finished)
		assert.True(t, isCommand(t.Context(), s, []acpsdk.ContentBlock{acpsdk.TextBlock("/local-skill")}))
		assert.False(t, isCommand(t.Context(), s, []acpsdk.ContentBlock{acpsdk.TextBlock("/remote:review")}))
		readDone := make(chan error, 1)
		go func() {
			out, handled, err := a.dispatchCommand(t.Context(), s, []acpsdk.ContentBlock{acpsdk.TextBlock("/healthy:review")})
			if err == nil && (handled || len(out) != 1 || !strings.Contains(out[0].Text.Text, "Skill body")) {
				err = errors.New("healthy skill body not returned")
			}
			readDone <- err
		}()
		synctest.Wait()
		select {
		case err := <-readDone:
			require.NoError(t, err)
		default:
			close(p.release)
			t.Fatal("healthy command waited for an unrelated provider")
		}
		require.NoError(t, a.emitAvailableCommands(t.Context(), s))
		require.Len(t, p.started, 1)
		synctest.Wait()

		time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances the discovery deadline
		synctest.Wait()
		require.ErrorIs(t, <-p.finished, context.DeadlineExceeded)

		time.Sleep(6 * time.Second) //nolint:forbidigo // synctest advances the retry interval
		close(p.release)
		require.NoError(t, a.emitAvailableCommands(t.Context(), s))
		synctest.Wait()
		require.NoError(t, <-p.finished)
		assert.Contains(t, strings.Join(peer.out.(*captureWriter).lines(), "\n"), "remote:review")
		resolved, handled, err := a.dispatchCommand(t.Context(), s, []acpsdk.ContentBlock{acpsdk.TextBlock("/remote:review")})
		require.NoError(t, err)
		assert.False(t, handled)
		assert.Contains(t, resolved[0].Text.Text, "Skill body")
		assert.Equal(t, []string{skills.FormatMCPSkillRef("healthy", "skill://remote/review"), skills.FormatMCPSkillRef("remote", "skill://remote/review")}, rt.reads)
		require.Len(t, p.started, 2)
	})
}

func TestRemoteSkillDiscoveryStartsWhenProviderBecomesReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &commandMCPProvider{origin: "remote", started: make(chan struct{}, 2), release: make(chan struct{}), finished: make(chan error, 2)}
		close(p.release)
		p.notReady.Store(true)
		st := skillstool.New(nil, t.TempDir())
		st.SetMCPProviders([]skills.MCPSkillProvider{p})
		rt := &skillCommandRuntime{
			commandRuntime: commandRuntime{current: "root"},
			skillsets:      map[string]*skillstool.ToolSet{"root": st},
		}
		a, s, peer := newPromptTestAgent(t, rt)
		require.NoError(t, a.emitAvailableCommands(t.Context(), s))
		synctest.Wait()
		require.Empty(t, p.started)
		p.notReady.Store(false)
		require.NoError(t, a.emitAvailableCommands(t.Context(), s))
		synctest.Wait()
		require.Len(t, p.started, 1)
		assert.Contains(t, strings.Join(peer.out.(*captureWriter).lines(), "\\n"), "remote:review")
	})
}

func TestRemoteSkillDiscoveryDoesNotAdvertiseAfterAgentSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &commandMCPProvider{origin: "old-agent", started: make(chan struct{}, 1), release: make(chan struct{}), finished: make(chan error, 1)}
		old := skillstool.New(nil, t.TempDir())
		old.SetMCPProviders([]skills.MCPSkillProvider{p})
		rt := &skillCommandRuntime{
			commandRuntime: commandRuntime{current: "root", commands: map[string]types.Commands{
				"root":  {"switch": {Agent: "other"}},
				"other": {},
			}},
			skillsets: map[string]*skillstool.ToolSet{
				"root":  old,
				"other": skillstool.New([]skills.Skill{{Name: "other-skill"}}, t.TempDir()),
			},
		}
		a, s, peer := newPromptTestAgent(t, rt)
		issued := make(chan error, 1)
		go func() { issued <- a.emitAvailableCommands(t.Context(), s) }()
		synctest.Wait()
		closeOnFailure := true
		defer func() {
			if closeOnFailure {
				close(p.release)
			}
		}()
		select {
		case err := <-issued:
			require.NoError(t, err)
		default:
			t.Fatal("command advertisement waited for remote discovery")
		}
		require.Len(t, p.started, 1)
		_, err := a.Prompt(t.Context(), promptRequest("/switch"))
		require.NoError(t, err)
		close(p.release)
		closeOnFailure = false
		synctest.Wait()
		require.NoError(t, <-p.finished)
		output := strings.Join(peer.out.(*captureWriter).lines(), "\n")
		assert.Contains(t, output, "other-skill")
		assert.NotContains(t, output, "old-agent:review")
	})
}

func TestInlineSkillCommands(t *testing.T) {
	rt := &skillCommandRuntime{
		commandRuntime: commandRuntime{current: "root", commands: map[string]types.Commands{
			"root":  {"collision": {Instruction: "Configured wins"}, "switch": {Agent: "other"}},
			"other": {},
		}},
		skillsets: map[string]*skillstool.ToolSet{
			"root": skillstool.New([]skills.Skill{
				{Name: "summarize", Description: "Summarize a passage"},
				{Name: "collision", Description: "Hidden"},
				{Name: "usage", Description: "Hidden built-in collision"},
				{Name: "isolated", Context: "fork"},
			}, t.TempDir()),
			"other": skillstool.New([]skills.Skill{{Name: "other-skill"}}, t.TempDir()),
		},
	}
	ctx := t.Context()
	s := &Session{rt: rt}
	a := &Agent{}
	cmds := availableCommands(configuredCommands(ctx, s), commandSkillToolset(s))
	names := func(commands []acpsdk.AvailableCommand) []string {
		out := make([]string, 0, len(commands))
		for _, command := range commands {
			out = append(out, command.Name)
		}
		return out
	}
	require.Equal(t, []string{"compact", "usage", "collision", "summarize", "switch"}, names(cmds))
	require.Equal(t, "Summarize a passage", cmds[3].Description)

	for _, name := range []string{"collision", "summarize", "isolated"} {
		prompt := []acpsdk.ContentBlock{acpsdk.TextBlock("/" + name + " short")}
		assert.Equal(t, name != "isolated", isCommand(ctx, s, prompt))
		out, handled, err := a.dispatchCommand(ctx, s, prompt)
		require.NoError(t, err)
		require.False(t, handled)
		require.Len(t, out, 1)
		switch name {
		case "collision":
			assert.Equal(t, "Configured wins short", out[0].Text.Text)
		case "summarize":
			assert.Contains(t, out[0].Text.Text, "User's request: short")
			assert.Contains(t, out[0].Text.Text, "<skill name=\"summarize\">\nSkill body\n</skill>")
		case "isolated":
			assert.Equal(t, prompt, out)
		}
	}
	require.Equal(t, []string{"summarize"}, rt.reads)

	_, handled, err := a.dispatchCommand(ctx, s, []acpsdk.ContentBlock{acpsdk.TextBlock("/switch")})
	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, []string{"compact", "usage", "other-skill"}, names(availableCommands(configuredCommands(ctx, s), commandSkillToolset(s))))
	assert.False(t, isCommand(ctx, s, []acpsdk.ContentBlock{acpsdk.TextBlock("/summarize")}))
}

func TestInlineSkillCommandsUseNextRequestAgent(t *testing.T) {
	ctx := t.Context()
	newAgent := func(name, body string, fork bool) *agent.Agent {
		skill := skills.Skill{Name: "shared", InlineContent: body}
		if fork {
			skill.Context = "fork"
		}
		return agent.New(name, "test", agent.WithModel(&mockProvider{id: modelsdev.NewID("test", name)}),
			agent.WithToolSets(skillstool.New([]skills.Skill{skill}, t.TempDir())))
	}
	root := newAgent("root", "entry skill body", false)
	worker := newAgent("worker", "isolated skill body", true)
	rt, err := runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(root, worker)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })
	a := &Agent{}
	prompt := []acpsdk.ContentBlock{acpsdk.TextBlock("/shared")}

	// A routed conversation's next prompt starts at the entry agent, even
	// when its previous turn ended at a session-local worker.
	routed := session.New()
	routed.SetRouted()
	routed.SetRouteAgent("worker")
	s := &Session{rt: rt, sess: routed}
	assert.True(t, isCommand(ctx, s, prompt))
	out, handled, err := a.dispatchCommand(ctx, s, prompt)
	require.NoError(t, err)
	require.False(t, handled)
	require.Len(t, out, 1)
	assert.Contains(t, out[0].Text.Text, "entry skill body")
	assert.NotContains(t, out[0].Text.Text, "isolated skill body")

	// A pinned worker really does start on the worker. The same name must
	// not make its fork skill visible or executable as an inline command.
	s.sess = session.New(session.WithAgentName("worker"))
	assert.False(t, isCommand(ctx, s, prompt))
	out, handled, err = a.dispatchCommand(ctx, s, prompt)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Equal(t, prompt, out)

	require.NoError(t, rt.SetCurrentAgent(ctx, "worker"))
	s.sess = routed
	assert.False(t, isCommand(ctx, s, prompt))
}

func TestNewSessionAdvertisesCommandsAfterResponse(t *testing.T) {
	t.Parallel()
	wd := t.TempDir()
	a := NewAgent(nil, &config.RuntimeConfig{}, session.NewInMemorySessionStore())
	a.loadTeam = func(context.Context, string) (*teamloader.LoadResult, error) {
		root := agent.New("root", "test",
			agent.WithModel(&mockProvider{id: modelsdev.NewID("test", "commands")}),
			agent.WithToolSets(skillstool.New([]skills.Skill{{Name: "demo", Description: "Demo skill"}}, wd)),
		)
		return &teamloader.LoadResult{Team: team.New(team.WithAgents(root))}, nil
	}

	input, send := io.Pipe()
	out := &captureWriter{}
	conn := a.NewConnection(out, input)
	t.Cleanup(func() {
		_ = send.Close()
		select {
		case <-conn.Done():
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for ACP connection shutdown")
		}
		require.NoError(t, a.Stop(t.Context()))
	})

	encoder := json.NewEncoder(send)
	require.NoError(t, encoder.Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}},
	}))
	require.Eventually(t, func() bool { return len(out.lines()) >= 1 }, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, encoder.Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": wd, "mcpServers": []any{}},
	}))
	require.Eventually(t, func() bool { return len(out.lines()) >= 3 }, 5*time.Second, 10*time.Millisecond)

	lines := out.lines()
	require.Len(t, lines, 3)
	type wireMessage struct {
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Params json.RawMessage `json:"params"`
	}
	messages := make([]wireMessage, 0, len(lines))
	for _, line := range lines {
		var message wireMessage
		require.NoError(t, json.Unmarshal([]byte(line), &message))
		messages = append(messages, message)
	}

	var initialized acpsdk.InitializeResponse
	require.NoError(t, json.Unmarshal(messages[0].Result, &initialized))
	assert.Equal(t, acpsdk.ProtocolVersion(acpsdk.ProtocolVersionNumber), initialized.ProtocolVersion)

	assert.Empty(t, messages[1].Method, "session/new response must precede command advertisement")
	var created acpsdk.NewSessionResponse
	require.NoError(t, json.Unmarshal(messages[1].Result, &created))
	require.NotEmpty(t, created.SessionId)

	assert.Equal(t, "session/update", messages[2].Method)
	var notification acpsdk.SessionNotification
	require.NoError(t, json.Unmarshal(messages[2].Params, &notification))
	assert.Equal(t, created.SessionId, notification.SessionId)
	require.NotNil(t, notification.Update.AvailableCommandsUpdate)
	var names []string
	for _, command := range notification.Update.AvailableCommandsUpdate.AvailableCommands {
		names = append(names, command.Name)
	}
	assert.Equal(t, []string{"compact", "usage", "demo"}, names)
}
