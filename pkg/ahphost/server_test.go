package ahphost

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/chats"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/trust"
	"github.com/docker/docker-agent/pkg/session"
)

// noAgents serves one agent that never chats.
type noAgents struct{}

func (noAgents) Agents() []ahptypes.AgentInfo {
	return []ahptypes.AgentInfo{{Provider: "root", DisplayName: "root", Models: []ahptypes.SessionModelInfo{}}}
}

func (noAgents) DefaultProvider() string { return "root" }

func (noAgents) Safety(string) session.SafetyPolicy { return session.SafetyPolicyStrict }

func (noAgents) NewChat(context.Context, string, string) (chats.Conversation, error) {
	return nil, errors.New("no chats")
}

func TestHostAssemblesEveryCapability(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	s := newServer(noAgents{}, "/work")
	srv := httptest.NewServer(handler(ctx, s, "", nil))
	t.Cleanup(func() {
		cancel()
		s.Close(context.WithoutCancel(t.Context()))
		srv.Close()
	})

	transport, err := ahpws.Connect(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)
	client, err := ahp.Connect(t.Context(), transport, ahp.DefaultConfig())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Shutdown(context.WithoutCancel(t.Context())) })
	result, err := client.Initialize(t.Context(), "c1", []string{"1.0.0"}, []string{ahptypes.RootResourceURI})
	require.NoError(t, err)

	assert.Equal(t, wire.PathStyle(), *result.Environment.PathStyle)
	assert.Equal(t, "file:///work", *result.DefaultDirectory, "chats")
	root := result.Snapshots[0].State.Root
	require.Len(t, root.Agents, 1, "chats")
	assert.NotNil(t, root.Agents[0].Capabilities.MultipleChats)
	assert.Contains(t, root.Config.Schema.Properties, trust.Key, "trust")

	for method, params := range map[string]any{
		"listSessions": ahptypes.ListSessionsParams{Channel: ahptypes.RootResourceURI},
		"resourceList": ahptypes.ResourceListParams{Channel: ahptypes.RootResourceURI, Uri: wire.FileURI(t.TempDir())},
	} {
		require.NoError(t, client.Request(t.Context(), method, params, nil), method)
	}
	err = client.Request(t.Context(), "disposeTerminal", ahptypes.DisposeTerminalParams{Channel: "ahp-terminal:/none"}, nil)
	rpcErr, ok := errors.AsType[*ahp.RPCError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, ahptypes.ErrorCodeNotFound, rpcErr.Code, "terminals")
}
