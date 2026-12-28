package acp

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/modelsdev/embedded"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestNoticeCapabilityWireNegotiation(t *testing.T) {
	t.Parallel()

	const expectedAgentCaps = `{"auth":{"logout":{}},"loadSession":true,"sessionCapabilities":{"additionalDirectories":{},"close":{},"delete":{},"list":{},"resume":{}},"promptCapabilities":{"audio":true,"embeddedContext":true,"image":true},"mcpCapabilities":{"http":true,"sse":true}}`

	cases := []struct {
		name       string
		clientCaps string
		want       bool
	}{
		{name: "omitted", clientCaps: `{}`, want: false},
		{name: "session null", clientCaps: `{"session":null}`, want: false},
		{name: "session empty", clientCaps: `{"session":{}}`, want: false},
		{name: "notices null", clientCaps: `{"session":{"notices":null}}`, want: false},
		{name: "notices bool", clientCaps: `{"session":{"notices":true}}`, want: false},
		{name: "notices array", clientCaps: `{"session":{"notices":[]}}`, want: false},
		{name: "notices string", clientCaps: `{"session":{"notices":"yes"}}`, want: false},
		{name: "notices empty object", clientCaps: `{"session":{"notices":{}}}`, want: true},
		{name: "notices object with unknown field", clientCaps: `{"session":{"notices":{"future":true}}}`, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			source := config.NewBytesSource("notices", []byte("agents:\n  root:\n    model: openai/gpt-4o\n"))
			a := NewAgent(source, &config.RuntimeConfig{
				Config:                 config.Config{WorkingDir: t.TempDir()},
				EnvProviderOverride:    environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test"}),
				ModelsDevStoreOverride: modelsdev.NewDatabaseStore(embedded.Snapshot()),
			}, session.NewInMemorySessionStore())
			defer func() { require.NoError(t, a.Stop(t.Context())) }()

			input, send := io.Pipe()
			receive, output := io.Pipe()
			conn := a.NewConnection(output, input)
			t.Cleanup(func() { _ = send.Close(); _ = receive.Close(); <-conn.Done() })

			req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":` + tc.clientCaps + `}}` + "\n"
			_, err := io.WriteString(send, req)
			require.NoError(t, err)

			var resp struct {
				Result struct {
					AgentCapabilities json.RawMessage `json:"agentCapabilities"`
				} `json:"result"`
				Error *acpsdk.RequestError `json:"error"`
			}
			require.NoError(t, json.NewDecoder(receive).Decode(&resp))
			require.Nil(t, resp.Error)
			assert.JSONEq(t, expectedAgentCaps, string(resp.Result.AgentCapabilities))
			assert.Equal(t, tc.want, a.supportsNotices())
		})
	}
}

func TestNoticeLiveWarningsAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("supported client receives native notices", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.AgentChoice("root", testSessionID, "Hello"),
				runtime.Error("boom"),
				runtime.Warning("  careful  ", "root"),
				runtime.Warning("   ", "root"),
				runtime.ModelFallback("root", "gpt-5", "gpt-4o", "rate limited", 1, 3),
				runtime.ModelFallback("root", "gpt-5", "", "overloaded", 1, 3),
				runtime.ModelFallback("root", "", "gpt-4o", "", 1, 3),
				runtime.ModelFallback("root", "", "", "timeout", 1, 3),
				runtime.ModelFallback("root", "  ", "  ", "  ", 1, 3),
			}}
			out := &captureWriter{}
			f := newRunAgentFixture(t, rt, out)
			f.agent.clientNotices = true

			require.NoError(t, f.runAgent(t.Context(), f.sess))

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 10)
			requireAvailableCommands(t, updates[0])
			assert.Equal(t, "Hello", agentMessageText(t, updates[1]))
			assert.Equal(t, "\n\nError: boom\n", agentMessageText(t, updates[2]))

			rawUpdates := rawSessionUpdates(t, out)
			require.Len(t, rawUpdates, 10)

			// Normal warning
			assertWireWarningNotice(t, rawUpdates[3], updates[3], "Warning", "careful", true)
			// Whitespace-only warning: non-empty title, description omitted on wire
			assertWireWarningNotice(t, rawUpdates[4], updates[4], "Warning", "", false)
			// Full model fallback
			assertWireWarningNotice(t, rawUpdates[5], updates[5], "Falling back to gpt-4o", "Model gpt-5 failed, falling back to gpt-4o (rate limited)", true)
			// Failed model + reason without fallback model
			assertWireWarningNotice(t, rawUpdates[6], updates[6], "Model fallback", "Model gpt-5 failed (overloaded)", true)
			// Fallback model only
			assertWireWarningNotice(t, rawUpdates[7], updates[7], "Falling back to gpt-4o", "Falling back to gpt-4o", true)
			// Reason only
			assertWireWarningNotice(t, rawUpdates[8], updates[8], "Model fallback", "timeout", true)
			// All empty/whitespace
			assertWireWarningNotice(t, rawUpdates[9], updates[9], "Model fallback", "", false)
		})
	})

	t.Run("legacy client receives agent message chunks", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.AgentChoice("root", testSessionID, "Hello"),
				runtime.Warning("careful", "root"),
				runtime.ModelFallback("root", "gpt-5", "gpt-4o", "rate limited", 1, 3),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})
			f.agent.clientNotices = false

			require.NoError(t, f.runAgent(t.Context(), f.sess))

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 4)
			requireAvailableCommands(t, updates[0])
			assert.Equal(t, "Hello", agentMessageText(t, updates[1]))
			assert.Equal(t, "\nWarning: careful\n", agentMessageText(t, updates[2]))
			assert.Equal(t, "\nModel gpt-5 failed, falling back to gpt-4o (rate limited)\n", agentMessageText(t, updates[3]))
			for _, u := range updates {
				assert.Nil(t, u.Notice)
			}
		})
	})
}

func TestNoticeCompactCommandWarnings(t *testing.T) {
	t.Parallel()

	for _, notices := range []bool{false, true} {
		name := "legacy"
		if notices {
			name = "notices"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				rt := &commandRuntime{
					current: "root",
					summary: func(_ context.Context, sess *session.Session, _ string, sink runtime.EventSink) {
						sink.Emit(runtime.WarningForSession("other-session", "ignored child warning", "root"))
						sink.Emit(runtime.WarningForSession(sess.ID, "kept old summary", "root"))
						sink.Emit(runtime.SessionCompactionCompleted(sess.ID, runtime.CompactionOutcomeApplied, "root"))
					},
				}
				out := &captureWriter{}
				f := newRunAgentFixture(t, &fakeRuntime{}, out)
				f.agent.clientNotices = notices
				f.agent.sessions = map[string]*Session{
					testSessionID: {id: testSessionID, sess: f.sess.sess, rt: rt},
				}

				resp, err := f.agent.Prompt(t.Context(), promptRequest("/compact"))
				require.NoError(t, err)
				assert.Equal(t, acpsdk.StopReasonEndTurn, resp.StopReason)

				updates := f.sessionUpdates(t)
				rawUpdates := rawSessionUpdates(t, out)
				require.Len(t, updates, 3)
				requireAvailableCommands(t, updates[0])
				if notices {
					assertWireWarningNotice(t, rawUpdates[1], updates[1], "Warning", "kept old summary", true)
				} else {
					assert.Nil(t, updates[1].Notice)
					assert.Equal(t, "Warning: kept old summary", agentMessageText(t, updates[1]))
				}
				assert.Equal(t, "Session history compacted.", agentMessageText(t, updates[2]))
			})
		})
	}
}

func TestNoticeExcludedFromLoadReplay(t *testing.T) {
	t.Parallel()

	a, s := newResumeFixture(t, t.TempDir())
	a.clientNotices = true
	s.sess.AddMessage(session.UserMessage("hello"))
	s.sess.AddMessage(&session.Message{Message: chat.Message{Role: chat.MessageRoleAssistant, Content: "hi there"}})

	rt := &fakeRuntime{events: []runtime.Event{
		runtime.Warning("transient warning", "root"),
		runtime.ModelFallback("root", "gpt-5", "gpt-4o", "rate limited", 1, 3),
		runtime.AgentChoice("root", s.sess.ID, "hi there"),
	}}
	s.rt = rt

	liveOut := &captureWriter{}
	captureReplay(t, a, liveOut)

	stopReason, err := a.runAgent(t.Context(), s)
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, stopReason)

	liveUpdates := replayUpdates(t, liveOut, s.id)
	noticeCount := 0
	for _, u := range liveUpdates {
		if u.Notice != nil {
			noticeCount++
		}
	}
	assert.Equal(t, 2, noticeCount)

	require.NoError(t, a.sessionStore.UpdateSession(t.Context(), s.sess))

	loadOut := &captureWriter{}
	captureReplay(t, a, loadOut)
	_, err = a.LoadSession(t.Context(), loadRequest(s))
	require.NoError(t, err)

	replayed := replayUpdates(t, loadOut, s.id)
	for _, u := range replayed {
		assert.Nil(t, u.Notice, "session/load must not replay notices")
		if u.AgentMessageChunk != nil && u.AgentMessageChunk.Content.Text != nil {
			text := u.AgentMessageChunk.Content.Text.Text
			assert.NotContains(t, text, "transient warning")
			assert.NotContains(t, text, "falling back")
		}
	}
}

func TestNoticePreservesPromptOutcomesAndPermissions(t *testing.T) {
	t.Parallel()

	t.Run("warning and compaction failure before recovery still end turn", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.Warning("approaching budget", "root"),
				runtime.SessionCompactionCompleted(testSessionID, runtime.CompactionOutcomeFailed, "root"),
				runtime.AgentChoice("root", testSessionID, "recovered"),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})
			f.agent.clientNotices = true

			stopReason, err := f.agent.runAgent(t.Context(), f.sess)
			require.NoError(t, err)
			assert.Equal(t, acpsdk.StopReasonEndTurn, stopReason)

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 3)
			require.NotNil(t, updates[1].Notice)
			assert.Equal(t, "recovered", agentMessageText(t, updates[2]))
		})
	})

	t.Run("warning before fatal error still returns runtime error", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.Warning("retrying", "root"),
				runtime.ErrorWithCodeForSession(testSessionID, runtime.ErrorCodeModelError, "fatal failure"),
			}}
			f := newRunAgentFixture(t, rt, &captureWriter{})
			f.agent.clientNotices = true

			_, err := f.agent.runAgent(t.Context(), f.sess)
			var reqErr *acpsdk.RequestError
			require.ErrorAs(t, err, &reqErr)
			assert.Equal(t, -32603, reqErr.Code)

			updates := f.sessionUpdates(t)
			require.Len(t, updates, 3)
			require.NotNil(t, updates[1].Notice)
			assert.Equal(t, "\n\nError: fatal failure\n", agentMessageText(t, updates[2]))
		})
	})

	t.Run("warning alongside tool permission preserves approval flow", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			rt := &fakeRuntime{events: []runtime.Event{
				runtime.Warning("slow tool", "root"),
				runtime.ToolCallConfirmation(
					tools.ToolCall{ID: "call-1", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"echo hi"}`}},
					tools.Tool{Name: "shell"},
					"root",
					nil,
				),
				runtime.AgentChoice("root", testSessionID, "done"),
			}}
			f := newRunAgentFixtureWithPermissions(t, rt, &captureWriter{}, func(req acpsdk.RequestPermissionRequest) any {
				return acpsdk.RequestPermissionResponse{
					Outcome: acpsdk.RequestPermissionOutcome{
						Selected: &acpsdk.RequestPermissionOutcomeSelected{
							Outcome:  "selected",
							OptionId: "allow",
						},
					},
				}
			})
			f.agent.clientNotices = true

			stopReason, err := f.agent.runAgent(t.Context(), f.sess)
			require.NoError(t, err)
			assert.Equal(t, acpsdk.StopReasonEndTurn, stopReason)

			resumes := rt.resumeRequests()
			require.Len(t, resumes, 1)
			assert.Equal(t, runtime.ResumeTypeApprove, resumes[0].Type)

			updates := f.sessionUpdates(t)
			var sawNotice bool
			for _, u := range updates {
				if u.Notice != nil {
					sawNotice = true
				}
			}
			assert.True(t, sawNotice)
		})
	})
}

func rawSessionUpdates(t *testing.T, out *captureWriter) []map[string]any {
	t.Helper()

	var updates []map[string]any
	for _, line := range out.lines() {
		var msg struct {
			Method string `json:"method"`
			Params struct {
				Update map[string]any `json:"update"`
			} `json:"params"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &msg))
		require.Equal(t, "session/update", msg.Method)
		updates = append(updates, msg.Params.Update)
	}
	return updates
}

func assertWireWarningNotice(t *testing.T, raw map[string]any, decoded acpsdk.SessionUpdate, title, description string, hasDescription bool) {
	t.Helper()

	assert.Equal(t, "notice", raw["sessionUpdate"])
	assert.Equal(t, string(acpsdk.NoticeSeverityWarning), raw["severity"])
	assert.Equal(t, title, raw["title"])
	if hasDescription {
		assert.Equal(t, description, raw["description"])
	} else {
		_, present := raw["description"]
		assert.False(t, present, "empty description must be omitted on the wire")
	}

	require.NotNil(t, decoded.Notice)
	assert.Nil(t, decoded.AgentMessageChunk)
	assert.Equal(t, "notice", decoded.Notice.SessionUpdate)
	assert.Equal(t, acpsdk.NoticeSeverityWarning, decoded.Notice.Severity)
	assert.Equal(t, title, decoded.Notice.Title)
	if hasDescription {
		require.NotNil(t, decoded.Notice.Description)
		assert.Equal(t, description, *decoded.Notice.Description)
	} else {
		assert.Nil(t, decoded.Notice.Description)
	}
}
