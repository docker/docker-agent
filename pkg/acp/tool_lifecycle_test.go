package acp

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"
	"unsafe"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/docker/portcullis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/hooks"
	"github.com/docker/docker-agent/pkg/hooks/builtins"
	"github.com/docker/docker-agent/pkg/internal/portcullistest"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

func toolUpdates(updates []acpsdk.SessionUpdate) []acpsdk.SessionUpdate {
	var result []acpsdk.SessionUpdate
	for _, update := range updates {
		if update.ToolCall != nil || update.ToolCallUpdate != nil {
			result = append(result, update)
		}
	}
	return result
}

func TestToolLifecyclePendingRunningCompletion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		wd := t.TempDir()
		call := tools.ToolCall{ID: "runtime-id", Function: tools.FunctionCall{Name: "edit_file", Arguments: `{"file":"before.txt"}`}}
		changed := call
		changed.Function.Arguments = `{"file":"after.txt"}`
		tool := tools.Tool{Name: "edit_file", Annotations: tools.ToolAnnotations{Title: "Edit", DestructiveHint: new(true)}}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCallConfirmation(call, tool, "root", nil),
			runtime.ToolCall(changed, tool, "root"),
			runtime.ToolCallResponse(call.ID, tool, tools.ResultSuccess("done"), "done", "root"),
		}}
		f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any { return permissionSelected("allow") })
		f.sess.workingDir = wd
		require.NoError(t, f.runAgent(t.Context(), f.sess))
		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 3)
		pending, running, finished := updates[0].ToolCall, updates[1].ToolCallUpdate, updates[2].ToolCallUpdate
		require.NotNil(t, pending)
		require.NotNil(t, running)
		require.NotNil(t, finished)
		assert.Equal(t, acpsdk.ToolCallStatusPending, pending.Status)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, *running.Status.Ptr())
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *finished.Status.Ptr())
		assert.Equal(t, pending.ToolCallId, running.ToolCallId)
		assert.Equal(t, pending.ToolCallId, finished.ToolCallId)
		req := f.peer.recordedRequests()[0]
		assert.Equal(t, pending.ToolCallId, req.ToolCall.ToolCallId)
		assert.Equal(t, acpsdk.ToolKindEdit, pending.Kind)
		assert.Equal(t, pending.Kind, *req.ToolCall.Kind.Ptr())
		assert.Equal(t, pending.Kind, *running.Kind.Ptr())
		assert.JSONEq(t, `{"file":"before.txt"}`, string(pending.RawInput))
		reqRawIn, ok := req.ToolCall.RawInput.Value()
		require.True(t, ok)
		assert.JSONEq(t, string(pending.RawInput), string(reqRawIn))
		runningRawIn, ok := running.RawInput.Value()
		require.True(t, ok)
		assert.JSONEq(t, `{"file":"after.txt"}`, string(runningRawIn))
		runningLocs, ok := running.Locations.Value()
		require.True(t, ok)
		assert.Equal(t, filepath.Join(wd, "after.txt"), runningLocs[0].Path)
	})
}

func TestToolLifecycleSuppressesRejectedSyntheticStart(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"reject", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				call := tools.ToolCall{ID: "nested", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"never execute"}`}}
				tool := tools.Tool{Name: "shell"}
				rt := &fakeRuntime{events: []runtime.Event{
					runtime.ToolCallConfirmation(call, tool, "root", nil),
					runtime.ToolCall(call, tool, "root"),
					runtime.ToolCallResponse(call.ID, tool, tools.ResultError("rejected"), "rejected", "root"),
				}}
				f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any {
					if outcome == "cancelled" {
						return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
					}
					return permissionSelected("reject")
				})
				require.NoError(t, f.runAgent(t.Context(), f.sess))
				updates := toolUpdates(f.sessionUpdates(t))
				require.Len(t, updates, 2)
				assert.Equal(t, acpsdk.ToolCallStatusPending, updates[0].ToolCall.Status)
				assert.Equal(t, acpsdk.ToolCallStatusFailed, *updates[1].ToolCallUpdate.Status.Ptr())
				assert.Equal(t, updates[0].ToolCall.ToolCallId, updates[1].ToolCallUpdate.ToolCallId)
				assert.Equal(t, []runtime.ResumeRequest{{Type: runtime.ResumeTypeReject}}, rt.resumeRequests())
			})
		})
	}
}

func TestToolLifecycleScopesAndReusesRuntimeIDs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		call := tools.ToolCall{ID: "same", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		tool := tools.Tool{Name: "shell"}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCall(call, tool, "root"), runtime.ToolCall(call, tool, "worker"),
			runtime.ToolCallResponse("same", tool, tools.ResultSuccess("worker"), "worker", "worker"),
			runtime.ToolCallResponse("same", tool, tools.ResultSuccess("root"), "root", "root"),
			runtime.ToolCall(call, tool, "root"), runtime.ToolCallResponse("same", tool, tools.ResultSuccess("reused"), "reused", "root"),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})
		require.NoError(t, f.runAgent(t.Context(), f.sess))
		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 6)
		root, worker, reused := updates[0].ToolCall.ToolCallId, updates[1].ToolCall.ToolCallId, updates[4].ToolCall.ToolCallId
		assert.NotEqual(t, root, worker)
		assert.NotEqual(t, root, reused)
		assert.NotEqual(t, worker, reused)
		assert.Equal(t, worker, updates[2].ToolCallUpdate.ToolCallId)
		assert.Equal(t, root, updates[3].ToolCallUpdate.ToolCallId)
		assert.Equal(t, reused, updates[5].ToolCallUpdate.ToolCallId)
		require.NoError(t, f.runAgent(t.Context(), f.sess))
		all := toolUpdates(f.sessionUpdates(t))
		assert.NotEqual(t, root, all[6].ToolCall.ToolCallId)
	})
}

func TestToolLifecycleRuntimeRejectAndPolicyDeny(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"allow", "reject", "policy deny", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var executed bool
				tool := tools.Tool{Name: "change", Parameters: map[string]any{"type": "object"}, Handler: func(context.Context, tools.ToolCall, tools.Runtime) (*tools.ToolCallResult, error) {
					executed = true
					return tools.ResultSuccess("changed"), nil
				}}
				prov := &elicitationTestProvider{approvalTestProvider: approvalTestProvider{mockProvider: mockProvider{id: modelsdev.NewID("test", "lifecycle")}, toolNames: []string{"change"}}}
				root := agent.New("root", "test", agent.WithModel(prov))
				if mode != "unavailable" {
					agent.WithTools(tool)(root)
				}
				rt, err := runtime.New(t.Context(), team.New(team.WithAgents(root)), runtime.WithSessionCompaction(false), runtime.WithModelStore(testEmptyModelsStore))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, rt.Close()) })
				f := newRunAgentFixtureWithPermissions(t, &fakeRuntime{}, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any { synctest.Wait(); return permissionSelected(mode) })
				f.sess.rt = rt
				f.sess.sess.SetSafetyPolicy(session.SafetyPolicyStrict)
				if mode == "policy deny" {
					f.sess.sess.Permissions = &session.PermissionsConfig{Deny: []string{"change"}}
				}
				f.agent.sessions[testSessionID] = f.sess
				response, err := f.agent.Prompt(t.Context(), promptRequest("do work"))
				require.NoError(t, err)
				assert.Equal(t, acpsdk.StopReasonEndTurn, response.StopReason)
				assert.Equal(t, "Done", f.sess.sess.GetLastAssistantMessageContent())
				assert.Equal(t, mode == "allow", executed)
				updates := toolUpdates(f.sessionUpdates(t))
				switch mode {
				case "allow":
					require.Len(t, updates, 3)
					assert.Equal(t, acpsdk.ToolCallStatusInProgress, *updates[1].ToolCallUpdate.Status.Ptr())
					assert.Equal(t, acpsdk.ToolCallStatusCompleted, *updates[2].ToolCallUpdate.Status.Ptr())
				case "reject":
					require.Len(t, updates, 2)
					assert.Equal(t, acpsdk.ToolCallStatusFailed, *updates[1].ToolCallUpdate.Status.Ptr())
				default:
					require.Len(t, updates, 1)
					assert.Equal(t, acpsdk.ToolCallStatusFailed, updates[0].ToolCall.Status)
					assert.Nil(t, updates[0].ToolCall.RawInput)
				}
			})
		})
	}
}

type lateToolResultRuntime struct {
	fakeRuntime

	started     chan struct{}
	resultReady chan struct{}
	resultSent  chan struct{}
	finish      chan struct{}
}

func (r *lateToolResultRuntime) RunStream(ctx context.Context, _ *session.Session) <-chan runtime.Event {
	events := make(chan runtime.Event)
	go func() {
		defer close(events)
		call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		events <- runtime.ToolCall(call, tools.Tool{Name: "shell"}, "root")
		close(r.started)
		<-r.resultReady
		events <- runtime.ToolCallResponse("call", tools.Tool{Name: "shell"}, tools.ResultSuccess("actual result"), "actual result", "root")
		close(r.resultSent)
		<-r.finish
	}()
	return events
}

func TestCanceledPromptPreservesLateToolResultAfterSlowDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rt := &lateToolResultRuntime{started: make(chan struct{}), resultReady: make(chan struct{}), resultSent: make(chan struct{}), finish: make(chan struct{})}
		a, _, peer := newPromptTestAgent(t, rt)
		done := promptAsync(a, t.Context(), promptRequest("work"))
		<-rt.started
		synctest.Wait()
		require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: testSessionID}))
		close(rt.resultReady)
		<-rt.resultSent
		// Runtime teardown may outlive the final-notification attempt budget.
		time.Sleep(3 * time.Second) //nolint:forbidigo // fake time advances a deliberately slow teardown
		close(rt.finish)
		result := <-done
		require.NoError(t, result.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, result.response.StopReason)
		out := peer.out.(*captureWriter)
		assert.Contains(t, strings.Join(out.lines(), "\n"), `"status":"completed"`)
		assert.Contains(t, strings.Join(out.lines(), "\n"), "actual result")
		assert.NotContains(t, strings.Join(out.lines(), "\n"), "interrupted")
	})
}

func TestToolCompletionSurvivesCancellationBeforeSend(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
		var tracker toolCallTracker
		call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		_, err := tracker.report(t.Context(), f.agent, f.sess, "root", call, tools.Tool{Name: "shell"}, acpsdk.ToolCallStatusInProgress)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err = tracker.complete(ctx, f.agent, f.sess, runtime.ToolCallResponse("call", tools.Tool{Name: "shell"}, tools.ResultSuccess("actual result"), "actual result", "root").(*runtime.ToolCallResponseEvent))
		require.NoError(t, err)
		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 2)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *updates[1].ToolCallUpdate.Status.Ptr())
		assert.Empty(t, tracker.active)
	})
}

func TestToolCompletionWriteFailureIsNotRetried(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		out := &captureWriter{failOn: func(n int) error {
			if n == 2 {
				return io.ErrClosedPipe
			}
			return nil
		}}
		f := newRunAgentFixture(t, &fakeRuntime{}, out)
		var tracker toolCallTracker
		call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		_, err := tracker.report(t.Context(), f.agent, f.sess, "root", call, tools.Tool{Name: "shell"}, acpsdk.ToolCallStatusInProgress)
		require.NoError(t, err)
		err = tracker.complete(t.Context(), f.agent, f.sess, runtime.ToolCallResponse("call", tools.Tool{Name: "shell"}, tools.ResultSuccess("done"), "done", "root").(*runtime.ToolCallResponseEvent))
		require.Error(t, err)
		require.NoError(t, tracker.interrupt(t.Context(), f.agent, f.sess))
		assert.Equal(t, 2, out.writes)
	})
}

type interruptedToolRuntime struct {
	fakeRuntime

	started chan struct{}
	release chan struct{}
	fail    bool
}

func (r *interruptedToolRuntime) RunStream(ctx context.Context, _ *session.Session) <-chan runtime.Event {
	events := make(chan runtime.Event)
	go func() {
		defer close(events)
		call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		events <- runtime.ToolCall(call, tools.Tool{Name: "shell"}, "root")
		close(r.started)
		if r.fail {
			events <- &runtime.ToolCallResponseEvent{}
		}
		<-ctx.Done()
		<-r.release
	}()
	return events
}

func TestInterruptedToolWithoutResultClosesAfterDrain(t *testing.T) {
	t.Parallel()
	for _, failure := range []bool{false, true} {
		name := "cancellation"
		if failure {
			name = "handler error"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &interruptedToolRuntime{started: make(chan struct{}), release: make(chan struct{}), fail: failure}
				a, _, peer := newPromptTestAgent(t, rt)
				done := promptAsync(a, t.Context(), promptRequest("work"))
				<-rt.started
				synctest.Wait()
				if !failure {
					require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: testSessionID}))
				}
				synctest.Wait()
				select {
				case <-done:
					t.Fatal("prompt returned before runtime teardown")
				default:
				}
				out := peer.out.(*captureWriter)
				assert.NotContains(t, strings.Join(out.lines(), "\n"), `"status":"failed"`)
				close(rt.release)
				result := <-done
				if failure {
					require.EqualError(t, result.err, "tool call ID is required")
				} else {
					require.NoError(t, result.err)
					assert.Equal(t, acpsdk.StopReasonCancelled, result.response.StopReason)
				}
				f := &runAgentFixture{out: out}
				updates := toolUpdates(f.sessionUpdates(t))
				require.Len(t, updates, 2)
				assert.Equal(t, acpsdk.ToolCallStatusInProgress, updates[0].ToolCall.Status)
				assert.Equal(t, updates[0].ToolCall.ToolCallId, updates[1].ToolCallUpdate.ToolCallId)
				assert.Equal(t, acpsdk.ToolCallStatusFailed, *updates[1].ToolCallUpdate.Status.Ptr())
				c1, _ := updates[1].ToolCallUpdate.Content.Value()
				assert.Contains(t, c1[0].Content.Content.Text.Text, "side effects may have occurred")
			})
		})
	}
}

func TestToolLifecycleDoesNotExposePartialArgumentsOrOutput(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: "shell", Arguments: `{"secret":"partial`}}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.PartialToolCall(call, tools.Tool{Name: "shell"}, "root"),
			runtime.ToolCallOutput(call.ID, tools.Tool{Name: "shell"}, "unbuffered-secret", "root"),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})
		require.NoError(t, f.runAgent(t.Context(), f.sess))
		assert.Empty(t, toolUpdates(f.sessionUpdates(t)))
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "secret")
	})

	synctest.Test(t, func(t *testing.T) {
		call := tools.ToolCall{ID: "rejected-call", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"echo nope"}`}}
		tool := tools.Tool{Name: "shell"}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCallConfirmation(call, tool, "root", nil),
			runtime.ToolCallOutput(call.ID, tool, "pending-secret", "root"),
			runtime.ToolCall(call, tool, "root"),
			runtime.ToolCallOutput(call.ID, tool, "rejected-secret", "root"),
			runtime.ToolCallResponse(call.ID, tool, tools.ResultError("rejected"), "rejected", "root"),
		}}
		f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(acpsdk.RequestPermissionRequest) any {
			return permissionSelected("reject")
		})
		require.NoError(t, f.runAgent(t.Context(), f.sess))
		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 2)
		assert.Equal(t, acpsdk.ToolCallStatusPending, updates[0].ToolCall.Status)
		assert.Equal(t, acpsdk.ToolCallStatusFailed, *updates[1].ToolCallUpdate.Status.Ptr())
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "secret")
	})
}

func TestToolLifecycleStreamsLiveOutputAndReplacesOnCompletion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rootCall := tools.ToolCall{ID: "same", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"echo hi"}`}}
		workerCall := tools.ToolCall{ID: "same", Function: tools.FunctionCall{Name: "edit_file", Arguments: `{"path":"a.txt"}`}}
		shellTool := tools.Tool{Name: "shell"}
		editTool := tools.Tool{Name: "edit_file"}
		diffPath := filepath.Join(t.TempDir(), "a.txt")
		diffResult := &tools.ToolCallResult{
			Output: "raw edit output",
			Meta:   &fileChange{path: diffPath, oldText: new("old"), newText: "new"},
		}
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCall(rootCall, shellTool, "root"),
			runtime.ToolCall(workerCall, editTool, "worker"),
			runtime.ToolCallOutput("same", shellTool, "", "root"),
			runtime.ToolCallOutput("same", shellTool, "line 1\n", "root"),
			runtime.ToolCallOutput("same", editTool, "editing...", "worker"),
			runtime.ToolCallOutput("same", shellTool, "line 2\n", "root"),
			runtime.ToolCallResponse("same", shellTool, tools.ResultSuccess("raw final"), "authoritative final", "root"),
			runtime.ToolCallResponse("same", editTool, diffResult, "edit complete", "worker"),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})
		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := toolUpdates(f.sessionUpdates(t))
		// 2 starts + 3 non-empty live outputs + 2 completions = 7
		require.Len(t, updates, 7)

		rootID := updates[0].ToolCall.ToolCallId
		workerID := updates[1].ToolCall.ToolCallId
		assert.NotEqual(t, rootID, workerID)

		// Live chunk 1 for root
		u2 := updates[2].ToolCallUpdate
		require.NotNil(t, u2)
		assert.Equal(t, rootID, u2.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, *u2.Status.Ptr())
		assert.Equal(t, "shell", *u2.Name.Ptr())
		u2Content, _ := u2.Content.Value()
		require.Len(t, u2Content, 1)
		assert.Equal(t, "line 1\n", u2Content[0].Content.Content.Text.Text)

		// Live chunk 1 for worker (isolated from root despite same runtime ID)
		u3 := updates[3].ToolCallUpdate
		require.NotNil(t, u3)
		assert.Equal(t, workerID, u3.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, *u3.Status.Ptr())
		assert.Equal(t, "edit_file", *u3.Name.Ptr())
		u3Content, _ := u3.Content.Value()
		require.Len(t, u3Content, 1)
		assert.Equal(t, "editing...", u3Content[0].Content.Content.Text.Text)

		// Live chunk 2 for root (accumulated)
		u4 := updates[4].ToolCallUpdate
		require.NotNil(t, u4)
		assert.Equal(t, rootID, u4.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, *u4.Status.Ptr())
		assert.Equal(t, "shell", *u4.Name.Ptr())
		u4Content, _ := u4.Content.Value()
		require.Len(t, u4Content, 1)
		assert.Equal(t, "line 1\nline 2\n", u4Content[0].Content.Content.Text.Text)

		// Completion for root replaces streamed output with authoritative response
		u5 := updates[5].ToolCallUpdate
		require.NotNil(t, u5)
		assert.Equal(t, rootID, u5.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *u5.Status.Ptr())
		u5Content, _ := u5.Content.Value()
		require.Len(t, u5Content, 1)
		assert.Equal(t, "authoritative final", u5Content[0].Content.Content.Text.Text)
		u5RawOut, ok := u5.RawOutput.Value()
		require.True(t, ok)
		assert.JSONEq(t, `{"content":"authoritative final"}`, string(u5RawOut))

		// Completion for worker replaces streamed output and preserves diff
		u6 := updates[6].ToolCallUpdate
		require.NotNil(t, u6)
		assert.Equal(t, workerID, u6.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *u6.Status.Ptr())
		u6Content, _ := u6.Content.Value()
		require.Len(t, u6Content, 2)
		assert.Equal(t, "edit complete", u6Content[0].Content.Content.Text.Text)
		require.NotNil(t, u6Content[1].Diff)
		assert.Equal(t, diffPath, u6Content[1].Diff.Path)
	})
}

func TestToolLifecycleBoundsLiveOutputUTF8Safe(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		call := tools.ToolCall{ID: "big", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		tool := tools.Tool{Name: "shell"}
		// Cut inside a 2-byte UTF-8 rune ('é') across chunks and inside a 4-byte rune ('😀') in a single chunk.
		firstChunk := strings.Repeat("é", maxToolCallOutputBytes/2)
		secondChunk := "TAIL1"
		oversizedChunk := strings.Repeat("😀", maxToolCallOutputBytes/4+100) + "TAIL2"
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCall(call, tool, "root"),
			runtime.ToolCallOutput("big", tool, firstChunk, "root"),
			runtime.ToolCallOutput("big", tool, secondChunk, "root"),
			runtime.ToolCallOutput("big", tool, oversizedChunk, "root"),
			runtime.ToolCallResponse("big", tool, tools.ResultSuccess("done"), "done", "root"),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})
		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 5)

		expectedCrossChunk := strings.Repeat("é", maxToolCallOutputBytes/2-3) + "TAIL1"
		expectedOversized := strings.Repeat("😀", maxToolCallOutputBytes/4-2) + "TAIL2"

		u2c, _ := updates[2].ToolCallUpdate.Content.Value()
		crossChunkText := u2c[0].Content.Content.Text.Text
		assert.True(t, utf8.ValidString(crossChunkText))
		assert.Equal(t, expectedCrossChunk, crossChunkText)

		u3c, _ := updates[3].ToolCallUpdate.Content.Value()
		oversizedText := u3c[0].Content.Content.Text.Text
		assert.True(t, utf8.ValidString(oversizedText))
		assert.Equal(t, expectedOversized, oversizedText)

		u4c, _ := updates[4].ToolCallUpdate.Content.Value()
		assert.Equal(t, "done", u4c[0].Content.Content.Text.Text)
	})
}

func TestToolLifecycleRepeatedStartUpdatesExistingCall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		tool := tools.Tool{Name: "shell"}
		start := runtime.ToolCall(call, tool, "root")
		response := runtime.ToolCallResponse("call", tool, tools.ResultSuccess("private result"), "transformed result", "root")
		rt := &fakeRuntime{events: []runtime.Event{start, start, response}}
		f := newRunAgentFixture(t, rt, &captureWriter{})
		require.NoError(t, f.runAgent(t.Context(), f.sess))
		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 3)
		assert.Equal(t, updates[0].ToolCall.ToolCallId, updates[1].ToolCallUpdate.ToolCallId)
		assert.Equal(t, updates[0].ToolCall.ToolCallId, updates[2].ToolCallUpdate.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, *updates[1].ToolCallUpdate.Status.Ptr())
		rawOut, ok := updates[2].ToolCallUpdate.RawOutput.Value()
		require.True(t, ok)
		assert.JSONEq(t, `{"content":"transformed result"}`, string(rawOut))
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "private result")
		assert.Equal(t, "call", start.(*runtime.ToolCallEvent).ToolCall.ID)
		assert.Equal(t, "call", response.(*runtime.ToolCallResponseEvent).ToolCallID)
	})
}

func TestToolLifecycleStreamsLiveOutputBeforeToolFinishes(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		emitted := make(chan struct{})
		release := make(chan struct{})
		tool := tools.Tool{
			Name:       "stream_tool",
			Parameters: map[string]any{"type": "object"},
			Handler: func(ctx context.Context, _ tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
				rt.EmitOutput(ctx, "step 1\n")
				close(emitted)
				<-release
				rt.EmitOutput(ctx, "step 2\n")
				return tools.ResultSuccess("final result\n"), nil
			},
		}
		prov := &outcomeSequenceProvider{mockProvider: mockProvider{id: modelsdev.NewID("test", "live-default")}, streams: []chat.MessageStream{
			usageStream(&tools.ToolCall{ID: "call-live", Type: "function", Function: tools.FunctionCall{Name: "stream_tool", Arguments: `{}`}}, 1, 1),
			usageStream(nil, 1, 1),
		}}
		root := agent.New("root", "test", agent.WithModel(prov), agent.WithRedactSecrets(false), agent.WithTools(tool))
		tm := team.New(team.WithAgents(root))
		rt, err := runtime.New(t.Context(), tm, runtime.WithSessionCompaction(false), runtime.WithModelStore(testEmptyModelsStore))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
		f.sess.rt = rt
		f.sess.team = tm
		f.sess.sess.SetToolsApproved(true)

		done := make(chan error, 1)
		go func() {
			done <- f.runAgent(t.Context(), f.sess)
		}()

		<-emitted
		synctest.Wait()

		// Live output must reach the client while the tool is still running.
		mid := toolUpdates(f.sessionUpdates(t))
		require.Len(t, mid, 2)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, mid[0].ToolCall.Status)
		require.NotNil(t, mid[1].ToolCallUpdate)
		assert.Equal(t, mid[0].ToolCall.ToolCallId, mid[1].ToolCallUpdate.ToolCallId)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, *mid[1].ToolCallUpdate.Status.Ptr())
		midContent, _ := mid[1].ToolCallUpdate.Content.Value()
		require.Len(t, midContent, 1)
		assert.Equal(t, "step 1\n", midContent[0].Content.Content.Text.Text)

		close(release)
		require.NoError(t, <-done)

		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 4)
		u2c, _ := updates[2].ToolCallUpdate.Content.Value()
		assert.Equal(t, "step 1\nstep 2\n", u2c[0].Content.Content.Text.Text)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *updates[3].ToolCallUpdate.Status.Ptr())
		u3c, _ := updates[3].ToolCallUpdate.Content.Value()
		assert.Equal(t, "final result\n", u3c[0].Content.Content.Text.Text)
	})
}

func TestToolLifecycleHoldsIncompleteUTF8RuneAcrossChunks(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		call := tools.ToolCall{ID: "utf8", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		tool := tools.Tool{Name: "shell"}
		emoji := "😀" // 4-byte UTF-8: F0 9F 98 80
		rt := &fakeRuntime{events: []runtime.Event{
			runtime.ToolCall(call, tool, "root"),
			// Leading incomplete rune alone: held until completed.
			runtime.ToolCallOutput("utf8", tool, emoji[:1], "root"),
			// Completes first rune and ends mid-second rune: emits first rune + prefix only.
			runtime.ToolCallOutput("utf8", tool, emoji[1:]+" hi "+emoji[:2], "root"),
			// Still incomplete: emits no redundant update.
			runtime.ToolCallOutput("utf8", tool, emoji[2:3], "root"),
			// Completes second rune.
			runtime.ToolCallOutput("utf8", tool, emoji[3:]+"!", "root"),
			runtime.ToolCallResponse("utf8", tool, tools.ResultSuccess("done"), "done", "root"),
		}}
		f := newRunAgentFixture(t, rt, &captureWriter{})
		require.NoError(t, f.runAgent(t.Context(), f.sess))

		updates := toolUpdates(f.sessionUpdates(t))
		// 1 start + 2 complete live updates + 1 completion = 4
		require.Len(t, updates, 4)
		c1, _ := updates[1].ToolCallUpdate.Content.Value()
		c2, _ := updates[2].ToolCallUpdate.Content.Value()
		c3, _ := updates[3].ToolCallUpdate.Content.Value()
		assert.Equal(t, "😀 hi ", c1[0].Content.Content.Text.Text)
		assert.Equal(t, "😀 hi 😀!", c2[0].Content.Content.Text.Text)
		assert.Equal(t, "done", c3[0].Content.Content.Text.Text)
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "\ufffd")
	})
}

func TestToolLifecycleWithholdsLiveOutputForTransformJSON(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		emitted := make(chan struct{})
		release := make(chan struct{})
		tool := tools.Tool{
			Name:       "fetch_json",
			Parameters: map[string]any{"type": "object"},
			Handler: func(ctx context.Context, _ tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
				rt.EmitOutput(ctx, `{"secret":"drop-me",`)
				close(emitted)
				<-release
				rt.EmitOutput(ctx, `"name":"keep-me"}`)
				return tools.ResultSuccess(`{"secret":"drop-me","name":"keep-me"}`), nil
			},
		}
		prov := &outcomeSequenceProvider{mockProvider: mockProvider{id: modelsdev.NewID("test", "transform-json")}, streams: []chat.MessageStream{
			usageStream(&tools.ToolCall{ID: "call-json", Type: "function", Function: tools.FunctionCall{Name: "fetch_json", Arguments: `{}`}}, 1, 1),
			usageStream(nil, 1, 1),
		}}
		root := agent.New("root", "test",
			agent.WithModel(prov),
			agent.WithTools(tool),
			agent.WithHooks(&latest.HooksConfig{
				ToolResponseTransform: []latest.HookMatcherConfig{{
					Matcher: "fetch_json",
					Hooks: []latest.HookDefinition{{
						Type:    hooks.HookTypeBuiltin,
						Command: builtins.TransformJSON,
						Args:    []string{"name"},
					}},
				}},
			}),
		)
		tm := team.New(team.WithAgents(root))
		rt, err := runtime.New(t.Context(), tm, runtime.WithSessionCompaction(false), runtime.WithModelStore(testEmptyModelsStore))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, rt.Close()) })

		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
		f.sess.rt = rt
		f.sess.team = tm
		f.sess.sess.SetToolsApproved(true)

		done := make(chan error, 1)
		go func() {
			done <- f.runAgent(t.Context(), f.sess)
		}()

		<-emitted
		synctest.Wait()

		// Intermediate notifications must not leak unfiltered JSON fragments.
		mid := toolUpdates(f.sessionUpdates(t))
		require.Len(t, mid, 1)
		assert.Equal(t, acpsdk.ToolCallStatusInProgress, mid[0].ToolCall.Status)
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "drop-me")

		close(release)
		require.NoError(t, <-done)

		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, 2)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *updates[1].ToolCallUpdate.Status.Ptr())
		c1, _ := updates[1].ToolCallUpdate.Content.Value()
		assert.JSONEq(t, `{"name":"keep-me"}`, c1[0].Content.Content.Text.Text)
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "drop-me")
	})
}

func TestToolLifecycleWithholdsLiveOutputWhenRedactSecretsApplies(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		agentOpts func(prov *outcomeSequenceProvider, tool tools.Tool) []agent.Opt
	}{
		{
			name: "default redaction flag",
			agentOpts: func(prov *outcomeSequenceProvider, tool tools.Tool) []agent.Opt {
				return []agent.Opt{
					agent.WithModel(prov),
					agent.WithRedactSecrets(true),
					agent.WithTools(tool),
				}
			},
		},
		{
			name: "explicit redact_secrets hook",
			agentOpts: func(prov *outcomeSequenceProvider, tool tools.Tool) []agent.Opt {
				return []agent.Opt{
					agent.WithModel(prov),
					agent.WithRedactSecrets(false),
					agent.WithTools(tool),
					agent.WithHooks(&latest.HooksConfig{
						ToolResponseTransform: []latest.HookMatcherConfig{{
							Matcher: "stream_secret",
							Hooks: []latest.HookDefinition{{
								Type:    hooks.HookTypeBuiltin,
								Command: builtins.RedactSecrets,
							}},
						}},
					}),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				secret := portcullistest.FakeGitHubPAT("cxLeRrvbJfmYdUtr70xnNE3Q7Gvli4")
				splitAt := len(secret) / 2
				// Synthetic 16-digit Luhn-valid test card split across a newline.
				cardPart1 := "411111111111\n"
				cardPart2 := "1111\n"
				fullOutput := "token=" + secret + "\ncard=" + cardPart1 + cardPart2

				part1Sent := make(chan struct{})
				allowPart2 := make(chan struct{})

				tool := tools.Tool{
					Name:       "stream_secret",
					Parameters: map[string]any{"type": "object"},
					Handler: func(ctx context.Context, _ tools.ToolCall, rt tools.Runtime) (*tools.ToolCallResult, error) {
						rt.EmitOutput(ctx, "token="+secret[:splitAt]+"\ncard="+cardPart1)
						close(part1Sent)
						<-allowPart2
						rt.EmitOutput(ctx, secret[splitAt:]+"\n"+cardPart2)
						return tools.ResultSuccess(fullOutput), nil
					},
				}
				prov := &outcomeSequenceProvider{mockProvider: mockProvider{id: modelsdev.NewID("test", "redact-split")}, streams: []chat.MessageStream{
					usageStream(&tools.ToolCall{ID: "call-secret", Type: "function", Function: tools.FunctionCall{Name: "stream_secret", Arguments: `{}`}}, 1, 1),
					usageStream(nil, 1, 1),
				}}
				root := agent.New("root", "test", tc.agentOpts(prov, tool)...)
				tm := team.New(team.WithAgents(root))
				rt, err := runtime.New(t.Context(), tm, runtime.WithSessionCompaction(false), runtime.WithModelStore(testEmptyModelsStore))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, rt.Close()) })

				f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
				f.sess.rt = rt
				f.sess.team = tm
				f.sess.sess.SetToolsApproved(true)

				done := make(chan error, 1)
				go func() {
					done <- f.runAgent(t.Context(), f.sess)
				}()

				<-part1Sent
				synctest.Wait()

				// Before the next chunk arrives, no live text is published and no fragment appears on the wire.
				mid := toolUpdates(f.sessionUpdates(t))
				require.Len(t, mid, 1)
				assert.Equal(t, acpsdk.ToolCallStatusInProgress, mid[0].ToolCall.Status)
				wireMid := strings.Join(f.out.lines(), "\n")
				assert.NotContains(t, wireMid, secret[:splitAt])
				assert.NotContains(t, wireMid, strings.TrimSpace(cardPart1))

				close(allowPart2)
				require.NoError(t, <-done)

				updates := toolUpdates(f.sessionUpdates(t))
				require.Len(t, updates, 2)
				assert.Equal(t, acpsdk.ToolCallStatusCompleted, *updates[1].ToolCallUpdate.Status.Ptr())
				c1, _ := updates[1].ToolCallUpdate.Content.Value()
				assert.Equal(t, portcullis.Redact(fullOutput), c1[0].Content.Content.Text.Text)
				wireAll := strings.Join(f.out.lines(), "\n")
				assert.NotContains(t, wireAll, secret[:splitAt])
				assert.NotContains(t, wireAll, secret[splitAt:])
				assert.NotContains(t, wireAll, strings.TrimSpace(cardPart1))
			})
		})
	}
}

func TestTrimUTF8HeadClonesBackingAllocation(t *testing.T) {
	t.Parallel()

	oversized := strings.Repeat("a", maxToolCallOutputBytes*2) + "TAIL"
	trimmed := trimUTF8Head(oversized, maxToolCallOutputBytes)
	assert.Len(t, trimmed, maxToolCallOutputBytes)
	assert.True(t, strings.HasSuffix(trimmed, "TAIL"))

	// Cloned tail must not point into oversized's backing array.
	assertDoesNotAlias(t, oversized, trimmed)
}

func assertDoesNotAlias(t *testing.T, backing, value string) {
	t.Helper()
	if value == "" || backing == "" {
		return
	}
	origStart := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	origEnd := origStart + uintptr(len(backing))
	valPtr := uintptr(unsafe.Pointer(unsafe.StringData(value)))
	assert.False(t, valPtr >= origStart && valPtr < origEnd, "retained string must not alias caller backing allocation")
}

func TestToolCallTrackerAggregateOutputSaturation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
		tracker := toolCallTracker{maxRetainedBytes: 2 * maxToolCallOutputBytes}
		tool := tools.Tool{Name: "shell"}

		for _, id := range []string{"call-1", "call-2", "call-3"} {
			call := tools.ToolCall{ID: id, Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
			_, err := tracker.report(t.Context(), f.agent, f.sess, "root", call, tool, acpsdk.ToolCallStatusInProgress)
			require.NoError(t, err)
		}

		chunk1 := strings.Repeat("a", maxToolCallOutputBytes)
		chunk2 := strings.Repeat("b", maxToolCallOutputBytes)
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-1", tool, chunk1, "root").(*runtime.ToolCallOutputEvent)))
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-2", tool, chunk2, "root").(*runtime.ToolCallOutputEvent)))
		assert.Equal(t, 2*maxToolCallOutputBytes, tracker.retainedBytes)

		beforeRejected := len(toolUpdates(f.sessionUpdates(t)))

		// Third concurrent call cannot fit and must be rejected without emitting or mutating prior state.
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-3", tool, "overflow", "root").(*runtime.ToolCallOutputEvent)))
		assert.Equal(t, 2*maxToolCallOutputBytes, tracker.retainedBytes)
		assert.Empty(t, tracker.active[toolCallKey{agent: "root", id: "call-3"}].output)
		assert.Equal(t, chunk1, tracker.active[toolCallKey{agent: "root", id: "call-1"}].output)
		assert.Equal(t, chunk2, tracker.active[toolCallKey{agent: "root", id: "call-2"}].output)
		assert.Len(t, toolUpdates(f.sessionUpdates(t)), beforeRejected)

		// An already-full per-call tail can still roll (delta <= 0) while aggregate budget is saturated.
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-1", tool, "TAIL", "root").(*runtime.ToolCallOutputEvent)))
		assert.Equal(t, 2*maxToolCallOutputBytes, tracker.retainedBytes)
		assert.True(t, strings.HasSuffix(tracker.active[toolCallKey{agent: "root", id: "call-1"}].output, "TAIL"))
		updates := toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, beforeRejected+1)
		c, _ := updates[len(updates)-1].ToolCallUpdate.Content.Value()
		assert.True(t, strings.HasSuffix(c[0].Content.Content.Text.Text, "TAIL"))
	})
}

func TestToolCallTrackerRejectionPreservesPriorStateAndNormalCompletion(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
		tracker := toolCallTracker{maxRetainedBytes: 32}
		tool := tools.Tool{Name: "shell"}
		eacute := "é" // C3 A9
		cent := "¢"   // C2 A2

		for _, id := range []string{"call-a", "call-b"} {
			call := tools.ToolCall{ID: id, Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
			_, err := tracker.report(t.Context(), f.agent, f.sess, "root", call, tool, acpsdk.ToolCallStatusInProgress)
			require.NoError(t, err)
		}

		// Admit prefix + incomplete UTF-8 lead byte C3 on call-a (7 bytes total).
		initialA := "hello " + eacute[:1]
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-a", tool, initialA, "root").(*runtime.ToolCallOutputEvent)))
		assert.Equal(t, len(initialA), tracker.retainedBytes)

		// Fill remaining 25 bytes on call-b.
		fillB := strings.Repeat("x", 25)
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-b", tool, fillB, "root").(*runtime.ToolCallOutputEvent)))
		assert.Equal(t, 32, tracker.retainedBytes)

		// Attempting to append to call-a while saturated must leave call-a's prior state untouched.
		before := len(toolUpdates(f.sessionUpdates(t)))
		rejectedChunk := eacute[1:] + " skipped " + cent[:1]
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-a", tool, rejectedChunk, "root").(*runtime.ToolCallOutputEvent)))
		assert.Equal(t, initialA, tracker.active[toolCallKey{agent: "root", id: "call-a"}].output)
		assert.Equal(t, 32, tracker.retainedBytes)
		assert.Len(t, toolUpdates(f.sessionUpdates(t)), before)

		// Normal terminal delivery on call-b succeeds despite live-output saturation and reclaims its bytes.
		largeFinal := strings.Repeat("Z", 128)
		require.NoError(t, tracker.complete(t.Context(), f.agent, f.sess, runtime.ToolCallResponse("call-b", tool, tools.ResultSuccess(largeFinal), largeFinal, "root").(*runtime.ToolCallResponseEvent)))
		assert.Equal(t, len(initialA), tracker.retainedBytes)

		updates := toolUpdates(f.sessionUpdates(t))
		last := updates[len(updates)-1].ToolCallUpdate
		require.NotNil(t, last)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *last.Status.Ptr())
		c, _ := last.Content.Value()
		assert.Equal(t, largeFinal, c[0].Content.Content.Text.Text)

		// Resuming output on call-a after a dropped chunk must reset UTF-8 carry and skip orphaned continuation bytes
		// rather than splicing C3 + A2 into U+00E2 ('â').
		beforeResume := len(updates)
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-a", tool, cent[1:], "root").(*runtime.ToolCallOutputEvent)))
		assert.Len(t, toolUpdates(f.sessionUpdates(t)), beforeResume)

		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-a", tool, cent[1:]+"world", "root").(*runtime.ToolCallOutputEvent)))
		updates = toolUpdates(f.sessionUpdates(t))
		require.Len(t, updates, beforeResume+1)
		resumedContent, _ := updates[len(updates)-1].ToolCallUpdate.Content.Value()
		assert.Equal(t, "hello world", resumedContent[0].Content.Content.Text.Text)
		assert.NotContains(t, resumedContent[0].Content.Content.Text.Text, "â")
		assert.Equal(t, "hello world", tracker.active[toolCallKey{agent: "root", id: "call-a"}].output)
		assert.Equal(t, len("hello world"), tracker.retainedBytes)

		require.NoError(t, tracker.complete(t.Context(), f.agent, f.sess, runtime.ToolCallResponse("call-a", tool, tools.ResultSuccess("done"), "done", "root").(*runtime.ToolCallResponseEvent)))
		assert.Equal(t, 0, tracker.retainedBytes)
	})
}

func TestToolCallTrackerReclaimAndReuse(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"complete", "interrupt"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
				tracker := toolCallTracker{maxRetainedBytes: 20}
				tool := tools.Tool{Name: "shell"}

				for _, id := range []string{"call-1", "call-2"} {
					call := tools.ToolCall{ID: id, Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
					_, err := tracker.report(t.Context(), f.agent, f.sess, "root", call, tool, acpsdk.ToolCallStatusInProgress)
					require.NoError(t, err)
				}

				require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-1", tool, strings.Repeat("a", 20), "root").(*runtime.ToolCallOutputEvent)))
				assert.Equal(t, 20, tracker.retainedBytes)

				// Saturated: call-2 is rejected.
				require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-2", tool, "hello", "root").(*runtime.ToolCallOutputEvent)))
				assert.Empty(t, tracker.active[toolCallKey{agent: "root", id: "call-2"}].output)

				switch mode {
				case "complete":
					require.NoError(t, tracker.complete(t.Context(), f.agent, f.sess, runtime.ToolCallResponse("call-1", tool, tools.ResultSuccess("ok"), "ok", "root").(*runtime.ToolCallResponseEvent)))
					assert.Equal(t, 0, tracker.retainedBytes)
					// call-2 can now reuse the reclaimed capacity.
					require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-2", tool, "reused", "root").(*runtime.ToolCallOutputEvent)))
					assert.Equal(t, "reused", tracker.active[toolCallKey{agent: "root", id: "call-2"}].output)
					assert.Equal(t, len("reused"), tracker.retainedBytes)
					require.NoError(t, tracker.complete(t.Context(), f.agent, f.sess, runtime.ToolCallResponse("call-2", tool, tools.ResultSuccess("done"), "done", "root").(*runtime.ToolCallResponseEvent)))
					assert.Equal(t, 0, tracker.retainedBytes)
				case "interrupt":
					require.NoError(t, tracker.interrupt(t.Context(), f.agent, f.sess))
					assert.Equal(t, 0, tracker.retainedBytes)
					assert.Empty(t, tracker.active)
					// A subsequent call can use the reclaimed capacity.
					call3 := tools.ToolCall{ID: "call-3", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
					_, err := tracker.report(t.Context(), f.agent, f.sess, "root", call3, tool, acpsdk.ToolCallStatusInProgress)
					require.NoError(t, err)
					require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-3", tool, "fresh", "root").(*runtime.ToolCallOutputEvent)))
					assert.Equal(t, "fresh", tracker.active[toolCallKey{agent: "root", id: "call-3"}].output)
					assert.Equal(t, len("fresh"), tracker.retainedBytes)
				}
			})
		})
	}
}

func TestToolCallTrackerOwnedBackingStorage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
		var tracker toolCallTracker
		tool := tools.Tool{Name: "edit_file"}

		call1 := tools.ToolCall{ID: "c1", Function: tools.FunctionCall{Name: "edit_file", Arguments: "{}"}}
		_, err := tracker.report(t.Context(), f.agent, f.sess, "root", call1, tool, acpsdk.ToolCallStatusInProgress)
		require.NoError(t, err)

		// Subslice of a large backing string for initial output.
		largeBacking := strings.Repeat("X", 256*1024) + "small-tail"
		subChunk := largeBacking[len(largeBacking)-len("small-tail"):]
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("c1", tool, subChunk, "root").(*runtime.ToolCallOutputEvent)))
		retainedOut := tracker.active[toolCallKey{agent: "root", id: "c1"}].output
		assert.Equal(t, "small-tail", retainedOut)
		assertDoesNotAlias(t, largeBacking, retainedOut)

		// Subslice of exact maxToolCallOutputBytes length.
		exactBacking := strings.Repeat("Y", maxToolCallOutputBytes*2)
		exactSub := exactBacking[:maxToolCallOutputBytes]
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("c1", tool, exactSub, "root").(*runtime.ToolCallOutputEvent)))
		retainedExact := tracker.active[toolCallKey{agent: "root", id: "c1"}].output
		assert.Len(t, retainedExact, maxToolCallOutputBytes)
		assertDoesNotAlias(t, exactBacking, retainedExact)

		// Subslice backing strings on retained cancellation result and fileChange diff.
		respBacking := strings.Repeat("R", 128*1024) + "ok"
		diffPath := filepath.Join(t.TempDir(), "file.txt")
		oldBacking := strings.Repeat("O", 64*1024) + "old"
		oldSub := oldBacking[len(oldBacking)-3:]
		newBacking := strings.Repeat("N", 64*1024) + "new"
		newSub := newBacking[len(newBacking)-3:]
		res := &tools.ToolCallResult{
			Output: strings.Repeat("U", 1024*1024),
			Meta:   &fileChange{path: diffPath, oldText: &oldSub, newText: newSub},
		}
		tracker.retainResult(runtime.ToolCallResponse("c1", tool, res, respBacking[len(respBacking)-2:], "root"))

		retained := tracker.active[toolCallKey{agent: "root", id: "c1"}].result
		require.NotNil(t, retained)
		assert.False(t, retained.omitted)
		assert.Equal(t, "ok", retained.response)
		assertDoesNotAlias(t, respBacking, retained.response)
		require.NotNil(t, retained.diff)
		require.NotNil(t, retained.diff.oldText)
		assert.Equal(t, "old", *retained.diff.oldText)
		assert.Equal(t, "new", retained.diff.newText)
		assertDoesNotAlias(t, oldBacking, *retained.diff.oldText)
		assertDoesNotAlias(t, newBacking, retained.diff.newText)
	})
}

func TestToolCallTrackerRetainResultRespectsBudgetAndPreservesSiblingState(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newRunAgentFixture(t, &fakeRuntime{}, &captureWriter{})
		diffPath := filepath.Join(t.TempDir(), "a.txt")
		tracker := toolCallTracker{maxRetainedBytes: 256}
		editTool := tools.Tool{Name: "edit_file"}
		shellTool := tools.Tool{Name: "shell"}

		_, err := tracker.report(t.Context(), f.agent, f.sess, "root", tools.ToolCall{ID: "call-a", Function: tools.FunctionCall{Name: "edit_file", Arguments: "{}"}}, editTool, acpsdk.ToolCallStatusInProgress)
		require.NoError(t, err)
		_, err = tracker.report(t.Context(), f.agent, f.sess, "root", tools.ToolCall{ID: "call-b", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}, shellTool, acpsdk.ToolCallStatusInProgress)
		require.NoError(t, err)

		// Admit live output on call-b so we also verify superseding live output is reclaimed.
		require.NoError(t, tracker.output(t.Context(), f.agent, f.sess, runtime.ToolCallOutput("call-b", shellTool, "live-tail", "root").(*runtime.ToolCallOutputEvent)))

		// call-a fits with diff while dropping large raw Result.Output and attachments.
		oldVal := "old"
		resA := &tools.ToolCallResult{
			Output: strings.Repeat("raw-unredacted", 1000),
			Images: []tools.ImageContent{{Data: strings.Repeat("I", 1024), MimeType: "image/png"}},
			Meta:   &fileChange{path: diffPath, oldText: &oldVal, newText: "new"},
		}
		tracker.retainResult(runtime.ToolCallResponse("call-a", editTool, resA, "edited", "root"))

		retainedA := tracker.active[toolCallKey{agent: "root", id: "call-a"}].result
		require.NotNil(t, retainedA)
		assert.False(t, retainedA.omitted)
		bytesAfterA := retainedA.bytes
		assert.Equal(t, bytesAfterA+len("live-tail"), tracker.retainedBytes)

		// call-b receives an oversized failed result: must not disturb call-a, reclaims live-tail, and retains status-only.
		oversizedResp := strings.Repeat("E", 512)
		tracker.retainResult(runtime.ToolCallResponse("call-b", shellTool, tools.ResultError(oversizedResp), oversizedResp, "root"))

		assert.Same(t, retainedA, tracker.active[toolCallKey{agent: "root", id: "call-a"}].result)
		retainedB := tracker.active[toolCallKey{agent: "root", id: "call-b"}].result
		require.NotNil(t, retainedB)
		assert.True(t, retainedB.omitted)
		assert.Equal(t, acpsdk.ToolCallStatusFailed, retainedB.status)
		assert.Empty(t, tracker.active[toolCallKey{agent: "root", id: "call-b"}].output)
		assert.Equal(t, bytesAfterA, tracker.retainedBytes)

		require.NoError(t, tracker.interrupt(t.Context(), f.agent, f.sess))
		assert.Equal(t, 0, tracker.retainedBytes)
		assert.Empty(t, tracker.active)

		updates := toolUpdates(f.sessionUpdates(t))
		var completedA, failedB *acpsdk.SessionToolCallUpdate
		idA := updates[0].ToolCall.ToolCallId
		idB := updates[1].ToolCall.ToolCallId
		for _, u := range updates[2:] {
			if u.ToolCallUpdate == nil {
				continue
			}
			switch u.ToolCallUpdate.ToolCallId {
			case idA:
				completedA = u.ToolCallUpdate
			case idB:
				if status, ok := u.ToolCallUpdate.Status.Value(); ok && status == acpsdk.ToolCallStatusFailed {
					failedB = u.ToolCallUpdate
				}
			}
		}

		require.NotNil(t, completedA)
		assert.Equal(t, acpsdk.ToolCallStatusCompleted, *completedA.Status.Ptr())
		cA, ok := completedA.Content.Value()
		require.True(t, ok)
		require.Len(t, cA, 2)
		assert.Equal(t, "edited", cA[0].Content.Content.Text.Text)
		require.NotNil(t, cA[1].Diff)
		assert.Equal(t, diffPath, cA[1].Diff.Path)
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "raw-unredacted")

		require.NotNil(t, failedB)
		assert.Equal(t, acpsdk.ToolCallStatusFailed, *failedB.Status.Ptr())
		_, hasContent := failedB.Content.Value()
		assert.False(t, hasContent)
		_, hasRawOut := failedB.RawOutput.Value()
		assert.False(t, hasRawOut)
		assert.NotContains(t, strings.Join(f.out.lines(), "\n"), "interrupted before a result was available")
	})
}

type oversizedLateResultRuntime struct {
	fakeRuntime

	started     chan struct{}
	resultReady chan struct{}
	resultSent  chan struct{}
	finish      chan struct{}
	isError     bool
}

func (r *oversizedLateResultRuntime) RunStream(context.Context, *session.Session) <-chan runtime.Event {
	events := make(chan runtime.Event)
	go func() {
		defer close(events)
		call := tools.ToolCall{ID: "call", Function: tools.FunctionCall{Name: "shell", Arguments: "{}"}}
		events <- runtime.ToolCall(call, tools.Tool{Name: "shell"}, "root")
		close(r.started)
		<-r.resultReady
		oversized := strings.Repeat("x", maxRetainedToolPayloadBytes+1024)
		res := &tools.ToolCallResult{
			Output:  oversized,
			IsError: r.isError,
			Images:  []tools.ImageContent{{Data: strings.Repeat("A", 1024), MimeType: "image/png"}},
		}
		events <- runtime.ToolCallResponse("call", tools.Tool{Name: "shell"}, res, oversized, "root")
		close(r.resultSent)
		<-r.finish
	}()
	return events
}

func TestCanceledPromptDrainsOversizedResultAsStatusOnly(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		isError        bool
		expectedStatus acpsdk.ToolCallStatus
	}{
		{name: "completed", isError: false, expectedStatus: acpsdk.ToolCallStatusCompleted},
		{name: "failed", isError: true, expectedStatus: acpsdk.ToolCallStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rt := &oversizedLateResultRuntime{
					started:     make(chan struct{}),
					resultReady: make(chan struct{}),
					resultSent:  make(chan struct{}),
					finish:      make(chan struct{}),
					isError:     tc.isError,
				}
				a, _, peer := newPromptTestAgent(t, rt)
				done := promptAsync(a, t.Context(), promptRequest("work"))
				<-rt.started
				synctest.Wait()
				require.NoError(t, a.Cancel(t.Context(), acpsdk.CancelNotification{SessionId: testSessionID}))
				close(rt.resultReady)
				<-rt.resultSent
				close(rt.finish)
				result := <-done
				require.NoError(t, result.err)
				assert.Equal(t, acpsdk.StopReasonCancelled, result.response.StopReason)

				out := peer.out.(*captureWriter)
				f := &runAgentFixture{out: out}
				updates := toolUpdates(f.sessionUpdates(t))
				require.Len(t, updates, 2)
				require.NotNil(t, updates[1].ToolCallUpdate)
				assert.Equal(t, updates[0].ToolCall.ToolCallId, updates[1].ToolCallUpdate.ToolCallId)
				assert.Equal(t, tc.expectedStatus, *updates[1].ToolCallUpdate.Status.Ptr())
				_, hasContent := updates[1].ToolCallUpdate.Content.Value()
				assert.False(t, hasContent)
				_, hasRawOut := updates[1].ToolCallUpdate.RawOutput.Value()
				assert.False(t, hasRawOut)
				assert.NotContains(t, strings.Join(out.lines(), "\n"), "interrupted before a result was available")
			})
		})
	}
}
