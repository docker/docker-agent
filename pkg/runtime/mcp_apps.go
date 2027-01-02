package runtime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/httpclient"
	"github.com/docker/docker-agent/pkg/lrucache"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/telemetry/genai"
	"github.com/docker/docker-agent/pkg/tools"
)

// MCPApps is an optional capability of a local runtime built with WithMCPApps.
// Drain each tool stream and answer confirmations via Resume, as for RunStream.
type MCPApps interface {
	ReadMCPApp(ctx context.Context, sess *session.Session, appID string) (*mcp.ReadResourceResult, error)
	CallMCPAppTool(ctx context.Context, sess *session.Session, appID, name string, args map[string]any) (<-chan Event, error)
}

// MCPAppEvent is private to the host. Tool and Result are MCP JSON, not chat messages.
type MCPAppEvent struct {
	AgentContext

	Type        string          `json:"type"`
	ToolCallID  string          `json:"tool_call_id"`
	AppID       string          `json:"app_id"`
	ResourceURI string          `json:"resource_uri"`
	Tool        json.RawMessage `json:"tool"`
	Arguments   map[string]any  `json:"arguments"`
	Result      json.RawMessage `json:"result"`
}

type MCPAppResultEvent struct {
	AgentContext

	Type       string          `json:"type"`
	ToolCallID string          `json:"tool_call_id"`
	Result     json.RawMessage `json:"result"`
}

type appBinding struct {
	sessionID string
	agent     *agent.Agent
	source    tools.MCPAppSource
}

type appRegistry struct {
	mu     sync.Mutex
	views  *lrucache.LRU[string, appBinding]
	busy   bool
	cancel context.CancelFunc
}

var ErrMCPAppBusy = errors.New("another run is active")

// WithMCPApps opts a host into MCP Apps before the team's toolsets start.
// Use a dedicated team per client: capability negotiation is connection-scoped.
func WithMCPApps() Opt {
	return func(r *LocalRuntime) {
		r.apps = &appRegistry{views: lrucache.New[string, appBinding](64)}
	}
}

func (r *LocalRuntime) enableMCPApps() {
	for _, name := range r.team.AgentNames() {
		a, err := r.team.Agent(name)
		if err != nil {
			continue
		}
		for _, set := range a.ToolSets() {
			for _, host := range tools.FindAll[interface{ EnableMCPApps() }](set) {
				host.EnableMCPApps()
			}
		}
	}
}

// ForgetMCPApps releases view handles when an embedder replaces the conversation.
func (r *LocalRuntime) ForgetMCPApps() {
	if r.apps == nil {
		return
	}
	r.apps.mu.Lock()
	defer r.apps.mu.Unlock()
	if r.apps.views != nil {
		r.apps.views.Clear()
	}
}

// ReleaseSession releases per-conversation acting-window state held by toolsets
// (such as MCP skill manifests) for a retired conversation ID.
func (r *LocalRuntime) ReleaseSession(sessionID string) {
	if sessionID == "" || r.team == nil {
		return
	}
	type sessionReleaser interface {
		ReleaseSession(sessionID string)
	}
	for _, name := range r.team.AgentNames() {
		a, err := r.team.Agent(name)
		if err != nil {
			continue
		}
		for _, set := range a.ToolSets() {
			for _, rel := range tools.FindAll[sessionReleaser](set) {
				rel.ReleaseSession(sessionID)
			}
		}
	}
}

func (apps *appRegistry) close() {
	apps.mu.Lock()
	defer apps.mu.Unlock()
	apps.views = nil
	if apps.cancel != nil {
		apps.cancel()
	}
}

// A runtime's resume channel has no call ID. App calls and model turns must
// never compete for the same approval.
func (apps *appRegistry) begin(cancel context.CancelFunc) error {
	apps.mu.Lock()
	defer apps.mu.Unlock()
	if apps.views == nil {
		return tools.ErrMCPAppUnavailable
	}
	if apps.busy {
		return ErrMCPAppBusy
	}
	apps.busy, apps.cancel = true, cancel
	return nil
}

func (apps *appRegistry) end() {
	apps.mu.Lock()
	defer apps.mu.Unlock()
	apps.busy, apps.cancel = false, nil
}

func (apps *appRegistry) register(sess *session.Session, a *agent.Agent, callID string, app *tools.MCPApp) *MCPAppEvent {
	definition, err := json.Marshal(app.Tool)
	if err != nil {
		return nil
	}
	result, err := appPayload(a, app.Result)
	if err != nil {
		return nil
	}
	apps.mu.Lock()
	defer apps.mu.Unlock()
	if apps.views == nil {
		return nil
	}
	id := rand.Text()
	apps.views.Put(id, appBinding{sessionID: sess.ID, agent: a, source: app.Source})
	return &MCPAppEvent{
		AgentContext: newAgentContext(a.Name()),
		Type:         "mcp_app",
		ToolCallID:   callID,
		AppID:        id,
		ResourceURI:  app.URI,
		Tool:         definition,
		Arguments:    app.Arguments,
		Result:       result,
	}
}

func appPayload(a *agent.Agent, result *mcp.CallToolResult) (json.RawMessage, error) {
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	if a.RedactSecrets() {
		data, _ = builtins.RedactJSON(data)
		if len(data) == 0 {
			return nil, errors.New("could not redact MCP app result")
		}
	}
	return data, nil
}

func (r *LocalRuntime) appBinding(sess *session.Session, id string) (appBinding, error) {
	if r.apps == nil || sess == nil {
		return appBinding{}, tools.ErrMCPAppUnavailable
	}
	r.apps.mu.Lock()
	defer r.apps.mu.Unlock()
	if r.apps.views == nil {
		return appBinding{}, tools.ErrMCPAppUnavailable
	}
	view, ok := r.apps.views.Get(id)
	if !ok || view.sessionID != sess.ID || view.agent != r.resolveSessionAgent(sess) {
		return appBinding{}, tools.ErrMCPAppUnavailable
	}
	return view, nil
}

func (r *LocalRuntime) ReadMCPApp(ctx context.Context, sess *session.Session, id string) (*mcp.ReadResourceResult, error) {
	view, err := r.appBinding(sess, id)
	if err != nil {
		return nil, err
	}
	return view.source.ReadResource(httpclient.ContextWithSessionID(ctx, sess.ID))
}

func (r *LocalRuntime) CallMCPAppTool(ctx context.Context, sess *session.Session, id, name string, args map[string]any) (<-chan Event, error) {
	view, err := r.appBinding(sess, id)
	if err != nil {
		return nil, err
	}
	tool, err := view.source.Tool(name)
	if err != nil {
		return nil, err
	}
	if slices.Contains(sess.ExcludedTools, tool.Name) || (len(sess.AllowedTools) != 0 && !toolNameMatchesAny(tool.Name, sess.AllowedTools)) {
		return nil, tools.ErrConfirmationDenied
	}
	if args == nil {
		args = map[string]any{}
	}
	input, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	if err := r.apps.begin(cancel); err != nil {
		cancel()
		return nil, err
	}
	tc := tools.ToolCall{ID: rand.Text(), Type: "function", Function: tools.FunctionCall{Name: tool.Name, Arguments: string(input)}}
	ctx = httpclient.ContextWithSessionID(ctx, sess.ID)
	ctx = genai.WithConversationID(ctx, sess.ID)
	ctx = tools.WithHandlerScope(ctx, tools.HandlerScope{Elicitation: r.elicitationHandler})
	events := make(chan Event, defaultEventChannelCapacity)
	sink := NewChannelSink(events)
	a := view.agent
	go func() {
		prev := r.elicitation.swap(events)
		defer r.elicitation.restoreAndClose(events, prev)
		defer r.apps.end()
		defer cancel()
		d := r.toolDispatcher(a, sink)
		res, err := d.RunOutOfBand(ctx, sess, tc, tool, &sinkEmitter{r: r, events: sink})
		if err != nil {
			sink.Emit(ErrorForSession(sess.ID, err.Error()))
			return
		}
		if res == nil || res.MCPApp == nil {
			sink.Emit(ErrorForSession(sess.ID, "MCP app tool failed"))
			return
		}
		result, err := appPayload(a, res.MCPApp.Result)
		if err != nil {
			sink.Emit(ErrorForSession(sess.ID, "invalid MCP app result"))
			return
		}
		sink.Emit(&MCPAppResultEvent{AgentContext: newAgentContext(a.Name()), Type: "mcp_app_result", ToolCallID: tc.ID, Result: result})
	}()
	return events, nil
}
