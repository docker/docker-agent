package a2a

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	goa2a "github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"
	"github.com/a2aproject/a2a-go/a2asrv/eventqueue"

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

	server := httptest.NewServer(a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(testA2AHandler{})))
	t.Cleanup(server.Close)

	cardServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(goa2a.AgentCard{
			Name:               "test",
			Description:        "test",
			URL:                server.URL,
			Version:            "1.0.0",
			ProtocolVersion:    string(goa2a.Version),
			PreferredTransport: goa2a.TransportProtocolJSONRPC,
			Capabilities:       goa2a.AgentCapabilities{Streaming: true},
			DefaultInputModes:  []string{"text/plain"},
			DefaultOutputModes: []string{"text/plain"},
			Skills: []goa2a.AgentSkill{{
				ID:          "test",
				Name:        "test",
				Description: "test",
				Tags:        []string{"test"},
			}},
		})
	}))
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

type testA2AHandler struct{}

func (testA2AHandler) Execute(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue) error {
	return queue.Write(ctx, goa2a.NewMessageForTask(goa2a.MessageRoleAgent, reqCtx, goa2a.TextPart{Text: "ok"}))
}

func (testA2AHandler) Cancel(context.Context, *a2asrv.RequestContext, eventqueue.Queue) error {
	return nil
}

func TestToolSetEmptyStreamReturnsError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(testEmptyA2AHandler{})))
	t.Cleanup(server.Close)

	cardServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(goa2a.AgentCard{
			Name:               "test",
			Description:        "test",
			URL:                server.URL,
			Version:            "1.0.0",
			ProtocolVersion:    string(goa2a.Version),
			PreferredTransport: goa2a.TransportProtocolJSONRPC,
			Capabilities:       goa2a.AgentCapabilities{Streaming: true},
			DefaultInputModes:  []string{"text/plain"},
			DefaultOutputModes: []string{"text/plain"},
			Skills: []goa2a.AgentSkill{{
				ID:          "test",
				Name:        "test",
				Description: "test",
				Tags:        []string{"test"},
			}},
		})
	}))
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

func (testEmptyA2AHandler) Execute(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue) error {
	// Write a message with empty text so the HTTP stream closes cleanly.
	// extractText will return "", causing the handler to return ResultError("No response from agent").
	return queue.Write(ctx, goa2a.NewMessageForTask(goa2a.MessageRoleAgent, reqCtx, goa2a.TextPart{Text: ""}))
}

func (testEmptyA2AHandler) Cancel(context.Context, *a2asrv.RequestContext, eventqueue.Queue) error {
	return nil
}

func TestToolset_SourceIdentityOpaqueAndDistinct(t *testing.T) {
	t.Parallel()

	tsA := NewToolset("", "https://a2a.example.com/secret-token-a/agent", nil)
	tsB := NewToolset("", "https://a2a.example.com/secret-token-b/agent", nil)
	if tsA.SourceIdentity() == "" || tsA.SourceIdentity() == tsB.SourceIdentity() {
		t.Fatalf("expected distinct non-empty source identities, got %q and %q", tsA.SourceIdentity(), tsB.SourceIdentity())
	}
	if strings.Contains(tsA.SourceIdentity(), "secret-token-a") || strings.Contains(tsB.SourceIdentity(), "secret-token-b") {
		t.Fatalf("source identity leaked secret URL segment: %q / %q", tsA.SourceIdentity(), tsB.SourceIdentity())
	}

	tsRot1 := NewToolset("", "https://user:pass1@A2A.Example.com/agent?tenant=1&token=rot1#a", nil)
	tsRot2 := NewToolset("", "https://user:pass2@a2a.example.com/agent?token=rot2&tenant=1#b", nil)
	if tsRot1.SourceIdentity() != tsRot2.SourceIdentity() {
		t.Fatalf("credential/userinfo/case rotation changed identity: %q != %q", tsRot1.SourceIdentity(), tsRot2.SourceIdentity())
	}
	if strings.Contains(tsRot1.SourceIdentity(), "pass1") || strings.Contains(tsRot1.SourceIdentity(), "rot1") {
		t.Fatalf("source identity leaked secret: %q", tsRot1.SourceIdentity())
	}
	tsOtherTenant := NewToolset("", "https://a2a.example.com/agent?tenant=2", nil)
	if tsRot1.SourceIdentity() == tsOtherTenant.SourceIdentity() {
		t.Fatalf("distinct routing param should produce distinct identity")
	}
}
