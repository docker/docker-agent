package a2a

import (
	"context"
	"errors"
	"iter"
	"testing"

	goa2a "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

type streamingSenderFunc func(context.Context, *goa2a.SendMessageRequest) iter.Seq2[goa2a.Event, error]

func (f streamingSenderFunc) SendStreamingMessage(ctx context.Context, req *goa2a.SendMessageRequest) iter.Seq2[goa2a.Event, error] {
	return f(ctx, req)
}

func TestStreamingSenderContract(t *testing.T) {
	t.Parallel()

	message := goa2a.NewMessage(goa2a.MessageRoleAgent, goa2a.NewTextPart("message"))
	status := func(state goa2a.TaskState) goa2a.TaskStatus {
		return goa2a.TaskStatus{State: state, Message: message}
	}
	artifact := func(id goa2a.ArtifactID, text string) *goa2a.Artifact {
		return &goa2a.Artifact{ID: id, Parts: goa2a.ContentParts{goa2a.NewTextPart(text)}}
	}
	piece := func(text string) *goa2a.Artifact {
		piece := artifact("temporary", text)
		piece.Metadata = map[string]any{"adk_partial": true}
		return piece
	}
	from := func(agent string, artifact *goa2a.Artifact) *goa2a.TaskArtifactUpdateEvent {
		return &goa2a.TaskArtifactUpdateEvent{Metadata: map[string]any{"adk_author": agent}, Artifact: artifact, Append: true}
	}
	for _, tc := range []struct {
		name    string
		events  []goa2a.Event
		want    string
		isError bool
	}{
		{name: "empty", want: "No response from agent", isError: true},
		{name: "message", events: []goa2a.Event{goa2a.NewMessage(goa2a.MessageRoleAgent, goa2a.NewTextPart("hello"))}, want: "hello"},
		{name: "mixed", events: []goa2a.Event{
			&goa2a.TaskStatusUpdateEvent{Status: goa2a.TaskStatus{Message: goa2a.NewMessage(goa2a.MessageRoleAgent, goa2a.NewTextPart("one"))}},
			&goa2a.TaskArtifactUpdateEvent{Artifact: &goa2a.Artifact{Parts: goa2a.ContentParts{goa2a.NewTextPart("two")}}},
			&goa2a.Task{Status: goa2a.TaskStatus{Message: goa2a.NewMessage(goa2a.MessageRoleAgent, goa2a.NewTextPart("three"))}},
		}, want: "two"},
		{name: "repeated message", events: []goa2a.Event{
			&goa2a.Task{Status: status(goa2a.TaskStateWorking)},
			&goa2a.TaskStatusUpdateEvent{Status: status(goa2a.TaskStateCompleted)},
		}, want: "message"},
		{name: "artifact updates", events: []goa2a.Event{
			&goa2a.TaskArtifactUpdateEvent{Artifact: artifact("a", "one")},
			&goa2a.TaskArtifactUpdateEvent{Artifact: artifact("b", "draft")},
			&goa2a.TaskArtifactUpdateEvent{Artifact: artifact("a", "two"), Append: true},
			&goa2a.TaskArtifactUpdateEvent{Artifact: artifact("b", "three")},
		}, want: "onetwothree"},
		{name: "task artifacts", events: []goa2a.Event{
			&goa2a.Task{Status: status(goa2a.TaskStateCompleted), Artifacts: []*goa2a.Artifact{artifact("a", "one"), artifact("b", "two")}},
		}, want: "onetwo"},
		{name: "input required", events: []goa2a.Event{
			&goa2a.Task{Status: status(goa2a.TaskStateInputRequired), Artifacts: []*goa2a.Artifact{artifact("a", "one")}},
		}, want: "onemessage"},
		{name: "failure repeating a known message", events: []goa2a.Event{
			&goa2a.TaskStatusUpdateEvent{Status: status(goa2a.TaskStateWorking)},
			&goa2a.Task{Status: status(goa2a.TaskStateFailed), Artifacts: []*goa2a.Artifact{artifact("a", "one")}},
		}, want: "A2A task failed: message\n\nPartial answer:\none", isError: true},
		{name: "streamed pieces", events: []goa2a.Event{
			from("root", piece("o")),
			from("root", artifact("a", "one")),
		}, want: "one"},
		{name: "failure after streamed pieces", events: []goa2a.Event{
			from("root", piece("o")),
			&goa2a.TaskStatusUpdateEvent{Status: status(goa2a.TaskStateFailed)},
		}, want: "A2A task failed: message\n\nPartial answer:\no", isError: true},
		{name: "streamed pieces and their whole text in a task", events: []goa2a.Event{
			from("root", piece("o")),
			&goa2a.Task{Status: status(goa2a.TaskStateCompleted), Artifacts: []*goa2a.Artifact{artifact("a", "one")}},
		}, want: "one"},
		{name: "failure with a piece that was not streamed", events: []goa2a.Event{
			from("root", artifact("a", "one")),
			&goa2a.Task{Status: status(goa2a.TaskStateFailed), Artifacts: []*goa2a.Artifact{artifact("a", "one"), piece("o")}},
		}, want: "A2A task failed: message\n\nPartial answer:\noneo", isError: true},
		{name: "failure after a whole text and pieces of the next", events: []goa2a.Event{
			from("root", piece("o")),
			from("root", artifact("a", "one")),
			from("root", piece("o")),
			&goa2a.Task{Status: status(goa2a.TaskStateFailed), Artifacts: []*goa2a.Artifact{artifact("a", "one"), piece("o")}},
		}, want: "A2A task failed: message\n\nPartial answer:\noneo", isError: true},
		{name: "failure while two agents stream", events: []goa2a.Event{
			from("root", artifact("a", "one")),
			from("child", piece("two")),
			from("root", piece("!")),
			from("root", artifact("a", "!")),
			&goa2a.TaskStatusUpdateEvent{Status: status(goa2a.TaskStateFailed)},
		}, want: "A2A task failed: message\n\nPartial answer:\none!two", isError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			tool := NewToolset("test", "https://example.com", nil)
			tool.client = streamingSenderFunc(func(ctx context.Context, req *goa2a.SendMessageRequest) iter.Seq2[goa2a.Event, error] {
				calls++
				assert.Equal(t, t.Context(), ctx)
				assert.Equal(t, goa2a.MessageRoleUser, req.Message.Role)
				assert.Equal(t, "hello", extractText(req.Message.Parts))
				return func(yield func(goa2a.Event, error) bool) {
					for _, event := range tc.events {
						if !yield(event, nil) {
							return
						}
					}
				}
			})
			result, err := tool.createHandler()(t.Context(), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"message":"hello"}`}}, tools.NopRuntime{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Output)
			assert.Equal(t, tc.isError, result.IsError)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestStreamingSenderStopsOnError(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("stream failed")
	stopped := false
	tool := NewToolset("test", "https://example.com", nil)
	tool.client = streamingSenderFunc(func(context.Context, *goa2a.SendMessageRequest) iter.Seq2[goa2a.Event, error] {
		return func(yield func(goa2a.Event, error) bool) {
			if !yield(goa2a.NewMessage(goa2a.MessageRoleAgent, goa2a.NewTextPart("partial")), nil) {
				return
			}
			stopped = !yield(nil, sentinel)
		}
	})
	result, err := tool.createHandler()(t.Context(), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"message":"hello"}`}}, tools.NopRuntime{})
	require.ErrorIs(t, err, sentinel)
	assert.Nil(t, result)
	assert.True(t, stopped)
	require.NoError(t, tool.Stop(t.Context()))
	_, err = tool.createHandler()(t.Context(), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"message":"hello"}`}}, tools.NopRuntime{})
	require.EqualError(t, err, "A2A client not initialized")
}
