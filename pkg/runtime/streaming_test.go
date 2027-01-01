package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/fake"
	"github.com/docker/docker-agent/pkg/model/provider/openai"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestRunStream_ChatCompletionsMixedToolDelta(t *testing.T) {
	t.Parallel()

	const (
		text  = `"content":"BODYXYZ","reasoning_content":"THINKXYZ"`
		call  = `"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]`
		mixed = text + "," + call
		tail  = `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + "\n\ndata: [DONE]\n\n"
	)
	chunk := func(delta, finish string) string {
		return `data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{` + delta + `},"finish_reason":` + finish + `}]}` + "\n\n"
	}
	finish := chunk("", `"tool_calls"`)
	for _, tc := range []struct {
		name string
		sse  string
		want chat.FinishReason
	}{
		{"split", chunk(text, "null") + chunk(call, "null") + finish, chat.FinishReasonToolCalls},
		{"mixed", chunk(mixed, "null") + finish, chat.FinishReasonToolCalls},
		{"explicit tool_calls", chunk(mixed, `"tool_calls"`), chat.FinishReasonToolCalls},
		{"held stop", chunk(mixed, `"stop"`), chat.FinishReasonToolCalls},
		{"held length", chunk(mixed, `"length"`), chat.FinishReasonLength},
		{"held refusal", chunk(mixed, `"content_filter"`), chat.FinishReasonRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var requests, runs atomic.Int32
			var next struct {
				Messages []chat.Message `json:"messages"`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
				sse := chunk(`"content":"ENDXYZ"`, `"stop"`)
				switch requests.Add(1) {
				case 1:
					sse = tc.sse
				case 2:
					assert.NoError(t, json.NewDecoder(req.Body).Decode(&next))
				}
				writer.Header().Set("Content-Type", "text/event-stream")
				resp := &http.Response{Body: io.NopCloser(strings.NewReader(sse + tail))}
				assert.NoError(t, fake.SimulatedStreamCopy(echo.New().NewContext(req, writer), resp, 0))
			}))
			t.Cleanup(srv.Close)

			ctx := t.Context()
			client, err := openai.NewClient(ctx, &latest.ModelConfig{
				Provider: "openai", Model: "gpt-4o", BaseURL: srv.URL,
				ProviderOpts: map[string]any{"api_type": "openai_chatcompletions"},
			}, environment.NewMapEnvProvider(map[string]string{"OPENAI_API_KEY": "test-key"}))
			require.NoError(t, err)
			lookup := tools.Tool{
				Name: "lookup",
				Handler: func(_ context.Context, call tools.ToolCall, _ tools.Runtime) (*tools.ToolCallResult, error) {
					runs.Add(1)
					assert.Equal(t, "call_1", call.ID)
					assert.Equal(t, "{}", call.Function.Arguments)
					return tools.ResultSuccess("TOOLXYZ"), nil
				},
			}
			root := agent.New("root", "test", agent.WithModel(client), agent.WithToolSets(newStubToolSet(nil, []tools.Tool{lookup}, nil)))
			store := durableStore(t)
			rt, err := NewLocalRuntime(ctx, team.New(team.WithAgents(root)), WithSessionStore(store),
				WithModelStore(mockModelStore{}), WithSessionCompaction(false))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, rt.Close()) })

			sess := session.New(session.WithUserMessage("hi"), session.WithToolsApproved(true))
			events := drainRunStream(t, rt, sess)
			srv.Close()
			requireNoErrorEvents(t, events)
			var transcript []string
			for _, event := range events {
				switch ev := event.(type) {
				case *AgentChoiceEvent:
					transcript = append(transcript, "text:"+ev.Content)
				case *AgentChoiceReasoningEvent:
					transcript = append(transcript, "reasoning:"+ev.Content)
				case *PartialToolCallEvent:
					transcript = append(transcript, "partial:"+ev.ToolCall.ID)
				case *ToolCallsRetractedEvent:
					transcript = append(transcript, "retracted:"+strings.Join(ev.ToolCallIDs, ","))
				}
			}
			wantTranscript := []string{"reasoning:THINKXYZ", "text:BODYXYZ", "partial:call_1"}
			if tc.want == chat.FinishReasonToolCalls {
				wantTranscript = append(wantTranscript, "text:ENDXYZ")
			} else {
				wantTranscript = append(wantTranscript, "retracted:call_1")
			}
			assert.Equal(t, wantTranscript, transcript)

			reloaded, err := store.GetSession(ctx, sess.ID)
			require.NoError(t, err)
			messages := reloaded.GetAllMessages()
			require.GreaterOrEqual(t, len(messages), 2)
			first := messages[1].Message
			assert.Equal(t, chat.MessageRoleAssistant, first.Role)
			assert.Equal(t, "BODYXYZ", first.Content)
			assert.Equal(t, "THINKXYZ", first.ReasoningContent)
			assert.Equal(t, tc.want, first.FinishReason)
			require.NotNil(t, first.Usage)
			assert.Equal(t, int64(3), first.Usage.OutputTokens)
			if tc.want != chat.FinishReasonToolCalls {
				assert.Empty(t, first.ToolCalls)
				assert.Zero(t, runs.Load())
				assert.Equal(t, int32(1), requests.Load())
				return
			}

			assert.Equal(t, int32(1), runs.Load())
			require.Len(t, first.ToolCalls, 1)
			assert.Equal(t, "call_1", first.ToolCalls[0].ID)
			assert.Equal(t, "{}", first.ToolCalls[0].Function.Arguments)
			require.Equal(t, int32(2), requests.Load())
			require.GreaterOrEqual(t, len(next.Messages), 2)
			assistant, result := next.Messages[len(next.Messages)-2], next.Messages[len(next.Messages)-1]
			assert.Equal(t, chat.MessageRoleAssistant, assistant.Role)
			assert.Equal(t, "BODYXYZ", assistant.Content)
			assert.Equal(t, chat.MessageRoleTool, result.Role)
			assert.Equal(t, "call_1", result.ToolCallID)
			assert.Equal(t, "TOOLXYZ", result.Content)
		})
	}
}

// AddMedia appends a chunk carrying a generated-media delta (e.g. an inline
// image blob), the way the Gemini adapter surfaces InlineData parts. name may
// be empty to exercise the provider-omits-a-name path.
func (b *streamBuilder) AddMedia(data []byte, mimeType, name string) *streamBuilder {
	b.responses = append(b.responses, chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{
			Index: 0,
			Delta: chat.MessageDelta{Media: []chat.MediaDelta{{
				Data:     data,
				MimeType: mimeType,
				Name:     name,
				Size:     int64(len(data)),
			}}},
		}},
	})
	return b
}

// AddMultiMedia appends a SINGLE chunk carrying multiple generated-media
// blobs at once, the way Gemini can pack several inline parts (across parts
// or candidates) into one chunk.
func (b *streamBuilder) AddMultiMedia(blobs ...chat.MediaDelta) *streamBuilder {
	b.responses = append(b.responses, chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{
			Index: 0,
			Delta: chat.MessageDelta{Media: blobs},
		}},
	})
	return b
}

// AddMediaWithStop appends a SINGLE terminal chunk carrying both a
// generated-media blob and a terminal finish_reason, the way a provider can
// pack the final image and "stop" into one chunk.
func (b *streamBuilder) AddMediaWithStop(data []byte, mimeType, name string, finishReason chat.FinishReason) *streamBuilder {
	b.responses = append(b.responses, chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{
			Index:        0,
			FinishReason: finishReason,
			Delta: chat.MessageDelta{Media: []chat.MediaDelta{{
				Data:     data,
				MimeType: mimeType,
				Name:     name,
				Size:     int64(len(data)),
			}}},
		}},
		Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1},
	})
	return b
}

// AddToolCallWithStop appends a single chunk that carries BOTH a complete tool
// call AND a terminal finish_reason ("stop"), the way LiteLLM/Gemini emit a
// function call atomically. The OpenAI-native streaming protocol never does
// this (the tool call deltas and the terminal finish_reason live in separate
// chunks), which is why this case was never exercised before.
func (b *streamBuilder) AddToolCallWithStop(id, name, args string) *streamBuilder {
	b.responses = append(b.responses, chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{
			Index:        0,
			FinishReason: chat.FinishReasonStop,
			Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{
				ID:       id,
				Type:     "function",
				Function: tools.FunctionCall{Name: name, Arguments: args},
			}}},
		}},
		Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1},
	})
	return b
}

// AddRefusal appends a terminal chunk carrying finish_reason "refusal", the
// way the Anthropic adapter surfaces a safety-classifier refusal (HTTP 200,
// no content).
func (b *streamBuilder) AddRefusal() *streamBuilder {
	b.responses = append(b.responses, chat.MessageStreamResponse{
		Choices: []chat.MessageStreamChoice{{
			Index:        0,
			FinishReason: chat.FinishReasonRefusal,
		}},
		Usage: &chat.Usage{InputTokens: 1},
	})
	return b
}

// TestHandleStream_Refusal verifies that a refusal terminates the stream with
// the refusal finish reason and stops the loop instead of being mistaken for a
// normal empty completion.
func TestHandleStream_Refusal(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddRefusal().
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Equal(t, chat.FinishReasonRefusal, res.FinishReason)
	assert.True(t, res.Stopped, "a refusal ends the turn")
	assert.Empty(t, res.Calls)
	require.NotNil(t, res.Usage)
}

// TestHandleStream_RefusalDropsPartialToolCalls verifies that tool calls
// streamed before the safety classifier ends the turn with "refusal" are NOT
// executed: the refusal voids the whole turn.
func TestHandleStream_RefusalDropsPartialToolCalls(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddToolCallName("call_1", "rm_rf").
		AddToolCallArguments("call_1", `{"path":"/"}`).
		AddRefusal().
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Equal(t, chat.FinishReasonRefusal, res.FinishReason)
	assert.Empty(t, res.Calls, "tool calls from a refused turn must not be executed")
	assert.True(t, res.Stopped, "a refusal ends the turn")
}

// TestHandleStream_LengthDropsTruncatedToolCalls guards the turn that ends with
// finish_reason "length" while a tool call is still streaming. The arguments are
// cut off mid-object, so executing the call would run a tool with half an
// argument object; it is retracted like a refusal instead, and the turn ends as
// length so `run --exec` reports truncation and ACP returns max_tokens (#4775).
func TestHandleStream_LengthDropsTruncatedToolCalls(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddToolCallName("call_1", "write_file").
		AddToolCallArguments("call_1", `{"path":"notes.txt","content":"hel`).
		AddLengthWithUsage(10, 5).
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Equal(t, chat.FinishReasonLength, res.FinishReason)
	assert.Empty(t, res.Calls, "a cut-off tool call must not be executed")
	assert.True(t, res.Stopped, "a truncated turn ends instead of running the partial call")

	var retracted bool
	for _, ev := range drainEvents(evCh) {
		if _, ok := ev.(*ToolCallsRetractedEvent); ok {
			retracted = true
		}
	}
	assert.True(t, retracted, "the truncated call must be announced as retracted")
}

// failingStream ends with err after its responses.
type failingStream struct {
	mockStream

	err error
}

func (s *failingStream) Recv() (chat.MessageStreamResponse, error) {
	r, err := s.mockStream.Recv()
	if errors.Is(err, io.EOF) {
		return r, s.err
	}
	return r, err
}

// A stream that fails withdraws the calls it announced: the retry or fallback
// model streams its own, and may reuse their IDs for other tools.
func TestHandleStream_FailedStreamRetractsToolCalls(t *testing.T) {
	t.Parallel()

	built := newStreamBuilder().
		AddContent("let me check").
		AddToolCallName("call_1", "pick_date").
		AddToolCallArguments("call_1", `{"after":`).
		Build()
	stream := &failingStream{mockStream: *built, err: errors.New("connection reset")}

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))
	evCh := make(chan Event, 64)
	_, err := handleStream(t.Context(), nil, stream, a, nil, sess, NewChannelSink(evCh), nil, testStreamIdleTimeout)
	require.Error(t, err)
	close(evCh)

	var retracted [][]string
	for _, ev := range drainEvents(evCh) {
		if ev, ok := ev.(*ToolCallsRetractedEvent); ok {
			retracted = append(retracted, ev.ToolCallIDs)
		}
	}
	assert.Equal(t, [][]string{{"call_1"}}, retracted)
}

// TestHandleStream_LengthKeepsPartialText is the other half of the truncation
// contract: the text streamed before the cut-off is real output and must be
// kept, so the caller can report "truncated" with the partial answer.
func TestHandleStream_LengthKeepsPartialText(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddContent("The first three steps are").
		AddLengthWithUsage(10, 5).
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Equal(t, chat.FinishReasonLength, res.FinishReason)
	assert.Equal(t, "The first three steps are", res.Content)
	assert.True(t, res.Stopped)
}

// TestHandleStream_ToolCallAndStopInSameChunk reproduces the LiteLLM/Gemini bug
// where a subagent's tool call is silently dropped because the provider packs
// the tool call and finish_reason:"stop" into the same streaming chunk. The
// dropped tool call leaves the assistant message empty, which surfaces upstream
// as "No response from agent".
func TestHandleStream_ToolCallAndStopInSameChunk(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddToolCallWithStop("call_1", "company_search", `{"query":"x"}`).
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64) // buffered so handleStream never blocks on Emit
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	require.Len(t, res.Calls, 1, "the tool call from the terminal chunk must not be dropped")
	assert.Equal(t, "company_search", res.Calls[0].Function.Name)
	assert.JSONEq(t, `{"query":"x"}`, res.Calls[0].Function.Arguments)
	assert.Equal(t, chat.FinishReasonToolCalls, res.FinishReason)
	assert.False(t, res.Stopped, "must not stop: a tool call is pending execution")
}

// TestHandleStream_ToolCallThenSeparateStop is the OpenAI-native shape: the tool
// call deltas arrive first, then a separate terminal chunk carries the finish
// reason. This already works today and guards against a regression when fixing
// the same-chunk case above.
func TestHandleStream_ToolCallThenSeparateStop(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddToolCallName("call_1", "company_search").
		AddToolCallArguments("call_1", `{"query":"x"}`).
		AddStopWithUsage(1, 1).
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	require.Len(t, res.Calls, 1)
	assert.Equal(t, "company_search", res.Calls[0].Function.Name)
	assert.JSONEq(t, `{"query":"x"}`, res.Calls[0].Function.Arguments)
	assert.Equal(t, chat.FinishReasonToolCalls, res.FinishReason)
	assert.False(t, res.Stopped)
}

// TestHandleStream_ContentInTerminalChunk covers providers that send the last
// text delta in the same chunk as the terminal finish_reason: that text must
// end up in the result and in the live events instead of being dropped.
func TestHandleStream_ContentInTerminalChunk(t *testing.T) {
	t.Parallel()

	for _, reason := range []chat.FinishReason{chat.FinishReasonStop, chat.FinishReasonLength} {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()

			b := newStreamBuilder().
				AddReasoning("thinking ").
				AddContent("M").
				AddContent("1-deepseek-v4")
			b.responses = append(b.responses, chat.MessageStreamResponse{
				Choices: []chat.MessageStreamChoice{{
					Index:        0,
					FinishReason: reason,
					Delta: chat.MessageDelta{
						Content:          ".1-flash",
						ReasoningContent: "done",
					},
				}},
				Usage: &chat.Usage{InputTokens: 1, OutputTokens: 1},
			})

			res, live := runMarkerStream(t, b.Build())

			assert.Equal(t, "M1-deepseek-v4.1-flash", res.Content)
			assert.Equal(t, res.Content, live)
			assert.Equal(t, "thinking done", res.ReasoningContent)
			assert.Equal(t, reason, res.FinishReason)
			assert.True(t, res.Stopped)
		})
	}
}

// TestHandleStream_MediaAccumulatesAlongsideText verifies that a
// generated-media delta streamed alongside text is accumulated into
// streamResult.Media without disturbing the existing text/finish-reason
// handling.
func TestHandleStream_MediaAccumulatesAlongsideText(t *testing.T) {
	t.Parallel()

	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	stream := newStreamBuilder().
		AddContent("here is your image").
		AddMedia(imgBytes, "image/png", "cat.png").
		AddStopWithUsage(1, 1).
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Equal(t, "here is your image", res.Content, "text must survive alongside media")
	require.Len(t, res.Media, 1)
	assert.Equal(t, imgBytes, res.Media[0].Data)
	assert.Equal(t, "image/png", res.Media[0].MimeType)
	assert.Equal(t, "cat.png", res.Media[0].Name)
	assert.Equal(t, chat.FinishReasonStop, res.FinishReason)
	assert.True(t, res.Stopped)
}

// TestHandleStream_MediaOnlyTurnNotTreatedAsEmpty is a regression test: a
// turn that streams ONLY a generated image (no text, no tool calls) and
// ends with a bare EOF must not be misclassified as the "no output" stall
// case — it is a normal completion and must report Stopped=true (turn
// ends) without going through the no-output warning path.
func TestHandleStream_MediaOnlyTurnNotTreatedAsEmpty(t *testing.T) {
	t.Parallel()

	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	stream := newStreamBuilder().
		AddMedia(imgBytes, "image/png", "").
		Build() // no terminal chunk: bare EOF, no finish reason

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Empty(t, res.Content)
	require.Len(t, res.Media, 1, "the generated image must be accumulated")
	assert.True(t, res.Stopped, "a media-only turn is a normal completion, not a stall")
	assert.Equal(t, chat.FinishReasonStop, res.FinishReason, "media-only bare EOF is successful output, not an unknown empty response")
}

// TestHandleStream_MultipleMediaBlobsInOneChunk verifies that every inline
// blob a provider packs into a SINGLE chunk is retained, not just the last
// one — a provider (Gemini in particular) can return more than one
// generated image across parts/candidates in the same streaming chunk.
func TestHandleStream_MultipleMediaBlobsInOneChunk(t *testing.T) {
	t.Parallel()

	blob1 := chat.MediaDelta{Data: []byte{0x01}, MimeType: "image/png", Name: "one.png", Size: 1}
	blob2 := chat.MediaDelta{Data: []byte{0x02}, MimeType: "image/jpeg", Name: "two.jpg", Size: 1}
	blob3 := chat.MediaDelta{Data: []byte{0x03}, MimeType: "image/webp", Name: "three.webp", Size: 1}

	stream := newStreamBuilder().
		AddMultiMedia(blob1, blob2, blob3).
		AddStopWithUsage(1, 1).
		Build()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	require.Len(t, res.Media, 3, "every blob in the chunk must be retained, not just the last one")
	assert.Equal(t, blob1, res.Media[0])
	assert.Equal(t, blob2, res.Media[1])
	assert.Equal(t, blob3, res.Media[2])
}

// TestHandleStream_MediaInTerminalChunkIsAccumulated verifies that a
// generated-media blob packed into the SAME chunk as a terminal finish
// reason ("stop", "length", or "refusal") is accumulated before the early
// return, matching the same-chunk tool-call fix above. Accumulating after
// the terminal-finish-reason check would return before this chunk's media
// was ever added, silently dropping it.
func TestHandleStream_MediaInTerminalChunkIsAccumulated(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		finishReason chat.FinishReason
	}{
		{"stop", chat.FinishReasonStop},
		{"length", chat.FinishReasonLength},
		{"refusal", chat.FinishReasonRefusal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			imgBytes := []byte{0x89, 0x50, 0x4e, 0x47}
			stream := newStreamBuilder().
				AddMediaWithStop(imgBytes, "image/png", "cat.png", tc.finishReason).
				Build()

			a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
			sess := session.New(session.WithUserMessage("go"))

			evCh := make(chan Event, 64)
			res, err := handleStream(
				t.Context(), nil, stream, a, nil, sess,
				NewChannelSink(evCh), nil, testStreamIdleTimeout,
			)
			require.NoError(t, err)

			require.Len(t, res.Media, 1, "media sharing a chunk with the terminal finish reason must not be dropped")
			assert.Equal(t, imgBytes, res.Media[0].Data)
			assert.Equal(t, tc.finishReason, res.FinishReason)
		})
	}
}

// TestHandleStream_WhitespaceOnlyContentStops is a regression test for an
// infinite-loop risk surfaced while reviewing #3145. A turn that streams only
// whitespace content and ends with a bare EOF (no finish reason) must report
// Stopped=true. runTurn emits an empty-turn warning whenever the trimmed
// content is empty and there are no tool calls; were such a turn not stopped,
// runTurn would fall through to turnContinue and re-enter the model with
// identical messages, spinning forever.
func TestHandleStream_WhitespaceOnlyContentStops(t *testing.T) {
	stream := newStreamBuilder().
		AddContent("\n\n   "). // whitespace only
		Build()                // no terminal chunk: bare EOF, no finish reason

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Empty(t, res.Calls)
	assert.True(t, res.Stopped,
		"a whitespace-only, bare-EOF turn must stop so the empty-turn warning is followed by a turn exit, not an identical re-entry (#3145)")
}

// TestHandleStream_ContentOnlyBareEOFStops guards the loop that OpenAI-compatible
// gateways (litellm/CBORG) trigger: they close the SSE stream with a bare EOF and
// never send a per-choice finish_reason. A turn that produced real content but no
// tool calls has nothing left for the run loop to execute, so it must report
// Stopped=true. Keying the stop decision on empty content instead of "no tool
// calls" left such a final message with Stopped=false, so runTurn re-entered the
// model with identical messages and re-emitted the same completion text forever.
func TestHandleStream_ContentOnlyBareEOFStops(t *testing.T) {
	stream := newStreamBuilder().
		AddContent("Frontmatter ingestion complete."). // real content, no tool calls
		Build()                                        // no terminal chunk: bare EOF, no finish reason

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)

	assert.Empty(t, res.Calls)
	assert.True(t, res.Stopped,
		"a content-bearing, bare-EOF turn with no tool calls must stop so the run loop exits instead of re-entering with identical messages")
}

// stalledStream is a chat.MessageStream that blocks in Recv() until
// either unblocked or the stream is closed. It is used to simulate a
// half-open TCP connection where the remote side stops sending data.
type stalledStream struct {
	// unblock is closed to release a blocked Recv call.
	unblock chan struct{}
	// recvStarted is closed once the first Recv call is in flight, so
	// tests can cancel a context while Recv is provably blocked.
	recvStarted chan struct{}
	recvOnce    sync.Once
	// closeOnce guards unblock so Close is safe to call concurrently from
	// both the test goroutine and handleStream's deferred Close.
	closeOnce sync.Once
}

func newStalledStream() *stalledStream {
	return &stalledStream{
		unblock:     make(chan struct{}),
		recvStarted: make(chan struct{}),
	}
}

// Recv blocks until unblock is closed, then returns io.EOF.
func (s *stalledStream) Recv() (chat.MessageStreamResponse, error) {
	s.recvOnce.Do(func() { close(s.recvStarted) })
	<-s.unblock
	return chat.MessageStreamResponse{}, io.EOF
}

func (s *stalledStream) Close() {
	s.closeOnce.Do(func() { close(s.unblock) })
}

const testStreamIdleTimeout = 5 * time.Minute

func TestHandleStream_ConfiguredIdleTimeoutBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := newStalledStream()
		a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
		sess := session.New(session.WithUserMessage("go"))
		resultCh := make(chan error, 1)

		go func() {
			_, err := handleStream(
				t.Context(), func(error) { stream.Close() }, stream, a, nil, sess,
				NewChannelSink(make(chan Event, 64)), nil, testStreamIdleTimeout,
			)
			resultCh <- err
		}()

		<-stream.recvStarted
		time.Sleep(testStreamIdleTimeout - time.Nanosecond) //nolint:forbidigo // Advances synthetic time to the boundary.
		select {
		case err := <-resultCh:
			t.Fatalf("configured idle timeout fired before five minutes: %v", err)
		default:
		}
		synctest.Sleep(time.Nanosecond) // Crosses the synthetic timeout boundary.
		select {
		case err := <-resultCh:
			require.ErrorIs(t, err, errStreamIdle)
		default:
			t.Fatal("configured idle timeout did not fire at five minutes")
		}
	})
}

// TestHandleStream_IdleTimeout verifies that handleStream returns an error
// wrapping errStreamIdle when no SSE chunk arrives within the idle window.
// It also checks that the provided cancelStream function is called so the
// HTTP transport can close the underlying TCP connection.
func TestHandleStream_IdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := newStalledStream()
		a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
		sess := session.New(session.WithUserMessage("go"))

		cancelCalled := false
		cancelStream := func(cause error) {
			cancelCalled = true
			stream.Close() // unblock the stalled Recv so the reader goroutine can exit
		}

		evCh := make(chan Event, 64)
		res, err := handleStream(
			t.Context(), cancelStream, stream, a, nil, sess,
			NewChannelSink(evCh), nil, 30*time.Second,
		)

		require.Error(t, err)
		require.ErrorIs(t, err, errStreamIdle, "error must wrap errStreamIdle")
		assert.True(t, res.Stopped)
		assert.False(t, res.ResponseStarted)
		assert.True(t, cancelCalled, "cancelStream must be called on idle timeout")
	})
}

func TestHandleStream_IdleTimeoutAfterResponseStarted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		response chat.MessageStreamResponse
	}{
		{name: "content", response: chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "partial"}}}}},
		{name: "reasoning", response: chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ReasoningContent: "thinking"}}}}},
		{name: "thinking signature", response: chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ThinkingSignature: "signature"}}}}},
		{name: "thought signature", response: chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{ThoughtSignature: []byte("signature")}}}}},
		{name: "tool call", response: streamResponseWithToolCall()},
		{name: "media", response: chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Media: []chat.MediaDelta{{}}}}}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Synthetic time: the idle timer cannot fire before the first chunk is handled.
			synctest.Test(t, func(t *testing.T) {
				stream := newResponseThenStalledStream(tt.response)
				a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
				sess := session.New(session.WithUserMessage("go"))
				cancelStream := func(error) { stream.Close() }

				res, err := handleStream(
					t.Context(), cancelStream, stream, a, nil, sess,
					NewChannelSink(make(chan Event, 64)), nil, 50*time.Millisecond,
				)

				require.ErrorIs(t, err, errStreamIdle)
				assert.True(t, res.ResponseStarted)
			})
		})
	}
}

func streamResponseWithToolCall() chat.MessageStreamResponse {
	return chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{
		Delta: chat.MessageDelta{ToolCalls: []tools.ToolCall{{
			ID: "call", Function: tools.FunctionCall{Name: "tool"},
		}}},
	}}}
}

type responseThenStalledStream struct {
	response chat.MessageStreamResponse
	stalled  *stalledStream
	sent     bool
}

func newResponseThenStalledStream(response chat.MessageStreamResponse) *responseThenStalledStream {
	return &responseThenStalledStream{response: response, stalled: newStalledStream()}
}

func (s *responseThenStalledStream) Recv() (chat.MessageStreamResponse, error) {
	if !s.sent {
		s.sent = true
		return s.response, nil
	}
	return s.stalled.Recv()
}

func (s *responseThenStalledStream) Close() {
	s.stalled.Close()
}

// TestHandleStream_ContextCancellation verifies that handleStream returns
// promptly when the caller's context is cancelled, even while a Recv call
// is blocked. This covers the SIGTERM / graceful-shutdown path.
func TestHandleStream_ContextCancellation(t *testing.T) {
	t.Parallel()

	stream := newStalledStream()
	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))

	ctx, cancel := context.WithCancel(t.Context())

	// Cancel the context once handleStream is provably blocked in Recv.
	go func() {
		<-stream.recvStarted
		// Don't Close the stream here: an EOF racing ctx.Done() lets handleStream
		// return success. Its deferred Close unblocks the reader goroutine.
		cancel()
	}()

	evCh := make(chan Event, 64)
	_, cancelStream := context.WithCancelCause(ctx)
	// Use a long idle timeout so only context cancellation can trigger.
	res, err := handleStream(
		ctx, cancelStream, stream, a, nil, sess,
		NewChannelSink(evCh), nil, 10*time.Minute,
	)

	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled, "error must be context.Canceled")
	assert.True(t, res.Stopped)
}

// agentChoiceText drains every buffered event and concatenates the
// AgentChoice content, i.e. exactly what a live consumer (TUI/API) rendered.
func agentChoiceText(ch <-chan Event) string {
	var b strings.Builder
	for {
		select {
		case e := <-ch:
			if c, ok := e.(*AgentChoiceEvent); ok {
				b.WriteString(c.Content)
			}
		default:
			return b.String()
		}
	}
}

// runMarkerStream runs handleStream over stream and returns the result plus
// the concatenated live AgentChoice text.
func runMarkerStream(t *testing.T, stream *mockStream) (streamResult, string) {
	t.Helper()

	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	sess := session.New(session.WithUserMessage("go"))
	evCh := make(chan Event, 64)
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, sess,
		NewChannelSink(evCh), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)
	return res, agentChoiceText(evCh)
}

// TestHandleStream_MediaFileMarkerStrippedAndPaired is the core streaming
// contract of the naming protocol: a marker line split across chunks never
// reaches the live event stream or the aggregated content, and its path is
// paired onto the blob in [chat.MediaDelta.RequestedPath].
func TestHandleStream_MediaFileMarkerStrippedAndPaired(t *testing.T) {
	t.Parallel()

	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	stream := newStreamBuilder().
		AddContent("Here you go!\n[media-fi").
		AddContent("le: red-panda.png]\n").
		AddMedia(imgBytes, "image/png", "provider-name.png").
		AddStopWithUsage(1, 1).
		Build()

	res, live := runMarkerStream(t, stream)

	assert.Equal(t, "Here you go!\n", res.Content, "the marker line must be stripped from the persisted text")
	assert.Equal(t, res.Content, live, "live event text and aggregated content must be identical")
	require.Len(t, res.Media, 1)
	assert.Equal(t, "red-panda.png", res.Media[0].RequestedPath)
	assert.Equal(t, "provider-name.png", res.Media[0].Name, "the provider display name must survive for fallback")
}

// TestHandleStream_MarkerAtEOFWithoutNewline: a marker terminated by the end
// of the stream (bare EOF, no trailing newline, media arrived first) is
// still stripped and paired.
func TestHandleStream_MarkerAtEOFWithoutNewline(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddMedia([]byte{0x01}, "image/png", "").
		AddContent("[media-file: cat.png]").
		Build()

	res, live := runMarkerStream(t, stream)

	assert.Empty(t, res.Content)
	assert.Empty(t, live)
	require.Len(t, res.Media, 1)
	assert.Equal(t, "cat.png", res.Media[0].RequestedPath)
	assert.True(t, res.Stopped)
}

// TestHandleStream_MarkerBlobCountMismatch pins the pairing rules when the
// model misbehaves: markers pair positionally, extra blobs keep their
// fallback naming, and extra markers are stripped but ignored.
func TestHandleStream_MarkerBlobCountMismatch(t *testing.T) {
	t.Parallel()

	t.Run("fewer markers than blobs", func(t *testing.T) {
		t.Parallel()

		stream := newStreamBuilder().
			AddContent("[media-file: only.png]\n").
			AddMultiMedia(
				chat.MediaDelta{Data: []byte{0x01}, MimeType: "image/png", Name: "a", Size: 1},
				chat.MediaDelta{Data: []byte{0x02}, MimeType: "image/png", Name: "b", Size: 1},
			).
			AddStopWithUsage(1, 1).
			Build()

		res, live := runMarkerStream(t, stream)

		assert.Empty(t, res.Content)
		assert.Empty(t, live)
		require.Len(t, res.Media, 2, "every blob must survive, marker or not")
		assert.Equal(t, "only.png", res.Media[0].RequestedPath)
		assert.Empty(t, res.Media[1].RequestedPath, "the unpaired blob falls back to its provider name")
		assert.Equal(t, []byte{0x01}, res.Media[0].Data, "blob order must be preserved")
	})

	t.Run("more markers than blobs", func(t *testing.T) {
		t.Parallel()

		stream := newStreamBuilder().
			AddContent("[media-file: one.png]\n[media-file: two.png]\n").
			AddMedia([]byte{0x01}, "image/png", "").
			AddStopWithUsage(1, 1).
			Build()

		res, live := runMarkerStream(t, stream)

		assert.Empty(t, res.Content, "every valid marker line is stripped, even unpaired ones")
		assert.Empty(t, live)
		require.Len(t, res.Media, 1)
		assert.Equal(t, "one.png", res.Media[0].RequestedPath)
	})
}

// TestHandleStream_MultipleMarkersPairInOrder: marker i names blob i, in
// response order, across separate chunks.
func TestHandleStream_MultipleMarkersPairInOrder(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddContent("Two variations:\n[media-file: variant-one.png]\n").
		AddMedia([]byte{0x01}, "image/png", "").
		AddContent("[media-file: variant-two.png]\n").
		AddMedia([]byte{0x02}, "image/png", "").
		AddStopWithUsage(1, 1).
		Build()

	res, live := runMarkerStream(t, stream)

	assert.Equal(t, "Two variations:\n", res.Content)
	assert.Equal(t, res.Content, live)
	require.Len(t, res.Media, 2)
	assert.Equal(t, "variant-one.png", res.Media[0].RequestedPath)
	assert.Equal(t, "variant-two.png", res.Media[1].RequestedPath)
}

// TestHandleStream_MalformedMarkerStaysVisible: near-miss lines are ordinary
// prose — visible live, persisted, and never consuming a pairing slot.
func TestHandleStream_MalformedMarkerStaysVisible(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddContent(" [media-file: indented.png]\n[media-file: real.png]\n").
		AddMedia([]byte{0x01}, "image/png", "").
		AddStopWithUsage(1, 1).
		Build()

	res, live := runMarkerStream(t, stream)

	assert.Equal(t, " [media-file: indented.png]\n", res.Content)
	assert.Equal(t, res.Content, live)
	require.Len(t, res.Media, 1)
	assert.Equal(t, "real.png", res.Media[0].RequestedPath, "the malformed line must not consume the pairing slot")
}

// TestHandleStream_TextWithoutMarkersUnchanged guards against the filter
// perturbing ordinary streamed text, including bracketed prose.
func TestHandleStream_TextWithoutMarkersUnchanged(t *testing.T) {
	t.Parallel()

	stream := newStreamBuilder().
		AddContent("see [media docs] and ").
		AddContent("[media-file spec] for details\n").
		AddStopWithUsage(1, 1).
		Build()

	res, live := runMarkerStream(t, stream)

	assert.Equal(t, "see [media docs] and [media-file spec] for details\n", res.Content)
	assert.Equal(t, res.Content, live)
	assert.Empty(t, res.Media)
}

func TestHandleStream_PreservesProviderToolCallID(t *testing.T) {
	t.Parallel()

	builder := newStreamBuilder().
		AddToolCallName("local-call", "lookup").
		AddToolCallArguments("local-call", `{"city":"Paris"}`).
		AddStopWithUsage(1, 1)
	builder.responses[0].Choices[0].Delta.ToolCalls[0].ProviderID = "gemini-call"
	stream := builder.Build()
	a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
	res, err := handleStream(
		t.Context(), nil, stream, a, nil, session.New(session.WithUserMessage("go")),
		NewChannelSink(make(chan Event, 64)), nil, testStreamIdleTimeout,
	)
	require.NoError(t, err)
	require.Len(t, res.Calls, 1)
	assert.Equal(t, "local-call", res.Calls[0].ID)
	assert.Equal(t, "gemini-call", res.Calls[0].ProviderID)
	assert.JSONEq(t, `{"city":"Paris"}`, res.Calls[0].Function.Arguments)
}

func TestHandleStream_FinishReasonInferred(t *testing.T) {
	tests := []struct {
		name         string
		build        func() *mockStream
		wantReason   chat.FinishReason
		wantInferred bool
		wantStopped  bool
		wantWarnLog  bool
	}{
		{
			name: "explicit stop",
			build: func() *mockStream {
				return newStreamBuilder().AddContent("hello").AddStopWithUsage(1, 1).Build()
			},
			wantReason:   chat.FinishReasonStop,
			wantInferred: false,
			wantStopped:  true,
		},
		{
			name: "explicit length",
			build: func() *mockStream {
				return newStreamBuilder().AddContent("partial").AddLengthWithUsage(1, 1).Build()
			},
			wantReason:   chat.FinishReasonLength,
			wantInferred: false,
			wantStopped:  true,
		},
		{
			name: "explicit tool_calls",
			build: func() *mockStream {
				return newStreamBuilder().
					AddToolCallName("call_1", "lookup").
					AddToolCallArguments("call_1", `{}`).
					AddToolCallStopWithUsage(1, 1).
					Build()
			},
			wantReason:   chat.FinishReasonToolCalls,
			wantInferred: false,
			wantStopped:  false,
		},
		{
			name: "explicit refusal",
			build: func() *mockStream {
				return newStreamBuilder().AddRefusal().Build()
			},
			wantReason:   chat.FinishReasonRefusal,
			wantInferred: false,
			wantStopped:  true,
		},
		{
			name: "bare EOF with content",
			build: func() *mockStream {
				return newStreamBuilder().AddContent("truncated answer").Build()
			},
			wantReason:   chat.FinishReasonStop,
			wantInferred: true,
			wantStopped:  true,
			wantWarnLog:  true,
		},
		{
			name: "bare EOF with media only",
			build: func() *mockStream {
				return newStreamBuilder().AddMedia([]byte("img"), "image/png", "out.png").Build()
			},
			wantReason:   chat.FinishReasonStop,
			wantInferred: true,
			wantStopped:  true,
			wantWarnLog:  true,
		},
		{
			name: "bare EOF with tool calls",
			build: func() *mockStream {
				return newStreamBuilder().
					AddToolCallName("call_1", "lookup").
					AddToolCallArguments("call_1", `{}`).
					Build()
			},
			wantReason:   chat.FinishReasonToolCalls,
			wantInferred: true,
			wantStopped:  false,
		},
		{
			name: "bare EOF with no output",
			build: func() *mockStream {
				return newStreamBuilder().Build()
			},
			wantReason:   chat.FinishReasonNull,
			wantInferred: true,
			wantStopped:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			stream := tt.build()
			a := agent.New("root", "test", agent.WithModel(&mockProvider{id: "test/mock-model", stream: stream}))
			sess := session.New(session.WithUserMessage("go"))

			res, err := handleStream(
				t.Context(), nil, stream, a, nil, sess,
				NewChannelSink(make(chan Event, 64)), nil, testStreamIdleTimeout,
			)
			require.NoError(t, err)

			assert.Equal(t, tt.wantReason, res.FinishReason)
			assert.Equal(t, tt.wantInferred, res.FinishReasonInferred)
			assert.Equal(t, tt.wantStopped, res.Stopped)
			if tt.wantWarnLog {
				assert.Contains(t, logBuf.String(), "level=WARN")
				assert.Contains(t, logBuf.String(), "without explicit finish_reason")
			} else {
				assert.NotContains(t, logBuf.String(), "without explicit finish_reason")
			}
		})
	}
}
