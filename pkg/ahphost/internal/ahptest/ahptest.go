// Package ahptest serves AHP features to tests and connects clients to them.
package ahptest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/microsoft/agent-host-protocol/clients/go/ahpws"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

const (
	WaitTimeout = 5 * time.Second
	Tick        = 10 * time.Millisecond
	ClientID    = "c1"
)

// Host is a server under test.
type Host struct {
	Server *protocol.Server
	URL    string
}

// Serve serves what register adds to a new server, until the test ends.
func Serve(t *testing.T, register func(s *protocol.Server)) *Host {
	t.Helper()
	s := protocol.NewServer(&ahptypes.Implementation{Name: "test"})
	register(s)
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewServer(s.Handler(ctx))
	t.Cleanup(func() {
		cancel()
		s.Close(context.WithoutCancel(t.Context()))
		srv.Close()
	})
	return &Host{Server: s, URL: "ws" + strings.TrimPrefix(srv.URL, "http")}
}

// Connect connects and initializes a client as ClientID.
func (h *Host) Connect(t *testing.T, subscriptions ...string) (*ahp.Client, *ahptypes.InitializeResult) {
	t.Helper()
	client := h.Dial(t)
	result, err := client.Initialize(t.Context(), ClientID, []string{"1.0.0"}, subscriptions)
	check(t, err)
	return client, result
}

// Dial connects a client that has not initialized.
func (h *Host) Dial(t *testing.T) *ahp.Client {
	t.Helper()
	transport, err := ahpws.Connect(t.Context(), h.URL)
	check(t, err)
	cfg := ahp.DefaultConfig()
	cfg.SubscriptionBuffer = 4096
	client, err := ahp.Connect(t.Context(), transport, cfg)
	check(t, err)
	t.Cleanup(func() { _ = client.Shutdown(context.WithoutCancel(t.Context())) })
	return client
}

// Dispatch sends an action, given as any typed action value.
func Dispatch(t *testing.T, client *ahp.Client, channel string, action any) ahp.DispatchHandle {
	t.Helper()
	var sa ahptypes.StateAction
	raw, err := json.Marshal(action)
	check(t, err)
	check(t, sa.UnmarshalJSON(raw))
	handle, err := client.Dispatch(t.Context(), channel, sa)
	check(t, err)
	return handle
}

// Accepted dispatches an action and reports whether the host accepted it,
// from its echo on sub.
func Accepted(t *testing.T, client *ahp.Client, sub *ahp.Subscription, channel string, action any) bool {
	t.Helper()
	handle := Dispatch(t, client, channel, action)
	deadline := time.After(WaitTimeout)
	for {
		select {
		case ev := <-sub.Events():
			if a, ok := ev.(ahp.SubscriptionEventAction); ok && a.Envelope.Origin != nil && a.Envelope.Origin.ClientSeq == handle.ClientSeq {
				return a.Envelope.RejectionReason == nil
			}
		case <-deadline:
			t.Fatal("no echo")
		}
	}
}

// RPCCode is the JSON-RPC error code err carries.
func RPCCode(t *testing.T, err error) int32 {
	t.Helper()
	rpcErr, ok := errors.AsType[*ahp.RPCError](err)
	if !ok {
		t.Fatalf("want a JSON-RPC error, got %v", err)
	}
	return rpcErr.Code
}

// ActionType is the wire type of an action.
func ActionType(action ahptypes.StateAction) string {
	raw, err := action.MarshalJSON()
	if err != nil {
		return ""
	}
	var probe struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &probe)
	return probe.Type
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
