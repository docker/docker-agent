package mcp

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"sync"
	"sync/atomic"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	otelmcp "github.com/docker/docker-agent/pkg/telemetry/mcp"
	"github.com/docker/docker-agent/pkg/tools"
)

// errSessionNotInitialized indicates no active MCP ClientSession exists yet
// (for example, before Connect completes or while a reconnect is in progress).
var errSessionNotInitialized = errors.New("session not initialized")

// sessionClient provides shared session-management logic for MCP client
// implementations. Both stdioMCPClient and remoteMCPClient embed it to avoid
// duplicating the session-nil guards, notification handlers, and delegating
// methods.
//
// `serverAddress` is captured at construction time (the remote URL for
// HTTP/SSE clients, the executable name for stdio clients) and stamped on
// every CLIENT-kind MCP span as the OTel `server.address` attribute. Without
// it, a `tools/list` failure span carries `mcp.method.name=tools/list` and
// nothing else identifying which target produced the error — useful in a
// single-MCP agent, useless in any agent wired to two or more.
type sessionClient struct {
	session                  *gomcp.ClientSession
	events                   *eventClient
	nextEventID              atomic.Uint64
	experimentalEvents       bool
	skills                   *skillClient
	experimentalSkills       bool
	tasks                    *taskClient
	experimentalTasks        bool
	sanitizeError            func(error) error
	serverAddress            string
	toolListChangedHandler   func()
	promptListChangedHandler func()
	elicitationHandler       tools.ElicitationHandler
	oauthSuccessHandler      func()
	inflight                 map[uint64]inflightCall
	nextInflight             uint64
	mu                       sync.RWMutex
}

type inflightCall struct {
	scope  tools.HandlerScope
	ctx    context.Context //nolint:containedctx // bounded by CallTool; canceled when unregistered
	cancel context.CancelFunc
}

func (c *sessionClient) safeError(err error) error {
	if c.sanitizeError != nil {
		return c.sanitizeError(err)
	}
	return err
}

// setSession stores the session under the write lock.
func (c *sessionClient) setSession(s *gomcp.ClientSession) {
	c.setSessionWithTasks(s, nil)
}

// setSessionWithTasks stores the session and its associated task client
// atomically under the write lock so in-flight calls on a previous session
// retain their own task state during reconnects.
func (c *sessionClient) setSessionWithTasks(s *gomcp.ClientSession, tasks *taskClient) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session = s
	c.tasks = tasks
}

// setSessionWithTasksAndSkills stores the session, task client, and skill
// client atomically under the write lock, resetting any replaced skill client.
func (c *sessionClient) setSessionWithTasksAndSkills(s *gomcp.ClientSession, tasks *taskClient, skills *skillClient) {
	c.mu.Lock()
	prevSkills := c.skills
	c.session = s
	c.tasks = tasks
	c.skills = skills
	c.mu.Unlock()

	if prevSkills != nil && prevSkills != skills {
		prevSkills.reset()
	}
}

// clearSession clears c.session, c.tasks, and c.skills only if s is still the
// active session, so a concurrent reconnect is never clobbered.
func (c *sessionClient) clearSession(s *gomcp.ClientSession) {
	if s == nil {
		return
	}
	c.mu.Lock()
	var skills *skillClient
	if c.session == s {
		c.session = nil
		c.tasks = nil
		skills = c.skills
		c.skills = nil
	}
	c.mu.Unlock()

	if skills != nil {
		skills.reset()
	}
}

func (c *sessionClient) isCurrentSession(s *gomcp.ClientSession) bool {
	if s == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session == s
}

// ServerAddress returns the connection identifier captured at construction
// time (URL for remote clients, executable name for stdio). Exposed so
// the parent `toolset.start` span can stamp it as `server.address` —
// otherwise an Initialize failure surfaces the error message but no
// indication of which MCP target produced it.
func (c *sessionClient) ServerAddress() string {
	return c.serverAddress
}

// getSession returns the current session under the read lock.
func (c *sessionClient) getSession() *gomcp.ClientSession {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session
}

// getSessionAndTasks returns the current session and its associated task
// client together under the read lock.
func (c *sessionClient) getSessionAndTasks() (*gomcp.ClientSession, *taskClient) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session, c.tasks
}

// notificationHandlers returns ToolListChanged and PromptListChanged closures
// suitable for gomcp.ClientOptions. They read the registered handler under the
// read lock and invoke it if non-nil.
func (c *sessionClient) notificationHandlers() (
	toolChanged func(context.Context, *gomcp.ToolListChangedRequest),
	promptChanged func(context.Context, *gomcp.PromptListChangedRequest),
) {
	toolChanged = func(_ context.Context, _ *gomcp.ToolListChangedRequest) {
		c.mu.RLock()
		h := c.toolListChangedHandler
		c.mu.RUnlock()
		if h != nil {
			h()
		}
	}
	promptChanged = func(_ context.Context, _ *gomcp.PromptListChangedRequest) {
		c.mu.RLock()
		h := c.promptListChangedHandler
		c.mu.RUnlock()
		if h != nil {
			h()
		}
	}
	return toolChanged, promptChanged
}

func (c *sessionClient) SetToolListChangedHandler(handler func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.toolListChangedHandler = handler
}

func (c *sessionClient) SetPromptListChangedHandler(handler func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.promptListChangedHandler = handler
}

func (c *sessionClient) Wait() error {
	s := c.getSession()
	if s == nil {
		return nil
	}
	err := s.Wait()
	c.clearSession(s)
	return err
}

func (c *sessionClient) Close(context.Context) error {
	return c.closeBoundSession(c.captureBoundSession())
}

// boundSession captures the per-connection state installed by a single
// Initialize so Wait, Detach, and Close operate on that exact connection
// without disturbing a replacement session or its events/skills.
type boundSession struct {
	session *gomcp.ClientSession
	tasks   *taskClient
	events  *eventClient
	skills  *skillClient
}

func (c *sessionClient) captureBoundSession() boundSession {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return boundSession{
		session: c.session,
		tasks:   c.tasks,
		events:  c.events,
		skills:  c.skills,
	}
}

func (c *sessionClient) waitBoundSession(b boundSession) error {
	if b.session == nil {
		return nil
	}
	err := b.session.Wait()
	c.clearSession(b.session)
	if b.skills != nil {
		b.skills.reset()
	}
	return err
}

func (c *sessionClient) closeBoundSession(b boundSession) error {
	c.mu.Lock()
	if b.session != nil && c.session == b.session {
		c.session = nil
		c.tasks = nil
	}
	if b.events != nil && c.events == b.events {
		c.events = nil
	}
	if b.skills != nil && c.skills == b.skills {
		c.skills = nil
	}
	c.mu.Unlock()

	if b.events != nil {
		b.events.close()
	}
	if b.skills != nil {
		b.skills.reset()
	}
	var err error
	if b.session != nil {
		err = b.session.Close()
	}
	if b.tasks != nil {
		b.tasks.close()
	}
	return err
}

func (c *sessionClient) ListTools(ctx context.Context, request *gomcp.ListToolsParams) iter.Seq2[*gomcp.Tool, error] {
	s := c.getSession()
	if s == nil {
		return func(yield func(*gomcp.Tool, error) bool) {
			yield(nil, errSessionNotInitialized)
		}
	}
	// Start the span and the underlying RPC inside the closure so a
	// caller that obtains the iterator and never iterates does not
	// leak the span (and the in-flight RPC). Span lifetime now equals
	// iteration lifetime.
	return func(yield func(*gomcp.Tool, error) bool) {
		spanCtx, span := otelmcp.StartClient(ctx, otelmcp.CallOptions{
			Method:        otelmcp.MethodToolsList,
			SessionID:     s.ID(),
			ServerAddress: c.serverAddress,
		})
		defer span.End()

		// Stamp the tool count on the span when iteration finishes —
		// answers "what did this server actually return?" without
		// having to walk into the JSON-RPC payload. Counts only the
		// tools the iterator yielded successfully; partial counts are
		// preserved when the caller breaks out early.
		var count int
		defer func() {
			span.SetAttributes(attribute.Int("cagent.mcp.tools.count", count))
		}()

		if request != nil {
			request.Meta = otelmcp.EnsureMeta(request.Meta)
			otelmcp.InjectMeta(spanCtx, request.Meta)
		}
		for tool, err := range s.Tools(spanCtx, request) {
			if err != nil {
				// Record each error inline rather than only the
				// last one — paginated lists may yield multiple
				// failures and the trace should reflect them all.
				err = c.safeError(err)
				span.RecordError(err, "")
			} else if tool != nil {
				count++
			}
			if !yield(tool, err) {
				return
			}
		}
	}
}

func (c *sessionClient) CallTool(ctx context.Context, request *gomcp.CallToolParams) (*gomcp.CallToolResult, error) {
	return c.callOnSession(ctx, nil, request)
}

func (c *sessionClient) callOnSession(ctx context.Context, expected *gomcp.ClientSession, request *gomcp.CallToolParams) (*gomcp.CallToolResult, error) {
	s, tasks := c.getSessionAndTasks()
	if expected != nil && s != expected {
		return nil, tools.ErrMCPAppUnavailable
	}
	if s == nil {
		return nil, errSessionNotInitialized
	}
	opts := otelmcp.CallOptions{
		Method:        otelmcp.MethodToolsCall,
		SessionID:     s.ID(),
		ServerAddress: c.serverAddress,
	}
	if request != nil {
		opts.ToolName = request.Name
	}
	spanCtx, span := otelmcp.StartClient(ctx, opts)
	defer span.End()

	if request != nil {
		request.Meta = otelmcp.EnsureMeta(request.Meta)
		otelmcp.InjectMeta(spanCtx, request.Meta)
	}

	var taskCall *taskCallHandle
	if tasks != nil {
		spanCtx, taskCall = tasks.beginCall(spanCtx)
		defer taskCall.release()
	}

	callID := c.registerCallContext(spanCtx)
	defer c.unregisterCallContext(callID)
	result, err := s.CallTool(spanCtx, request)
	callState := taskCall.state()
	if callState.rejectedTaskID != "" && tasks != nil && tasksSupported(s.InitializeResult()) {
		tasks.cancelBestEffort(spanCtx, s, callState.rejectedTaskID)
	}
	if err != nil && taskCall != nil {
		if spanCtx.Err() == nil && !errors.Is(err, context.Canceled) {
			if callState.rejectedErr != nil {
				err = &taskExecutionError{err: callState.rejectedErr}
			} else if callState.taskSeen && !isTaskExecutionError(err) {
				err = &taskExecutionError{err: err}
			}
		}
	} else if err == nil && result != nil && tasks != nil {
		if marker, ok := result.Meta[internalTaskRejectedMeta].(string); ok && tasks.ownsRejectionMarker(marker) {
			delete(result.Meta, internalTaskRejectedMeta)
			result = nil
			if spanCtx.Err() != nil {
				err = spanCtx.Err()
			} else {
				rejErr := callState.rejectedErr
				if rejErr == nil {
					if tasks.isClosed() {
						rejErr = errTaskClientClosed
					} else {
						rejErr = errTaskHandoffLimitExceeded
					}
				}
				err = &taskExecutionError{err: rejErr}
			}
		} else if token, ok := result.Meta[internalTaskTokenMeta].(string); ok && tasks.ownsToken(token) {
			delete(result.Meta, internalTaskTokenMeta)
			if task, found := tasks.takeCreatedTask(token); found {
				result, err = tasks.waitForTask(spanCtx, s, task, c.invokeElicitationHandler)
			} else if spanCtx.Err() != nil {
				result = nil
				err = spanCtx.Err()
			} else {
				result = nil
				err = &taskExecutionError{err: errors.New("MCP task state was cleared before task execution could start")}
			}
		} else if callState.droppedOnDone && spanCtx.Err() != nil {
			result = nil
			err = spanCtx.Err()
		}
	}
	if err != nil {
		err = c.safeError(err)
		span.RecordError(err, "")
	}
	return result, err
}

func (c *sessionClient) ListPrompts(ctx context.Context, request *gomcp.ListPromptsParams) iter.Seq2[*gomcp.Prompt, error] {
	s := c.getSession()
	if s == nil {
		return func(yield func(*gomcp.Prompt, error) bool) {
			yield(nil, errSessionNotInitialized)
		}
	}
	return func(yield func(*gomcp.Prompt, error) bool) {
		// Span and RPC start at iteration time so an unused
		// iterator never leaks either.
		spanCtx, span := otelmcp.StartClient(ctx, otelmcp.CallOptions{
			Method:        otelmcp.MethodPromptsList,
			SessionID:     s.ID(),
			ServerAddress: c.serverAddress,
		})
		defer span.End()

		if request != nil {
			request.Meta = otelmcp.EnsureMeta(request.Meta)
			otelmcp.InjectMeta(spanCtx, request.Meta)
		}
		for prompt, err := range s.Prompts(spanCtx, request) {
			if err != nil {
				err = c.safeError(err)
				span.RecordError(err, "")
			}
			if !yield(prompt, err) {
				return
			}
		}
	}
}

func (c *sessionClient) GetPrompt(ctx context.Context, request *gomcp.GetPromptParams) (*gomcp.GetPromptResult, error) {
	s := c.getSession()
	if s == nil {
		return nil, errSessionNotInitialized
	}
	opts := otelmcp.CallOptions{
		Method:        otelmcp.MethodPromptsGet,
		SessionID:     s.ID(),
		ServerAddress: c.serverAddress,
	}
	if request != nil {
		opts.PromptName = request.Name
	}
	spanCtx, span := otelmcp.StartClient(ctx, opts)
	defer span.End()

	if request != nil {
		request.Meta = otelmcp.EnsureMeta(request.Meta)
		otelmcp.InjectMeta(spanCtx, request.Meta)
	}

	result, err := s.GetPrompt(spanCtx, request)
	if err != nil {
		err = c.safeError(err)
		span.RecordError(err, "")
	}
	return result, err
}

func (c *sessionClient) registerCallContext(ctx context.Context) uint64 {
	scope, scoped := tools.HandlerScopeFrom(ctx)
	if !scoped {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextInflight++
	if c.inflight == nil {
		c.inflight = make(map[uint64]inflightCall)
	}
	ownerCtx, cancel := context.WithCancel(ctx)
	c.inflight[c.nextInflight] = inflightCall{scope: scope, ctx: ownerCtx, cancel: cancel}
	return c.nextInflight
}

func (c *sessionClient) unregisterCallContext(id uint64) {
	if id == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if call, ok := c.inflight[id]; ok {
		call.cancel()
	}
	delete(c.inflight, id)
}

func (c *sessionClient) elicitationContext(fallback context.Context) (context.Context, func()) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.inflight) == 1 {
		for _, call := range c.inflight {
			// Connection contexts outlive turns; retain the owning call's trace instead.
			owner := trace.ContextWithSpanContext(fallback, trace.SpanContextFromContext(call.ctx))
			ctx, cancel := context.WithCancel(tools.WithHandlerScope(owner, call.scope))
			stop := context.AfterFunc(call.ctx, cancel)
			if call.ctx.Err() != nil {
				cancel()
			}
			return ctx, func() { stop(); cancel() }
		}
	}
	return tools.WithoutHandlerScope(fallback), func() {}
}

// handleElicitationRequest forwards incoming elicitation requests from the MCP
// server to the registered handler. It is used as the gomcp ElicitationHandler
// callback for both stdio and remote clients.
func (c *sessionClient) handleElicitationRequest(ctx context.Context, req *gomcp.ElicitRequest) (*gomcp.ElicitResult, error) {
	ctx, release := c.elicitationContext(ctx)
	defer release()
	return c.invokeElicitationHandler(ctx, req.Params)
}

// invokeElicitationHandler invokes the registered elicitation handler directly
// using ctx as-is, without inferring or stripping handler scope. Callers that
// already hold the owning call's context (such as task input requests) use
// this directly.
func (c *sessionClient) invokeElicitationHandler(ctx context.Context, params *gomcp.ElicitParams) (*gomcp.ElicitResult, error) {
	slog.DebugContext(ctx, "Received elicitation request from MCP server", "message", params.Message)

	c.mu.RLock()
	handler := c.elicitationHandler
	c.mu.RUnlock()

	if handler == nil {
		return nil, errors.New("no elicitation handler configured")
	}

	result, err := handler(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("elicitation failed: %w", err)
	}

	return &gomcp.ElicitResult{
		Action:  string(result.Action),
		Content: result.Content,
	}, nil
}

// SetElicitationHandler sets the handler that processes elicitation requests
// from the MCP server.
func (c *sessionClient) SetElicitationHandler(handler tools.ElicitationHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elicitationHandler = handler
}

// requestElicitation invokes the registered elicitation handler directly.
// This is used by the OAuth transport to trigger elicitation outside of
// the normal MCP request flow.
//
// When no handler is wired up (typically because the OAuth flow ran before
// the runtime had a chance to attach its elicitation bridge — e.g. during
// a startup probe whose context lost the WithoutInteractivePrompts marker),
// we surface the recognisable AuthorizationRequiredError sentinel rather
// than a bare "no elicitation handler configured" error. That keeps the
// failure mode of "client side not ready yet" identical to the explicit
// non-interactive deferral: the toolset is flagged as needing auth and
// silently retried on the next conversation turn, instead of bubbling a
// confusing message up to the user.
func (c *sessionClient) requestElicitation(ctx context.Context, req *gomcp.ElicitParams) (tools.ElicitationResult, error) {
	c.mu.RLock()
	handler := c.elicitationHandler
	c.mu.RUnlock()

	if handler == nil {
		slog.DebugContext(ctx, "OAuth flow requested elicitation before the runtime wired up a handler; deferring")
		return tools.ElicitationResult{}, &AuthorizationRequiredError{}
	}

	return handler(ctx, req)
}

// SetOAuthSuccessHandler sets the handler called when an OAuth flow completes.
func (c *sessionClient) SetOAuthSuccessHandler(handler func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.oauthSuccessHandler = handler
}

// oauthSuccess invokes the request-scoped OAuth success callback, then falls
// back to the registered default for contexts without a scope.
func (c *sessionClient) oauthSuccess(ctx context.Context) {
	if tools.HasHandlerScope(ctx) {
		tools.NotifyScopedOAuthSuccess(ctx)
		return
	}
	c.mu.RLock()
	handler := c.oauthSuccessHandler
	c.mu.RUnlock()

	if handler != nil {
		handler()
	}
}

// SetManagedOAuth is a no-op at the session level. The remoteMCPClient
// overrides this to store the managed flag for its OAuth transport.
func (c *sessionClient) SetManagedOAuth(bool) {}

// SetUnmanagedOAuthRedirectURI is a no-op at the session level. The
// remoteMCPClient overrides this to store the URI for its OAuth transport.
// Stdio MCP clients never run OAuth (they have no HTTP transport to
// authenticate), so the URI is ignored there too.
func (c *sessionClient) SetUnmanagedOAuthRedirectURI(string) {}
