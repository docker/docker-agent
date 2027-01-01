package a2a

import (
	"context"
	"iter"
	"net/http/httptest"
	"testing"

	goa2a "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestToolSetRejectsPrivateIPForAgentCard(t *testing.T) {
	t.Parallel()

	toolSet := NewToolset("test", "http://127.0.0.1/.well-known/agent-card.json", nil)

	if err := toolSet.Start(t.Context()); err == nil {
		t.Fatal("Start() expected error")
	}
}

func TestToolSetStreamingWithAllowPrivateIPs(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(testV1Executor{})))
	t.Cleanup(server.Close)

	cardServer := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(
		testV1Card(goa2a.NewAgentInterface(server.URL, goa2a.TransportProtocolJSONRPC)),
	))
	t.Cleanup(cardServer.Close)

	toolSet := NewToolset("test", cardServer.URL, nil, WithAllowPrivateIPs(true))

	if err := toolSet.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	toolList, err := toolSet.Tools(t.Context())
	if err != nil {
		t.Fatalf("Tools() error = %v", err)
	}
	if len(toolList) != 1 {
		t.Fatalf("Tools() returned %d tools, want 1", len(toolList))
	}

	result, err := toolList[0].Handler(t.Context(), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"message":"hello"}`}}, tools.NopRuntime{})
	if err != nil {
		t.Fatalf("Handler() error = %v", err)
	}
	if result == nil || result.Output != "ok" {
		t.Fatalf("Handler() result = %+v, want output %q", result, "ok")
	}
}

func TestToolSetEmptyStreamReturnsError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(testEmptyA2AHandler{})))
	t.Cleanup(server.Close)

	cardServer := httptest.NewServer(a2asrv.NewStaticAgentCardHandler(
		testV1Card(goa2a.NewAgentInterface(server.URL, goa2a.TransportProtocolJSONRPC)),
	))
	t.Cleanup(cardServer.Close)

	toolSet := NewToolset("test", cardServer.URL, nil, WithAllowPrivateIPs(true))

	if err := toolSet.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	toolList, err := toolSet.Tools(t.Context())
	if err != nil {
		t.Fatalf("Tools() error = %v", err)
	}
	if len(toolList) != 1 {
		t.Fatalf("Tools() returned %d tools, want 1", len(toolList))
	}

	result, err := toolList[0].Handler(t.Context(), tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"message":"hello"}`}}, tools.NopRuntime{})
	if err != nil {
		t.Fatalf("Handler() error = %v", err)
	}
	if !result.IsError || result.Output != "No response from agent" {
		t.Fatalf("Handler() result = %+v, want output %q with IsError true", result, "No response from agent")
	}
}

type testEmptyA2AHandler struct{}

func (testEmptyA2AHandler) Execute(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[goa2a.Event, error] {
	return func(yield func(goa2a.Event, error) bool) {
		// Write a message with empty text so the HTTP stream closes cleanly.
		// extractText will return "", causing the handler to return ResultError("No response from agent").
		yield(goa2a.NewMessageForTask(goa2a.MessageRoleAgent, execCtx, goa2a.NewTextPart("")), nil)
	}
}

func (testEmptyA2AHandler) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[goa2a.Event, error] {
	return func(func(goa2a.Event, error) bool) {}
}
