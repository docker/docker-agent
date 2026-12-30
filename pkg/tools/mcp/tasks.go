package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	tasksExtension           = "io.modelcontextprotocol/tasks"
	tasksMinProtocolVersion  = "2026-07-28"
	internalTaskTokenMeta    = "docker-agent/createdTaskToken"
	internalTaskRejectedMeta = "docker-agent/rejectedTaskHandoff"
	// defaultMaxTaskHandoffBytes caps the total raw CreateTaskResult payload
	// bytes retained in taskClient.created awaiting delivery to CallTool.
	defaultMaxTaskHandoffBytes = 4 << 20
	// defaultMaxTaskCancelIDBytes caps the total bytes of rejected task IDs
	// retained on active calls awaiting best-effort tasks/cancel.
	defaultMaxTaskCancelIDBytes = 64 << 10
	defaultTaskPollInterval     = time.Second
	taskCancelTimeout           = 5 * time.Second
	maxTaskDurationMs           = math.MaxInt64 / int64(time.Millisecond)
)

var (
	errTaskHandoffLimitExceeded = errors.New("MCP task handoff buffer limit exceeded")
	errTaskClientClosed         = errors.New("MCP task client closed before handoff completed")
)

type taskStatus string

const (
	taskStatusWorking       taskStatus = "working"
	taskStatusInputRequired taskStatus = "input_required"
	taskStatusCompleted     taskStatus = "completed"
	taskStatusFailed        taskStatus = "failed"
	taskStatusCancelled     taskStatus = "cancelled"
)

type taskData struct {
	TaskID         string                `json:"taskId"`
	Status         taskStatus            `json:"status"`
	StatusMessage  string                `json:"statusMessage,omitempty"`
	CreatedAt      string                `json:"createdAt"`
	LastUpdatedAt  string                `json:"lastUpdatedAt"`
	TTLMs          *int64                `json:"ttlMs"`
	PollIntervalMs *int64                `json:"pollIntervalMs,omitempty"`
	InputRequests  gomcp.InputRequestMap `json:"inputRequests,omitempty"`
	Result         json.RawMessage       `json:"result,omitempty"`
	Error          *jsonrpc.Error        `json:"error,omitempty"`
}

type taskGetParams struct {
	gomcp.ParamsBase

	TaskID string `json:"taskId"`
}

type taskGetResult struct {
	gomcp.ResultBase
	taskData

	ResultType string `json:"resultType"`
}

type taskUpdateParams struct {
	gomcp.ParamsBase

	TaskID         string                 `json:"taskId"`
	InputResponses gomcp.InputResponseMap `json:"inputResponses"`
}

type taskUpdateResult struct {
	gomcp.ResultBase

	ResultType string `json:"resultType"`
}

type taskCancelParams struct {
	gomcp.ParamsBase

	TaskID string `json:"taskId"`
}

type taskCancelResult struct {
	gomcp.ResultBase

	ResultType string `json:"resultType"`
}

// taskExecutionError marks an error that occurred after a server created an
// asynchronous task. Callers use isTaskExecutionError to avoid blindly
// re-issuing a non-idempotent tools/call on reconnect.
type taskExecutionError struct {
	err error
}

func (e *taskExecutionError) Error() string { return e.err.Error() }
func (e *taskExecutionError) Unwrap() error { return e.err }

func isTaskExecutionError(err error) bool {
	var target *taskExecutionError
	return errors.As(err, &target)
}

type taskHandoffEntry struct {
	task  *taskData
	bytes int
	call  *activeTaskCall
}

type pendingTaskRequest struct {
	method string
	call   *activeTaskCall
}

type activeTaskCall struct {
	wireID         string
	claimedID      string
	token          string
	rejectedErr    error
	rejectedTaskID string
	claimDone      chan struct{}
	taskSeen       bool
	droppedOnDone  bool
	done           bool
}

type taskCallContextKey struct{}

func taskCallFromContext(ctx context.Context) *activeTaskCall {
	if ctx == nil {
		return nil
	}
	call, _ := ctx.Value(taskCallContextKey{}).(*activeTaskCall)
	return call
}

type taskCallHandle struct {
	client     *taskClient
	call       *activeTaskCall
	stopCancel func() bool
}

func (h *taskCallHandle) release() {
	if h == nil || h.client == nil || h.call == nil {
		return
	}
	if h.stopCancel != nil {
		h.stopCancel()
	}
	c := h.client
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishCallLocked(h.call)
	if n := len(h.call.rejectedTaskID); n > 0 {
		c.retainedCancelBytes = max(0, c.retainedCancelBytes-n)
		h.call.rejectedTaskID = ""
	}
}

func (h *taskCallHandle) state() activeTaskCall {
	if h == nil || h.client == nil || h.call == nil {
		return activeTaskCall{}
	}
	h.client.mu.Lock()
	defer h.client.mu.Unlock()
	return *h.call
}

// Experimental SEP-2663 Tasks client (spec 2026-07-28).
// Transport adapters rewrite CreateTaskResult into an internal _meta token
// bounded by maxHandoffBytes and owned by the initiating CallTool call.
type taskClient struct {
	mu                  sync.Mutex
	created             map[string]taskHandoffEntry
	pending             map[string]pendingTaskRequest
	retainedBytes       int
	maxHandoffBytes     int
	retainedCancelBytes int
	maxCancelIDBytes    int
	closed              bool
	tokenPrefix         string
	nextID              atomic.Uint64
	sanitizeError       func(error) error
	defaultPollInterval time.Duration
}

func newTaskClient(client *gomcp.Client) (*taskClient, error) {
	if err := gomcp.AddSendingCustomMethod[*taskGetParams, *taskGetResult](client, "tasks/get"); err != nil {
		return nil, err
	}
	if err := gomcp.AddSendingCustomMethod[*taskUpdateParams, *taskUpdateResult](client, "tasks/update"); err != nil {
		return nil, err
	}
	if err := gomcp.AddSendingCustomMethod[*taskCancelParams, *taskCancelResult](client, "tasks/cancel"); err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("generating task token prefix: %w", err)
	}
	return &taskClient{
		created:          make(map[string]taskHandoffEntry),
		pending:          make(map[string]pendingTaskRequest),
		maxHandoffBytes:  defaultMaxTaskHandoffBytes,
		maxCancelIDBytes: defaultMaxTaskCancelIDBytes,
		tokenPrefix:      hex.EncodeToString(nonce[:]),
	}, nil
}

func (c *taskClient) isClosed() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *taskClient) safeError(err error) error {
	if err != nil && c.sanitizeError != nil {
		return c.sanitizeError(err)
	}
	return err
}

func (c *taskClient) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	clear(c.created)
	clear(c.pending)
	c.retainedBytes = 0
	c.retainedCancelBytes = 0
}

func (c *taskClient) beginCall(ctx context.Context) (context.Context, *taskCallHandle) {
	call := &activeTaskCall{done: ctx.Err() != nil}
	handle := &taskCallHandle{client: c, call: call}
	handle.stopCancel = context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.finishCallLocked(call)
	})
	return context.WithValue(ctx, taskCallContextKey{}, call), handle
}

func (c *taskClient) finishCallLocked(call *activeTaskCall) {
	call.done = true
	if call.wireID != "" {
		if req, ok := c.pending[call.wireID]; ok && req.call == call {
			delete(c.pending, call.wireID)
		}
		call.wireID = ""
	}
	if call.token != "" {
		c.deleteCreatedLocked(call.token)
	}
}

func (c *taskClient) trackPendingRequest(ctx context.Context, wireID, method string) {
	if c == nil || wireID == "" || method == "" {
		return
	}
	call := taskCallFromContext(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || (call != nil && call.done) {
		return
	}
	if call != nil {
		if call.wireID != "" && call.wireID != wireID {
			if prev, ok := c.pending[call.wireID]; ok && prev.call == call {
				delete(c.pending, call.wireID)
			}
		}
		call.wireID = wireID
	}
	if c.pending == nil {
		c.pending = make(map[string]pendingTaskRequest)
	}
	c.pending[wireID] = pendingTaskRequest{method: method, call: call}
}

func (c *taskClient) popPendingLocked(wireID string) (pendingTaskRequest, bool) {
	req, ok := c.pending[wireID]
	if !ok {
		return pendingTaskRequest{}, false
	}
	delete(c.pending, wireID)
	if req.call != nil && req.call.wireID == wireID {
		req.call.wireID = ""
	}
	return req, true
}

func (c *taskClient) takePendingRequest(wireID string) (pendingTaskRequest, bool) {
	if c == nil || wireID == "" {
		return pendingTaskRequest{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.popPendingLocked(wireID)
}

func (c *taskClient) claimPendingRequest(wireID string) (pendingTaskRequest, bool) {
	if c == nil || wireID == "" {
		return pendingTaskRequest{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	req, ok := c.popPendingLocked(wireID)
	if ok && req.call != nil && req.method == "tools/call" {
		req.call.claimedID = wireID
		if req.call.claimDone == nil {
			req.call.claimDone = make(chan struct{})
		}
	}
	return req, ok
}

func (c *taskClient) finishClaim(call *activeTaskCall) {
	if c == nil || call == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if call.claimDone != nil {
		close(call.claimDone)
		call.claimDone = nil
	}
}

// reuseCallHandoff shares an already-claimed handoff outcome with a matching
// duplicate response for the same CallTool call without storing payload twice.
func (c *taskClient) reuseCallHandoff(ctx context.Context, call *activeTaskCall, wireID string, resp *jsonrpc.Response) (*jsonrpc.Response, bool, error) {
	if c == nil || call == nil || wireID == "" || !isCreateTaskResult(resp) {
		return nil, false, nil
	}
	wait, matched := func() (<-chan struct{}, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return call.claimDone, call.claimedID == wireID
	}()
	if !matched {
		return nil, false, nil
	}
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	token, rejected, done := func() (string, bool, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return call.token, call.rejectedErr != nil || c.closed, call.done
	}()
	if done {
		return nil, false, nil
	}
	if token != "" {
		return c.rewriteMetaResponse(resp, internalTaskTokenMeta, token)
	}
	if rejected {
		return c.rewriteMetaResponse(resp, internalTaskRejectedMeta, c.tokenPrefix+"-rejected")
	}
	return nil, false, nil
}

func (c *taskClient) cancelPendingRequest(wireID string) {
	if c == nil || wireID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if req, ok := c.popPendingLocked(wireID); ok && req.call != nil {
		c.finishCallLocked(req.call)
	}
}

func (c *taskClient) deleteCreatedLocked(token string) (*taskData, bool) {
	entry, ok := c.created[token]
	if !ok {
		return nil, false
	}
	delete(c.created, token)
	c.retainedBytes -= entry.bytes
	if entry.call != nil && entry.call.token == token {
		entry.call.token = ""
	}
	return entry.task, true
}

func (c *taskClient) ownsToken(token string) bool {
	return c != nil && c.tokenPrefix != "" && strings.HasPrefix(token, c.tokenPrefix+"-")
}

func (c *taskClient) ownsRejectionMarker(marker string) bool {
	return c != nil && c.tokenPrefix != "" && marker == c.tokenPrefix+"-rejected"
}

func (c *taskClient) takeCreatedTask(token string) (*taskData, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deleteCreatedLocked(token)
}

func (c *taskClient) pollDelay(task *taskData) time.Duration {
	if task != nil && task.PollIntervalMs != nil && *task.PollIntervalMs > 0 {
		if *task.PollIntervalMs > maxTaskDurationMs {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(*task.PollIntervalMs) * time.Millisecond
	}
	if c.defaultPollInterval > 0 {
		return c.defaultPollInterval
	}
	return defaultTaskPollInterval
}

func taskDeadline(task *taskData) (time.Time, bool) {
	if task == nil || task.TTLMs == nil || *task.TTLMs <= 0 || task.CreatedAt == "" {
		return time.Time{}, false
	}
	createdAt, err := time.Parse(time.RFC3339Nano, task.CreatedAt)
	if err != nil {
		return time.Time{}, false
	}
	ttlMs := *task.TTLMs
	return time.Unix(createdAt.Unix()+ttlMs/1000, int64(createdAt.Nanosecond())+(ttlMs%1000)*int64(time.Millisecond)).In(createdAt.Location()), true
}

func withTaskDeadline(ctx context.Context, task *taskData) (context.Context, context.CancelFunc, bool) {
	deadline, ok := taskDeadline(task)
	if !ok {
		return ctx, func() {}, false
	}
	if callerDeadline, hasCaller := ctx.Deadline(); hasCaller && !deadline.Before(callerDeadline) {
		return ctx, func() {}, false
	}
	ttlCtx, cancel := context.WithDeadline(ctx, deadline)
	return ttlCtx, cancel, true
}

func tasksSupported(initResult *gomcp.InitializeResult) bool {
	if initResult == nil || initResult.ProtocolVersion < tasksMinProtocolVersion {
		return false
	}
	if initResult.Capabilities == nil {
		return false
	}
	_, ok := initResult.Capabilities.Extensions[tasksExtension]
	return ok
}

func (c *taskClient) rewriteMetaResponse(resp *jsonrpc.Response, key, val string) (*jsonrpc.Response, bool, error) {
	rewritten, err := json.Marshal(struct {
		Meta map[string]any `json:"_meta"`
	}{
		Meta: map[string]any{key: val},
	})
	if err != nil {
		return nil, false, err
	}
	clone := *resp
	clone.Result = rewritten
	return &clone, true, nil
}

func (c *taskClient) markTaskSeen(call *activeTaskCall) (done, closed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if call != nil {
		if call.done {
			call.droppedOnDone = true
			return true, false
		}
		call.taskSeen = true
		if c.closed {
			call.rejectedErr = errTaskClientClosed
			return false, true
		}
	} else if c.closed {
		return false, true
	}
	return false, false
}

func (c *taskClient) storeOrRejectHandoff(call *activeTaskCall, task *taskData, payloadBytes, maxBytes int) (token string, dropped, rejected bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if call != nil && call.done {
		call.droppedOnDone = true
		return "", true, false
	}
	var rejErr error
	var rejectedTaskID string
	switch {
	case c.closed:
		rejErr = errTaskClientClosed
	case payloadBytes > maxBytes || c.retainedBytes+payloadBytes > maxBytes:
		rejErr = fmt.Errorf("%w: %d + %d bytes exceeds %d byte limit", errTaskHandoffLimitExceeded, c.retainedBytes, payloadBytes, maxBytes)
		rejectedTaskID = task.TaskID
	}
	if rejErr != nil {
		if call != nil {
			call.rejectedErr = rejErr
			if rejectedTaskID != "" && call.rejectedTaskID == "" {
				maxCancel := c.maxCancelIDBytes
				if maxCancel <= 0 {
					maxCancel = defaultMaxTaskCancelIDBytes
				}
				if idBytes := len(rejectedTaskID); idBytes <= maxCancel && c.retainedCancelBytes+idBytes <= maxCancel {
					call.rejectedTaskID = rejectedTaskID
					c.retainedCancelBytes += idBytes
				}
			}
		}
		return "", false, true
	}
	token = c.tokenPrefix + "-" + strconv.FormatUint(c.nextID.Add(1), 10)
	if c.created == nil {
		c.created = make(map[string]taskHandoffEntry)
	}
	c.created[token] = taskHandoffEntry{task: task, bytes: payloadBytes, call: call}
	c.retainedBytes += payloadBytes
	if call != nil {
		call.token = token
	}
	return token, false, false
}

func isCreateTaskResult(resp *jsonrpc.Response) bool {
	if resp == nil || resp.Error != nil || len(resp.Result) == 0 {
		return false
	}
	var envelope struct {
		ResultType string `json:"resultType"`
	}
	return json.Unmarshal(resp.Result, &envelope) == nil && envelope.ResultType == "task"
}

// inspectResponse checks whether resp carries a SEP-2663 CreateTaskResult
// (resultType == "task"). If so, it validates that the originating request was
// tools/call, enforces the aggregate handoff byte ceiling, stores the parsed
// task under a private token owned by call, and rewrites resp.Result to carry
// only internal metadata in _meta.
func (c *taskClient) inspectResponse(method string, call *activeTaskCall, resp *jsonrpc.Response) (*jsonrpc.Response, bool, error) {
	defer c.finishClaim(call)
	if !isCreateTaskResult(resp) {
		return resp, false, nil
	}
	if method != "tools/call" {
		return nil, false, fmt.Errorf("invalid MCP response: unexpected CreateTaskResult for method %q", method)
	}
	if done, closed := c.markTaskSeen(call); done {
		return resp, false, nil
	} else if closed {
		return c.rewriteMetaResponse(resp, internalTaskRejectedMeta, c.tokenPrefix+"-rejected")
	}

	payloadBytes := len(resp.Result)
	maxBytes := c.maxHandoffBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxTaskHandoffBytes
	}
	var task taskData
	if payloadBytes <= maxBytes {
		if err := json.Unmarshal(resp.Result, &task); err != nil {
			return nil, false, fmt.Errorf("decoding CreateTaskResult: %w", err)
		}
		if task.TaskID == "" {
			return nil, false, errors.New("invalid MCP CreateTaskResult: missing taskId")
		}
	}

	token, dropped, rejected := c.storeOrRejectHandoff(call, &task, payloadBytes, maxBytes)
	if dropped {
		return resp, false, nil
	}
	if rejected {
		return c.rewriteMetaResponse(resp, internalTaskRejectedMeta, c.tokenPrefix+"-rejected")
	}

	rewritten, changed, err := c.rewriteMetaResponse(resp, internalTaskTokenMeta, token)
	if err != nil {
		c.takeCreatedTask(token)
		return nil, false, err
	}
	return rewritten, changed, nil
}

func (c *taskClient) cancelBestEffort(ctx context.Context, s *gomcp.ClientSession, taskID string) {
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskCancelTimeout)
	defer cancel()
	if _, err := gomcp.CallCustomMethod[*taskCancelParams, *taskCancelResult](cancelCtx, s, "tasks/cancel", &taskCancelParams{TaskID: taskID}); err != nil {
		slog.DebugContext(cancelCtx, "Best-effort MCP tasks/cancel failed", "task_id", taskID, "error", c.safeError(err))
	}
}

func (c *taskClient) waitForTask(
	ctx context.Context,
	s *gomcp.ClientSession,
	initial *taskData,
	elicit func(context.Context, *gomcp.ElicitParams) (*gomcp.ElicitResult, error),
) (*gomcp.CallToolResult, error) {
	if !tasksSupported(s.InitializeResult()) {
		return nil, &taskExecutionError{err: errors.New("MCP server returned a task result without negotiating io.modelcontextprotocol/tasks")}
	}

	current := initial
	fromPoll := false
	answered := make(map[string]bool)

	for {
		skipSleep := false

		switch current.Status {
		case taskStatusCompleted:
			trimmed := bytes.TrimSpace(current.Result)
			if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
				var result gomcp.CallToolResult
				if err := json.Unmarshal(current.Result, &result); err != nil {
					return nil, &taskExecutionError{err: fmt.Errorf("decoding completed MCP task %q result: %w", current.TaskID, err)}
				}
				return &result, nil
			}
			if fromPoll {
				return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q completed without a result", current.TaskID)}
			}
			// CreateTaskResult carries Task metadata without DetailedTask payload;
			// poll tasks/get immediately to retrieve the final result.
			skipSleep = true

		case taskStatusFailed:
			if current.Error != nil {
				return nil, &taskExecutionError{err: c.safeError(current.Error)}
			}
			if fromPoll {
				if current.StatusMessage != "" {
					return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q failed: %s", current.TaskID, current.StatusMessage)}
				}
				return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q failed", current.TaskID)}
			}
			skipSleep = true

		case taskStatusCancelled:
			if current.Error != nil {
				return nil, &taskExecutionError{err: c.safeError(current.Error)}
			}
			if fromPoll {
				if current.StatusMessage != "" {
					return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q was cancelled: %s", current.TaskID, current.StatusMessage)}
				}
				return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q was cancelled", current.TaskID)}
			}
			skipSleep = true

		case taskStatusInputRequired:
			if !fromPoll && len(current.InputRequests) == 0 {
				skipSleep = true
			} else if len(current.InputRequests) > 0 {
				var pendingKeys []string
				for key := range current.InputRequests {
					if !answered[key] {
						pendingKeys = append(pendingKeys, key)
					}
				}
				if len(pendingKeys) > 0 {
					slices.Sort(pendingKeys)
					responses := make(gomcp.InputResponseMap, len(pendingKeys))
					opCtx, opCancel, hasTTL := withTaskDeadline(ctx, current)
					for _, key := range pendingKeys {
						ir := current.InputRequests[key]
						switch p := ir.(type) {
						case *gomcp.ElicitParams:
							resp, err := elicit(opCtx, p)
							if err != nil {
								expired := hasTTL && opCtx.Err() != nil
								opCancel()
								if ctx.Err() != nil {
									c.cancelBestEffort(ctx, s, current.TaskID)
									return nil, ctx.Err()
								}
								if expired {
									return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q expired after TTL", current.TaskID)}
								}
								c.cancelBestEffort(ctx, s, current.TaskID)
								return nil, &taskExecutionError{err: fmt.Errorf("fulfilling input request %q for MCP task %q: %w", key, current.TaskID, err)}
							}
							responses[key] = resp
						default:
							opCancel()
							c.cancelBestEffort(ctx, s, current.TaskID)
							return nil, &taskExecutionError{err: fmt.Errorf("unsupported input request type %T for MCP task %q", ir, current.TaskID)}
						}
					}
					_, updateErr := gomcp.CallCustomMethod[*taskUpdateParams, *taskUpdateResult](opCtx, s, "tasks/update", &taskUpdateParams{
						TaskID:         current.TaskID,
						InputResponses: responses,
					})
					updateExpired := hasTTL && opCtx.Err() != nil
					opCancel()
					if updateErr != nil {
						if ctx.Err() != nil {
							c.cancelBestEffort(ctx, s, current.TaskID)
							return nil, ctx.Err()
						}
						if updateExpired {
							return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q expired after TTL", current.TaskID)}
						}
						return nil, &taskExecutionError{err: c.safeError(updateErr)}
					}
					for _, key := range pendingKeys {
						answered[key] = true
					}
				}
			}

		case taskStatusWorking:
			// Continue polling.

		default:
			return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q returned unknown status %q", current.TaskID, current.Status)}
		}

		if deadline, ok := taskDeadline(current); ok && !time.Now().Before(deadline) {
			return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q expired after TTL", current.TaskID)}
		}

		if !skipSleep {
			delay := c.pollDelay(current)
			if deadline, ok := taskDeadline(current); ok {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q expired after TTL", current.TaskID)}
				}
				if remaining < delay {
					delay = remaining
				}
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				c.cancelBestEffort(ctx, s, current.TaskID)
				return nil, ctx.Err()
			case <-timer.C:
			}
		}

		if err := ctx.Err(); err != nil {
			c.cancelBestEffort(ctx, s, current.TaskID)
			return nil, err
		}
		if deadline, ok := taskDeadline(current); ok && !time.Now().Before(deadline) {
			return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q expired after TTL", current.TaskID)}
		}

		pollCtx, pollCancel, hasTTL := withTaskDeadline(ctx, current)
		next, err := gomcp.CallCustomMethod[*taskGetParams, *taskGetResult](pollCtx, s, "tasks/get", &taskGetParams{
			TaskID: current.TaskID,
		})
		pollExpired := hasTTL && pollCtx.Err() != nil
		pollCancel()
		if err != nil {
			if ctx.Err() != nil {
				c.cancelBestEffort(ctx, s, current.TaskID)
				return nil, ctx.Err()
			}
			if pollExpired {
				return nil, &taskExecutionError{err: fmt.Errorf("MCP task %q expired after TTL", current.TaskID)}
			}
			return nil, &taskExecutionError{err: c.safeError(err)}
		}
		current = &next.taskData
		if current.TaskID == "" {
			current.TaskID = initial.TaskID
		}
		fromPoll = true
	}
}

type taskTransport struct {
	gomcp.Transport

	tasks *taskClient
}

func (t *taskTransport) Connect(ctx context.Context) (gomcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &taskConnection{
		Connection: conn,
		tasks:      t.tasks,
	}, nil
}

type taskConnection struct {
	gomcp.Connection

	tasks *taskClient
}

func formatTypedJSONRPCID(v any) string {
	if id, ok := v.(string); ok {
		return "s:" + id
	}
	return "n:" + formatSubscriptionID(v)
}

func formatRawJSONID(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false
	}
	var id any
	if err := json.Unmarshal(raw, &id); err != nil || id == nil {
		return "", false
	}
	return formatTypedJSONRPCID(id), true
}

func (c *taskConnection) Write(ctx context.Context, msg jsonrpc.Message) error {
	var trackedKey string
	if req, ok := msg.(*jsonrpc.Request); ok {
		if req.IsCall() {
			trackedKey = formatTypedJSONRPCID(req.ID.Raw())
			c.tasks.trackPendingRequest(ctx, trackedKey, req.Method)
		} else if req.Method == "notifications/cancelled" && len(req.Params) > 0 {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(req.Params, &p) == nil {
				if cancelKey, ok := formatRawJSONID(p.RequestID); ok {
					c.tasks.cancelPendingRequest(cancelKey)
				}
			}
		}
	}
	err := c.Connection.Write(ctx, msg)
	if err != nil && trackedKey != "" {
		c.tasks.takePendingRequest(trackedKey)
	}
	return err
}

func (c *taskConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err != nil {
		return nil, err
	}
	resp, ok := msg.(*jsonrpc.Response)
	if !ok {
		return msg, nil
	}
	key := formatTypedJSONRPCID(resp.ID.Raw())
	pending, found := c.tasks.takePendingRequest(key)
	if !found {
		if !c.tasks.isClosed() {
			return resp, nil
		}
		// Reject late CreateTaskResult frames after close clears pending so the
		// SDK cannot decode them as an empty CallToolResult.
		pending = pendingTaskRequest{method: "tools/call"}
	}

	rewritten, _, err := c.tasks.inspectResponse(pending.method, pending.call, resp)
	if err != nil {
		return nil, err
	}
	return rewritten, nil
}

func (c *taskConnection) Close() error {
	c.tasks.close()
	return c.Connection.Close()
}

// SetExperimentalTasks configures SEP-2663 Tasks support before the toolset starts.
func (ts *Toolset) SetExperimentalTasks(enabled bool) {
	if client, ok := ts.mcpClient.(interface{ setExperimentalTasks(enabled bool) }); ok {
		client.setExperimentalTasks(enabled)
	}
}

func (c *sessionClient) setExperimentalTasks(enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.experimentalTasks = enabled
}

func (c *sessionClient) tasksEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.experimentalTasks
}
