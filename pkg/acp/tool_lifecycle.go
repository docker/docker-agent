package acp

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/coder/acp-go-sdk"

	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

const (
	maxToolCallOutputBytes      = 64 << 10
	maxRetainedToolPayloadBytes = 2 << 20
)

type toolCallKey struct {
	agent string
	id    string
}

type retainedToolResult struct {
	toolName string
	status   acp.ToolCallStatus
	response string
	diff     *fileChange
	omitted  bool
	bytes    int
}

type toolCallState struct {
	id                 acp.ToolCallId
	name               string
	status             acp.ToolCallStatus
	rejected           bool
	withholdLiveOutput bool
	droppedOutput      bool
	output             string
	result             *retainedToolResult
}

func (s *toolCallState) retainedBytes() int {
	if s == nil {
		return 0
	}
	total := len(s.output)
	if s.result != nil {
		total += s.result.bytes
	}
	return total
}

type terminalBinding struct {
	mu       sync.Mutex
	id       string
	released bool
}

func (b *terminalBinding) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = true
}

func (b *terminalBinding) sendRef(send func(terminalID string) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.released {
		return nil
	}
	return send(b.id)
}

func (b *terminalBinding) sendWithOptionalRef(send func(terminalID string) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.released {
		return send("")
	}
	return send(b.id)
}

type toolCallTracker struct {
	mu               sync.Mutex
	active           map[toolCallKey]*toolCallState
	pendingTerminals map[toolCallKey]*terminalBinding
	retainedBytes    int
	maxRetainedBytes int // defaults to maxRetainedToolPayloadBytes when <= 0
}

func (t *toolCallTracker) payloadBudget() int {
	if t.maxRetainedBytes > 0 {
		return t.maxRetainedBytes
	}
	return maxRetainedToolPayloadBytes
}

func (t *toolCallTracker) removeLocked(key toolCallKey) (*toolCallState, bool) {
	state, exists := t.active[key]
	delete(t.active, key)
	delete(t.pendingTerminals, key)
	if exists && state != nil {
		t.retainedBytes -= state.retainedBytes()
		state.droppedOutput = false
		state.output = ""
		state.result = nil
	}
	return state, exists
}

type terminalRefBinderKey struct{}

type terminalRefBinder struct {
	agent   *Agent
	session *Session
	tracker *toolCallTracker
}

func (b *terminalRefBinder) attach(ctx context.Context, agentName, callID, terminalID string) *terminalBinding {
	if b == nil || callID == "" || terminalID == "" {
		return nil
	}
	binding := &terminalBinding{id: terminalID}
	key := toolCallKey{agent: agentName, id: callID}
	b.tracker.mu.Lock()
	state := b.tracker.active[key]
	if state == nil || state.rejected || state.status != acp.ToolCallStatusInProgress {
		if state == nil || !state.rejected {
			if b.tracker.pendingTerminals == nil {
				b.tracker.pendingTerminals = make(map[toolCallKey]*terminalBinding)
			}
			b.tracker.pendingTerminals[key] = binding
		}
		b.tracker.mu.Unlock()
		return binding
	}
	id, name := state.id, state.name
	b.tracker.mu.Unlock()

	if err := binding.sendRef(func(tid string) error {
		update := acp.UpdateToolCall(
			id,
			withValidUpdateName(name),
			acp.WithUpdateStatus(acp.ToolCallStatusInProgress),
			acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolTerminalRef(tid)}),
		)
		return b.agent.sendUpdate(ctx, b.session.id, update)
	}); err != nil {
		slog.DebugContext(ctx, "Failed to attach terminal ref to tool call", "tool_call_id", id, "terminal_id", terminalID, "error", err)
	}
	return binding
}

func (b *terminalRefBinder) detach(agentName, callID string, binding *terminalBinding) {
	if b == nil || binding == nil {
		return
	}
	b.tracker.removePendingTerminal(toolCallKey{agent: agentName, id: callID}, binding)
	binding.release()
}

func (t *toolCallTracker) removePendingTerminal(key toolCallKey, binding *terminalBinding) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pendingTerminals[key] == binding {
		delete(t.pendingTerminals, key)
	}
}

func (t *toolCallTracker) report(ctx context.Context, a *Agent, s *Session, agentName string, call tools.ToolCall, definition tools.Tool, status acp.ToolCallStatus) (*toolCallState, error) {
	if call.ID == "" {
		return nil, errors.New("tool call ID is required")
	}
	key := toolCallKey{agent: agentName, id: call.ID}
	t.mu.Lock()
	state, exists := t.active[key]
	if exists && state.rejected && status == acp.ToolCallStatusInProgress {
		t.mu.Unlock()
		// Out-of-band rejections can synthesize a start without executing anything.
		return state, nil
	}
	if !exists {
		toolName := call.Function.Name
		if toolName == "" {
			toolName = definition.Name
		}
		state = &toolCallState{
			id:                 acp.ToolCallId(uuid.NewV4().String()),
			name:               call.Function.Name,
			withholdLiveOutput: shouldWithholdLiveOutput(s, agentName, toolName),
		}
	}
	var binding *terminalBinding
	if status == acp.ToolCallStatusInProgress {
		binding = t.pendingTerminals[key]
		delete(t.pendingTerminals, key)
	}
	t.mu.Unlock()

	call.ID = string(state.id)
	workingDir, _ := s.workspaceSnapshot()
	sendInitial := func(terminalID string) error {
		var update acp.SessionUpdate
		if exists {
			fields := buildToolCallUpdate(call, definition, status, workingDir)
			opts := []acp.ToolCallUpdateOpt{
				acp.WithUpdateStatus(status),
			}
			if name, ok := fields.Name.Value(); ok {
				opts = append(opts, acp.WithUpdateName(name))
			}
			if title, ok := fields.Title.Value(); ok {
				opts = append(opts, acp.WithUpdateTitle(title))
			}
			if kind, ok := fields.Kind.Value(); ok {
				opts = append(opts, acp.WithUpdateKind(kind))
			}
			if raw, ok := fields.RawInput.Value(); ok {
				opts = append(opts, acp.WithUpdateRawInput(raw))
			}
			if locs, ok := fields.Locations.Value(); ok && len(locs) > 0 {
				opts = append(opts, acp.WithUpdateLocations(locs))
			}
			if terminalID != "" {
				opts = append(opts, acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolTerminalRef(terminalID)}))
			}
			update = acp.UpdateToolCall(state.id, opts...)
		} else {
			update = buildToolCallStart(call, definition, workingDir)
			update.ToolCall.Status = status
			if terminalID != "" {
				update.ToolCall.Content = []acp.ToolCallContent{acp.ToolTerminalRef(terminalID)}
			}
		}
		return a.sendUpdate(ctx, s.id, update)
	}
	if binding != nil {
		if err := binding.sendWithOptionalRef(sendInitial); err != nil {
			return nil, err
		}
	} else if err := sendInitial(""); err != nil {
		return nil, err
	}

	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[toolCallKey]*toolCallState)
	}
	if prev := t.active[key]; prev != nil && prev != state {
		t.retainedBytes -= prev.retainedBytes()
		prev.droppedOutput = false
		prev.output = ""
		prev.result = nil
	}
	state.status = status
	t.active[key] = state
	var lateBinding *terminalBinding
	if status == acp.ToolCallStatusInProgress {
		lateBinding = t.pendingTerminals[key]
		delete(t.pendingTerminals, key)
	}
	t.mu.Unlock()

	if lateBinding != nil {
		if err := lateBinding.sendRef(func(tid string) error {
			refUpdate := acp.UpdateToolCall(
				state.id,
				withValidUpdateName(state.name),
				acp.WithUpdateStatus(acp.ToolCallStatusInProgress),
				acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolTerminalRef(tid)}),
			)
			return a.sendUpdate(ctx, s.id, refUpdate)
		}); err != nil {
			slog.DebugContext(ctx, "Failed to attach terminal ref to tool call", "tool_call_id", state.id, "terminal_id", lateBinding.id, "error", err)
		}
	}
	return state, nil
}

func (t *toolCallTracker) setRejected(agentName, callID string, rejected bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if state := t.active[toolCallKey{agent: agentName, id: callID}]; state != nil {
		state.rejected = rejected
	}
}

func (t *toolCallTracker) output(ctx context.Context, a *Agent, s *Session, event *runtime.ToolCallOutputEvent) error {
	if event.ToolCallID == "" || event.Output == "" {
		return nil
	}
	key := toolCallKey{agent: event.AgentName, id: event.ToolCallID}
	t.mu.Lock()
	state := t.active[key]
	if state == nil || state.rejected || state.withholdLiveOutput || state.status != acp.ToolCallStatusInProgress || state.result != nil {
		t.mu.Unlock()
		return nil
	}
	base := state.output
	chunk := event.Output
	if state.droppedOutput {
		chunk = trimLeadingUTF8Continuation(chunk)
		if chunk == "" {
			t.mu.Unlock()
			return nil
		}
		base = trimIncompleteUTF8Tail(state.output)
	}
	available := max(t.payloadBudget()-t.retainedBytes, 0)
	// Reject without allocating when the bounded candidate cannot fit.
	if len(chunk) >= maxToolCallOutputBytes {
		candLen := len(chunk) - trimUTF8HeadStart(chunk, maxToolCallOutputBytes)
		if candLen-len(state.output) > available {
			state.droppedOutput = true
			t.mu.Unlock()
			return nil
		}
	} else if len(base)+len(chunk) <= maxToolCallOutputBytes && len(base)+len(chunk)-len(state.output) > available {
		state.droppedOutput = true
		t.mu.Unlock()
		return nil
	}
	candidate := appendBoundedOutput(base, chunk, maxToolCallOutputBytes)
	delta := len(candidate) - len(state.output)
	if delta > available {
		state.droppedOutput = true
		t.mu.Unlock()
		return nil
	}
	prevSent := trimIncompleteUTF8Tail(state.output)
	state.output = candidate
	state.droppedOutput = false
	t.retainedBytes += delta
	output := trimIncompleteUTF8Tail(candidate)
	if output == "" || output == prevSent {
		t.mu.Unlock()
		return nil
	}
	id, name := state.id, state.name
	t.mu.Unlock()

	update := acp.UpdateToolCall(
		id,
		withValidUpdateName(name),
		acp.WithUpdateStatus(acp.ToolCallStatusInProgress),
		acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(output))}),
	)
	return a.sendUpdate(ctx, s.id, update)
}

func (t *toolCallTracker) complete(ctx context.Context, a *Agent, s *Session, event *runtime.ToolCallResponseEvent) error {
	if event.ToolCallID == "" {
		return errors.New("tool call ID is required")
	}
	key := toolCallKey{agent: event.AgentName, id: event.ToolCallID}
	t.mu.Lock()
	// Never retry a terminal write: a writer error can mean partial delivery.
	state, exists := t.removeLocked(key)
	t.mu.Unlock()

	if !exists {
		state = &toolCallState{id: acp.ToolCallId(uuid.NewV4().String()), name: event.ToolDefinition.Name}
	}
	mappedEvent := *event
	mappedEvent.ToolCallID = string(state.id)
	if state.name != "" {
		mappedEvent.ToolDefinition.Name = state.name
	}
	update := buildToolCallComplete(&mappedEvent)
	if !exists {
		fields := update.ToolCallUpdate
		title := event.ToolDefinition.Annotations.Title
		if title == "" {
			title = event.ToolDefinition.Name
		}
		if title == "" {
			title = "Tool call"
		}
		opts := []acp.ToolCallStartOpt{
			withValidStartName(state.name),
			acp.WithStartKind(determineToolKind(event.ToolDefinition.Name, event.ToolDefinition)),
		}
		if status, ok := fields.Status.Value(); ok {
			opts = append(opts, acp.WithStartStatus(status))
		}
		if content, ok := fields.Content.Value(); ok {
			opts = append(opts, acp.WithStartContent(content))
		}
		if rawOutput, ok := fields.RawOutput.Value(); ok {
			opts = append(opts, acp.WithStartRawOutput(rawOutput))
		}
		update = acp.StartToolCall(state.id, title, opts...)
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return a.sendUpdate(sendCtx, s.id, update)
}

func (t *toolCallTracker) retainResult(event runtime.Event) {
	response, ok := event.(*runtime.ToolCallResponseEvent)
	if !ok || response == nil || response.ToolCallID == "" {
		return
	}
	key := toolCallKey{agent: response.AgentName, id: response.ToolCallID}

	t.mu.Lock()
	defer t.mu.Unlock()

	state := t.active[key]
	if state == nil {
		return
	}

	status := acp.ToolCallStatusCompleted
	if response.Result != nil && response.Result.IsError {
		status = acp.ToolCallStatusFailed
	}
	diff := retainedDiff(status, response.Result)
	toolName := ""
	if state.name == "" {
		toolName = response.ToolDefinition.Name
	}

	oldBytes := state.retainedBytes()
	available := t.payloadBudget() - (t.retainedBytes - oldBytes)

	var diffPathLen, diffOldLen, diffNewLen int
	if diff != nil {
		diffPathLen = len(diff.path)
		diffNewLen = len(diff.newText)
		if diff.oldText != nil {
			diffOldLen = len(*diff.oldText)
		}
	}

	if totalBytes, fits := fitsBudget(available, len(response.Response), diffPathLen, diffOldLen, diffNewLen, len(toolName)); fits {
		retained := &retainedToolResult{
			toolName: strings.Clone(toolName),
			status:   status,
			response: strings.Clone(response.Response),
			diff:     cloneFileChange(diff),
			bytes:    totalBytes,
		}
		state.droppedOutput = false
		state.output = ""
		state.result = retained
		t.retainedBytes = t.retainedBytes - oldBytes + totalBytes
		return
	}

	// Preserve any previously admitted result if a replacement does not fit.
	if state.result != nil {
		return
	}

	// Retain a bounded status-only result so cancellation reports the true
	// execution outcome rather than an unknown interruption.
	statusOnly := &retainedToolResult{
		status:  status,
		omitted: true,
	}
	if toolName != "" && len(toolName) <= available {
		statusOnly.toolName = strings.Clone(toolName)
		statusOnly.bytes = len(statusOnly.toolName)
	}
	state.droppedOutput = false
	state.output = ""
	state.result = statusOnly
	t.retainedBytes = t.retainedBytes - oldBytes + statusOnly.bytes
}

func (t *toolCallTracker) interrupt(ctx context.Context, a *Agent, s *Session) error {
	type pendingInterrupt struct {
		key    toolCallKey
		id     acp.ToolCallId
		name   string
		result *retainedToolResult
	}
	t.mu.Lock()
	items := make([]pendingInterrupt, 0, len(t.active))
	for key, state := range t.active {
		items = append(items, pendingInterrupt{
			key:    key,
			id:     state.id,
			name:   state.name,
			result: state.result,
		})
	}
	t.pendingTerminals = nil
	t.mu.Unlock()

	for _, item := range items {
		if item.result != nil {
			t.mu.Lock()
			t.removeLocked(item.key)
			t.mu.Unlock()

			toolName := cmp.Or(item.name, item.result.toolName)
			var update acp.SessionUpdate
			if item.result.omitted {
				update = acp.UpdateToolCall(
					item.id,
					withValidUpdateName(toolName),
					acp.WithUpdateStatus(item.result.status),
				)
			} else {
				update = buildToolCallComplete(&runtime.ToolCallResponseEvent{
					ToolCallID:     string(item.id),
					ToolDefinition: tools.Tool{Name: toolName},
					Response:       item.result.response,
					Result: &tools.ToolCallResult{
						IsError: item.result.status == acp.ToolCallStatusFailed,
						Meta:    item.result.diff,
					},
				})
			}
			sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			err := a.sendUpdate(sendCtx, s.id, update)
			cancel()
			if err != nil {
				return err
			}
			continue
		}
		update := acp.UpdateToolCall(item.id,
			withValidUpdateName(item.name),
			acp.WithUpdateStatus(acp.ToolCallStatusFailed),
			acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("Tool call interrupted before a result was available; side effects may have occurred."))}),
		)
		if err := a.sendUpdate(ctx, s.id, update); err != nil {
			return err
		}
		t.mu.Lock()
		t.removeLocked(item.key)
		t.mu.Unlock()
	}
	return nil
}

func fitsBudget(available int, sizes ...int) (int, bool) {
	if available < 0 {
		return 0, false
	}
	total := 0
	for _, size := range sizes {
		if size < 0 || size > available-total {
			return 0, false
		}
		total += size
	}
	return total, true
}

func retainedDiff(status acp.ToolCallStatus, result *tools.ToolCallResult) *fileChange {
	if status != acp.ToolCallStatusCompleted || result == nil {
		return nil
	}
	change, ok := result.Meta.(*fileChange)
	if !ok || change == nil || !filepath.IsAbs(change.path) {
		return nil
	}
	return change
}

func cloneFileChange(change *fileChange) *fileChange {
	if change == nil {
		return nil
	}
	cloned := &fileChange{
		path:    strings.Clone(change.path),
		newText: strings.Clone(change.newText),
	}
	if change.oldText != nil {
		oldText := strings.Clone(*change.oldText)
		cloned.oldText = &oldText
	}
	return cloned
}

func appendBoundedOutput(existing, chunk string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if chunk == "" {
		return trimUTF8Head(existing, limit)
	}
	if len(chunk) >= limit {
		return trimUTF8Head(chunk, limit)
	}
	if existing == "" {
		return strings.Clone(chunk)
	}
	combined := existing + chunk
	if len(combined) <= limit {
		return combined
	}
	return trimUTF8Head(combined, limit)
}

func trimUTF8HeadStart(s string, limit int) int {
	if limit <= 0 {
		return len(s)
	}
	if len(s) <= limit {
		return 0
	}
	start := len(s) - limit
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return start
}

func trimUTF8Head(s string, limit int) string {
	start := trimUTF8HeadStart(s, limit)
	if start >= len(s) {
		return ""
	}
	return strings.Clone(s[start:])
}

func trimLeadingUTF8Continuation(s string) string {
	start := 0
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// trimIncompleteUTF8Tail holds back an incomplete trailing UTF-8 sequence
// until the remaining bytes arrive so JSON encoding does not emit U+FFFD.
func trimIncompleteUTF8Tail(s string) string {
	for i := len(s) - 1; i >= 0 && len(s)-i < utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			if !utf8.FullRuneInString(s[i:]) {
				return s[:i]
			}
			return s
		}
	}
	return s
}

func shouldWithholdLiveOutput(s *Session, agentName, toolName string) bool {
	if s == nil || s.team == nil || agentName == "" || toolName == "" {
		return false
	}
	ag, err := s.team.Agent(agentName)
	if err != nil || ag == nil {
		return false
	}
	effective := builtins.ApplyAgentDefaults(ag.Hooks().Clone(), builtins.AgentDefaults{
		RedactSecrets: ag.RedactSecrets(),
	})
	if effective == nil {
		return false
	}
	for _, mc := range effective.ToolResponseTransform {
		if !hookMatcherMatches(mc.Matcher, toolName) {
			continue
		}
		for _, h := range mc.Hooks {
			if !isStreamSafeResponseTransform(h) {
				return true
			}
		}
	}
	return false
}

func isStreamSafeResponseTransform(h hooks.Hook) bool {
	return h.Type == hooks.HookTypeBuiltin && h.Command == builtins.LimitLargeToolResults
}

func hookMatcherMatches(pattern, toolName string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	re, err := regexp.Compile("^(?:" + pattern + ")$")
	if err != nil {
		return false
	}
	return re.MatchString(toolName)
}
