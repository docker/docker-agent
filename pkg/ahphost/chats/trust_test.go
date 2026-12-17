package chats

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/ahphost/internal/ahptest"
	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/trust"
)

func TestWorkspaceTrustGatesSessions(t *testing.T) {
	h := startHost(t, nil)
	client, init := h.Connect(t, ahptypes.RootResourceURI)
	sub := client.AttachSubscription(ahptypes.RootResourceURI)
	config := init.Snapshots[0].State.Root.Config
	require.NotNil(t, config)
	assert.Contains(t, config.Schema.Properties, trust.Key)

	trusted, untrusted := t.TempDir(), t.TempDir()
	setRootConfig := func(config map[string]json.RawMessage) bool {
		return ahptest.Accepted(t, client, sub, ahptypes.RootResourceURI, &ahptypes.RootConfigChangedAction{
			Type: ahptypes.ActionTypeRootConfigChanged, Config: config,
		})
	}
	assert.False(t, setRootConfig(map[string]json.RawMessage{"unknown": json.RawMessage(`1`)}))
	assert.True(t, setRootConfig(map[string]json.RawMessage{
		trust.Key: json.RawMessage(`{"enabled":true,"trustedUris":["` + wire.FileURI(trusted) + `"]}`),
	}))

	err := client.Request(t.Context(), "resolveSessionConfig", ahptypes.ResolveSessionConfigParams{
		Channel: ahptypes.RootResourceURI, WorkingDirectory: new(wire.FileURI(untrusted)),
	}, nil)
	rpcErr, ok := errors.AsType[*ahp.RPCError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, ahptypes.ErrorCodePermissionDenied, rpcErr.Code)

	err = client.Request(t.Context(), "createSession", ahptypes.CreateSessionParams{
		Channel: "ahp-session:/untrusted", WorkingDirectories: []ahptypes.URI{wire.FileURI(untrusted)},
	}, nil)
	rpcErr, ok = errors.AsType[*ahp.RPCError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, ahptypes.ErrorCodePermissionDenied, rpcErr.Code)

	createSessionWith(t, client, ahptypes.CreateSessionParams{Channel: sessionURI, WorkingDirectories: []ahptypes.URI{wire.FileURI(trusted)}})
}
