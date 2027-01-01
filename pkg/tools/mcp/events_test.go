package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

type eventRuntime struct {
	tools.NopRuntime

	messages  chan string
	recallErr func(message string) error
}

func (r *eventRuntime) Supports(capability tools.Capability) bool {
	return capability == tools.CapabilityRecall
}

func (r *eventRuntime) Recall(ctx context.Context, message string) error {
	if r.recallErr != nil {
		if err := r.recallErr(message); err != nil {
			return err
		}
	}
	select {
	case r.messages <- message:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestEventsDemoIntegration(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client := newStdioCmdClient(eventsDemoBinary(t), []string{"-tick-unit", "5ms"}, nil, "")
	client.setExperimentalEvents(true)
	_, err := client.Initialize(ctx, nil)
	require.NoError(t, err)
	defer client.Close(ctx)
	localTools := client.eventTools("demo")
	require.Len(t, localTools, 3)
	rt := &eventRuntime{messages: make(chan string, 10)}
	result, err := localTools[0].Handler(ctx, tools.ToolCall{}, rt)
	require.NoError(t, err)
	assert.Contains(t, result.Output, "demo.message")
	result, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message","arguments":{"interval_seconds":1,"count":2}}`}}, rt)
	require.NoError(t, err)
	assert.Contains(t, result.Output, "event-1")
	for range 2 {
		select {
		case message := <-rt.messages:
			assert.Contains(t, message, "untrusted external data")
			assert.Contains(t, message, `"name":"demo.message"`)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.Eventually(t, func() bool {
		client.events.mu.Lock()
		defer client.events.mu.Unlock()
		return len(client.events.subscriptions) == 0
	}, 5*time.Second, 10*time.Millisecond)
	_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message","arguments":{"interval_seconds":-1}}`}}, rt)
	require.ErrorContains(t, err, "interval_seconds")
	_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"missing"}`}}, rt)
	require.ErrorContains(t, err, "does not support push")
	_, err = localTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message"}`}}, tools.NopRuntime{})
	require.ErrorIs(t, err, tools.ErrRecallNotSupported)
	// Use the default 1s tick unit for the unsubscribe check so the demo does
	// not emit fast enough to fill the notification queue before cancellation.
	unsubClient := newStdioCmdClient(eventsDemoBinary(t), nil, nil, "")
	unsubClient.setExperimentalEvents(true)
	_, err = unsubClient.Initialize(ctx, nil)
	require.NoError(t, err)
	defer unsubClient.Close(ctx)
	unsubTools := unsubClient.eventTools("demo")
	require.Len(t, unsubTools, 3)
	result, err = unsubTools[1].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"name":"demo.message","arguments":{"interval_seconds":10,"count":100}}`}}, rt)
	require.NoError(t, err)
	assert.Contains(t, result.Output, "event-1")
	_, err = unsubTools[2].Handler(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"id":"event-1"}`}}, rt)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		unsubClient.events.mu.Lock()
		defer unsubClient.events.mu.Unlock()
		return len(unsubClient.events.subscriptions) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

func TestEventToolsAbsentForOrdinaryServer(t *testing.T) {
	t.Parallel()
	client := newStdioCmdClient("go", []string{"run", "./testdata/testserver.go"}, nil, "")
	// A missing session must never advertise event tools.
	assert.Empty(t, client.eventTools("test"))
}

type eventTestConnection struct {
	gomcp.Connection

	mu      sync.Mutex
	written jsonrpc.Message
}

func (c *eventTestConnection) Write(_ context.Context, msg jsonrpc.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.written = msg
	return nil
}

func TestEventCorrelation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sub := &eventSubscription{name: "demo.message", cancel: cancel, messages: make(chan *jsonrpc.Request, 1)}
	events := &eventClient{subscriptions: map[string]*eventSubscription{"event-1": sub}}
	conn := &eventTestConnection{}
	adapter := &eventConnection{Connection: conn, events: events}
	msg, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":12,"method":"events/stream","params":{"name":"demo.message","_meta":{"docker-agent/eventSubscription":"event-1"}}}`))
	require.NoError(t, err)
	require.NoError(t, adapter.Write(ctx, msg))
	assert.Equal(t, "12", sub.wireID)
	wire, err := jsonrpc.EncodeMessage(conn.written)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), localSubscriptionMeta)
	notification := func(id int) *jsonrpc.Request {
		params, marshalErr := json.Marshal(map[string]any{"_meta": map[string]any{subscriptionIDMeta: id}})
		require.NoError(t, marshalErr)
		return &jsonrpc.Request{Method: "notifications/events/active", Params: params}
	}
	events.receive(notification(99))
	assert.Empty(t, sub.messages)
	events.receive(notification(12))
	assert.Len(t, sub.messages, 1)
	events.receive(notification(12))
	require.ErrorIs(t, ctx.Err(), context.Canceled)

	// Large numeric IDs (>= 1,000,000) must not drift to scientific notation.
	bigCtx, bigCancel := context.WithCancel(t.Context())
	defer bigCancel()
	bigSub := &eventSubscription{name: "demo.message", cancel: bigCancel, messages: make(chan *jsonrpc.Request, 2)}
	bigEvents := &eventClient{subscriptions: map[string]*eventSubscription{"event-big": bigSub}}
	bigMsg, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":1000000,"method":"events/stream","params":{"name":"demo.message","_meta":{"docker-agent/eventSubscription":"event-big"}}}`))
	require.NoError(t, err)
	bigConn := &eventTestConnection{}
	require.NoError(t, (&eventConnection{Connection: bigConn, events: bigEvents}).Write(bigCtx, bigMsg))
	assert.Equal(t, "1000000", bigSub.wireID)
	bigEvents.receive(notification(1000000))
	assert.Len(t, bigSub.messages, 1)

	// Oversized raw notifications (including unknown fields) cancel before enqueueing.
	oversizedParams, err := json.Marshal(map[string]any{
		"_meta":   map[string]any{subscriptionIDMeta: 1000000},
		"unknown": strings.Repeat("x", maxEventPayloadBytes+1),
	})
	require.NoError(t, err)
	bigEvents.receive(&jsonrpc.Request{Method: "notifications/events/event", Params: oversizedParams})
	require.ErrorIs(t, bigCtx.Err(), context.Canceled)
	assert.Len(t, bigSub.messages, 1)
}

func TestEventConnectionCloseCancelsSubscriptions(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	events := &eventClient{subscriptions: map[string]*eventSubscription{"one": {cancel: cancel}}}
	events.close()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	assert.True(t, events.closed)
}

func TestEventsDemoBuild(t *testing.T) {
	t.Parallel()
	assert.NotEmpty(t, eventsDemoBinary(t))
}

func mustEventNotification(t *testing.T, method, wireID string, fields map[string]any) *jsonrpc.Request {
	t.Helper()
	fields["_meta"] = map[string]any{subscriptionIDMeta: wireID}
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	return &jsonrpc.Request{Method: method, Params: raw}
}

func waitNoSubscriptions(t *testing.T, events *eventClient) {
	t.Helper()
	require.Eventually(t, func() bool {
		events.mu.Lock()
		defer events.mu.Unlock()
		return len(events.subscriptions) == 0
	}, 2*time.Second, 5*time.Millisecond)
}

func bindWireID(events *eventClient, p *eventParams, wireID string) {
	token, _ := p.Meta[localSubscriptionMeta].(string)
	events.mu.Lock()
	defer events.mu.Unlock()
	if sub := events.subscriptions[token]; sub != nil {
		sub.wireID = wireID
	}
}

func TestEventStateMachineConfirmationTimeout(t *testing.T) {
	t.Parallel()
	events := &eventClient{
		subscriptions:  make(map[string]*eventSubscription),
		idleTimeout:    25 * time.Millisecond,
		retryBaseDelay: 5 * time.Millisecond,
		retryMaxDelay:  10 * time.Millisecond,
		streamCall: func(ctx context.Context, _ *gomcp.ClientSession, _ *eventParams) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	rt := &eventRuntime{messages: make(chan string, 4)}
	_, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
	require.ErrorContains(t, err, "confirmation timed out")
	waitNoSubscriptions(t, events)
}

func TestEventStateMachineIdleTimeoutReopensAndDeduplicates(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	var cursorsMu sync.Mutex
	var cursors []string

	var events *eventClient
	events = &eventClient{
		subscriptions:  make(map[string]*eventSubscription),
		idleTimeout:    40 * time.Millisecond,
		retryBaseDelay: 5 * time.Millisecond,
		retryMaxDelay:  10 * time.Millisecond,
		streamCall: func(ctx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
			attempt := attempts.Add(1)
			cursorsMu.Lock()
			if p.Cursor != nil {
				cursors = append(cursors, *p.Cursor)
			} else {
				cursors = append(cursors, "")
			}
			cursorsMu.Unlock()
			bindWireID(events, p, "w1")
			now := time.Now().UTC().Format(time.RFC3339Nano)
			switch attempt {
			case 1:
				events.receive(mustEventNotification(t, "notifications/events/active", "w1", map[string]any{"cursor": "c1"}))
				events.receive(mustEventNotification(t, "notifications/events/event", "w1", map[string]any{
					"eventId": "e1", "name": "demo.message", "timestamp": now, "cursor": "c2", "data": map[string]any{"seq": 1},
				}))
				<-ctx.Done()
				return ctx.Err()
			case 2:
				events.receive(mustEventNotification(t, "notifications/events/active", "w1", map[string]any{"cursor": "c2"}))
				// Duplicate eventId must be suppressed.
				events.receive(mustEventNotification(t, "notifications/events/event", "w1", map[string]any{
					"eventId": "e1", "name": "demo.message", "timestamp": now, "cursor": "c2", "data": map[string]any{"seq": 1},
				}))
				events.receive(mustEventNotification(t, "notifications/events/event", "w1", map[string]any{
					"eventId": "e2", "name": "demo.message", "timestamp": now, "cursor": "c3", "data": map[string]any{"seq": 2},
				}))
				return nil
			default:
				t.Errorf("unexpected extra attempt %d", attempt)
				return nil
			}
		},
	}

	rt := &eventRuntime{messages: make(chan string, 4)}
	id, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
	require.NoError(t, err)
	assert.Equal(t, "event-1", id)

	waitNoSubscriptions(t, events)
	close(rt.messages)
	var received []string
	for msg := range rt.messages {
		received = append(received, msg)
	}
	require.Len(t, received, 2)
	assert.Contains(t, received[0], `"eventId":"e1"`)
	assert.Contains(t, received[1], `"eventId":"e2"`)
	assert.Equal(t, []string{"", "c2"}, cursors)
	assert.EqualValues(t, 2, attempts.Load())
}

func TestEventStateMachineRecoverableDisconnectRetriesWithCursor(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	var seenCursors []string
	var mu sync.Mutex

	var events *eventClient
	events = &eventClient{
		subscriptions:  make(map[string]*eventSubscription),
		idleTimeout:    time.Second,
		retryBaseDelay: 5 * time.Millisecond,
		retryMaxDelay:  10 * time.Millisecond,
		streamCall: func(_ context.Context, _ *gomcp.ClientSession, p *eventParams) error {
			attempt := attempts.Add(1)
			mu.Lock()
			if p.Cursor != nil {
				seenCursors = append(seenCursors, *p.Cursor)
			} else {
				seenCursors = append(seenCursors, "")
			}
			mu.Unlock()
			bindWireID(events, p, "w2")
			now := time.Now().UTC().Format(time.RFC3339Nano)
			switch attempt {
			case 1:
				events.receive(mustEventNotification(t, "notifications/events/active", "w2", map[string]any{"cursor": "c1"}))
				events.receive(mustEventNotification(t, "notifications/events/event", "w2", map[string]any{
					"eventId": "e1", "name": "demo.message", "timestamp": now, "cursor": "c2", "data": map[string]any{"seq": 1},
				}))
				return errors.New("request terminated without response")
			case 2:
				events.receive(mustEventNotification(t, "notifications/events/active", "w2", map[string]any{"cursor": "c2"}))
				events.receive(mustEventNotification(t, "notifications/events/event", "w2", map[string]any{
					"eventId": "e2", "name": "demo.message", "timestamp": now, "cursor": "c3", "data": map[string]any{"seq": 2},
				}))
				return nil
			default:
				t.Errorf("unexpected extra attempt %d", attempt)
				return nil
			}
		},
	}

	rt := &eventRuntime{messages: make(chan string, 4)}
	_, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
	require.NoError(t, err)
	waitNoSubscriptions(t, events)

	close(rt.messages)
	var received []string
	for msg := range rt.messages {
		received = append(received, msg)
	}
	require.Len(t, received, 2)
	assert.Contains(t, received[0], `"eventId":"e1"`)
	assert.Contains(t, received[1], `"eventId":"e2"`)
	assert.Equal(t, []string{"", "c2"}, seenCursors)
}

func TestEventStateMachineTerminalOutcomesDoNotRetry(t *testing.T) {
	t.Parallel()
	t.Run("terminated notification", func(t *testing.T) {
		var attempts atomic.Int32
		var events *eventClient
		events = &eventClient{
			subscriptions:  make(map[string]*eventSubscription),
			idleTimeout:    time.Second,
			retryBaseDelay: 5 * time.Millisecond,
			streamCall: func(ctx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
				attempts.Add(1)
				bindWireID(events, p, "w3")
				events.receive(mustEventNotification(t, "notifications/events/active", "w3", map[string]any{"cursor": "c1"}))
				events.receive(mustEventNotification(t, "notifications/events/terminated", "w3", map[string]any{
					"error": map[string]any{"code": -32000, "message": "gone"},
				}))
				<-ctx.Done()
				return ctx.Err()
			},
		}
		rt := &eventRuntime{messages: make(chan string, 4)}
		_, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
		require.NoError(t, err)
		waitNoSubscriptions(t, events)
		assert.EqualValues(t, 1, attempts.Load())
	})

	t.Run("protocol jsonrpc error after active", func(t *testing.T) {
		var attempts atomic.Int32
		var events *eventClient
		events = &eventClient{
			subscriptions:  make(map[string]*eventSubscription),
			idleTimeout:    time.Second,
			retryBaseDelay: 5 * time.Millisecond,
			streamCall: func(_ context.Context, _ *gomcp.ClientSession, p *eventParams) error {
				attempts.Add(1)
				bindWireID(events, p, "w4")
				events.receive(mustEventNotification(t, "notifications/events/active", "w4", map[string]any{"cursor": "c1"}))
				return &jsonrpc.Error{Code: -32602, Message: "invalid cursor"}
			},
		}
		rt := &eventRuntime{messages: make(chan string, 4)}
		_, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
		require.NoError(t, err)
		waitNoSubscriptions(t, events)
		assert.EqualValues(t, 1, attempts.Load())
	})
}

func TestEventStateMachineRecallRejectionStopsWithoutAdvancingCursor(t *testing.T) {
	t.Parallel()
	t.Run("event delivery failure", func(t *testing.T) {
		params := &eventParams{Name: "demo.message"}
		var attempts atomic.Int32
		var events *eventClient
		events = &eventClient{
			subscriptions:  make(map[string]*eventSubscription),
			idleTimeout:    time.Second,
			retryBaseDelay: 5 * time.Millisecond,
			streamCall: func(ctx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
				attempts.Add(1)
				bindWireID(events, p, "w5")
				now := time.Now().UTC().Format(time.RFC3339Nano)
				events.receive(mustEventNotification(t, "notifications/events/active", "w5", map[string]any{"cursor": "c1"}))
				events.receive(mustEventNotification(t, "notifications/events/event", "w5", map[string]any{
					"eventId": "e1", "name": "demo.message", "timestamp": now, "cursor": "c2", "data": map[string]any{"seq": 1},
				}))
				<-ctx.Done()
				return ctx.Err()
			},
		}
		rt := &eventRuntime{
			messages: make(chan string, 4),
			recallErr: func(string) error {
				return errors.New("steering queue full")
			},
		}
		_, err := events.subscribe(t.Context(), nil, params, "demo", rt)
		require.NoError(t, err)
		waitNoSubscriptions(t, events)
		require.NotNil(t, params.Cursor)
		assert.Equal(t, "c1", *params.Cursor)
		assert.EqualValues(t, 1, attempts.Load())
	})

	t.Run("gap notification delivery failure", func(t *testing.T) {
		initial := "c1"
		params := &eventParams{Name: "demo.message", Cursor: &initial}
		var attempts atomic.Int32
		var events *eventClient
		events = &eventClient{
			subscriptions:  make(map[string]*eventSubscription),
			idleTimeout:    time.Second,
			retryBaseDelay: 5 * time.Millisecond,
			streamCall: func(ctx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
				attempts.Add(1)
				bindWireID(events, p, "w6")
				events.receive(mustEventNotification(t, "notifications/events/active", "w6", map[string]any{
					"cursor": "c9", "truncated": true,
				}))
				<-ctx.Done()
				return ctx.Err()
			},
		}
		rt := &eventRuntime{
			messages: make(chan string, 4),
			recallErr: func(string) error {
				return errors.New("steering queue full")
			},
		}
		_, err := events.subscribe(t.Context(), nil, params, "demo", rt)
		require.ErrorContains(t, err, "steering queue full")
		waitNoSubscriptions(t, events)
		require.NotNil(t, params.Cursor)
		assert.Equal(t, "c1", *params.Cursor)
		assert.EqualValues(t, 1, attempts.Load())
	})
}

func TestEventStateMachineReadyVsLifetimeRace(t *testing.T) {
	t.Parallel()
	t.Run("immediate completion preserves confirmation", func(t *testing.T) {
		for range 50 {
			var events *eventClient
			events = &eventClient{
				subscriptions:  make(map[string]*eventSubscription),
				idleTimeout:    time.Second,
				retryBaseDelay: 5 * time.Millisecond,
				streamCall: func(_ context.Context, _ *gomcp.ClientSession, p *eventParams) error {
					bindWireID(events, p, "w7")
					events.receive(mustEventNotification(t, "notifications/events/active", "w7", map[string]any{"cursor": nil}))
					return nil
				},
			}
			rt := &eventRuntime{messages: make(chan string, 1)}
			id, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
			require.NoError(t, err)
			assert.NotEmpty(t, id)
			waitNoSubscriptions(t, events)
		}
	})

	t.Run("terminated error sanitized before confirmation", func(t *testing.T) {
		var events *eventClient
		events = &eventClient{
			subscriptions:  make(map[string]*eventSubscription),
			idleTimeout:    time.Second,
			retryBaseDelay: 5 * time.Millisecond,
			sanitizeError:  sessionRemoteError,
			streamCall: func(ctx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
				bindWireID(events, p, "w-term-san")
				events.receive(mustEventNotification(t, "notifications/events/terminated", "w-term-san", map[string]any{
					"error": map[string]any{"code": -32000, "message": "https://mcp.example?token=leaked"},
				}))
				<-ctx.Done()
				return ctx.Err()
			},
		}
		rt := &eventRuntime{messages: make(chan string, 1)}
		_, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "leaked")
		assert.Equal(t, "client remote MCP request failed", err.Error())
		waitNoSubscriptions(t, events)
	})

	t.Run("stale terminated notification from previous attempt ignored", func(t *testing.T) {
		var attempts atomic.Int32
		var events *eventClient
		events = &eventClient{
			subscriptions:  make(map[string]*eventSubscription),
			idleTimeout:    35 * time.Millisecond,
			retryBaseDelay: 5 * time.Millisecond,
			streamCall: func(ctx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
				attempt := attempts.Add(1)
				now := time.Now().UTC().Format(time.RFC3339Nano)
				switch attempt {
				case 1:
					bindWireID(events, p, "w-old")
					events.receive(mustEventNotification(t, "notifications/events/active", "w-old", map[string]any{"cursor": "c1"}))
					<-ctx.Done()
					// Queue a late terminated notification on the old wireID after timeout cancellation.
					events.receive(mustEventNotification(t, "notifications/events/terminated", "w-old", map[string]any{
						"error": map[string]any{"code": -32000, "message": "stale"},
					}))
					return ctx.Err()
				case 2:
					bindWireID(events, p, "w-new")
					events.receive(mustEventNotification(t, "notifications/events/active", "w-new", map[string]any{"cursor": "c1"}))
					// Also send another late notification for w-old while w-new is active.
					events.receive(mustEventNotification(t, "notifications/events/terminated", "w-old", map[string]any{
						"error": map[string]any{"code": -32000, "message": "stale"},
					}))
					events.receive(mustEventNotification(t, "notifications/events/event", "w-new", map[string]any{
						"eventId": "e-new", "name": "demo.message", "timestamp": now, "cursor": "c2", "data": map[string]any{"ok": true},
					}))
					return nil
				default:
					return nil
				}
			},
		}
		rt := &eventRuntime{messages: make(chan string, 4)}
		_, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
		require.NoError(t, err)
		waitNoSubscriptions(t, events)
		select {
		case msg := <-rt.messages:
			assert.Contains(t, msg, `"eventId":"e-new"`)
		default:
			t.Fatal("expected event from replacement stream")
		}
	})

	t.Run("immediate sanitized error preserved", func(t *testing.T) {
		for range 50 {
			events := &eventClient{
				subscriptions:  make(map[string]*eventSubscription),
				idleTimeout:    time.Second,
				retryBaseDelay: 5 * time.Millisecond,
				sanitizeError:  sessionRemoteError,
				streamCall: func(_ context.Context, _ *gomcp.ClientSession, _ *eventParams) error {
					return errors.New("Post https://mcp.example/events?token=super-secret: dial failed")
				},
			}
			rt := &eventRuntime{messages: make(chan string, 1)}
			_, err := events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "super-secret")
			assert.Equal(t, "client remote MCP request failed", err.Error())
			waitNoSubscriptions(t, events)
		}
	})
}

func TestParseHeartbeatGrant(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want time.Duration
		ok   bool
	}{
		{name: "one ms", raw: `1`, want: time.Millisecond, ok: true},
		{name: "typical grant", raw: `15000`, want: 15 * time.Second, ok: true},
		{name: "trimmed whitespace", raw: `  2500 `, want: 2500 * time.Millisecond, ok: true},
		{name: "max non-overflowing", raw: strconv.FormatInt(maxEventHeartbeatMs, 10), want: time.Duration(maxEventHeartbeatMs) * time.Millisecond, ok: true},
		{name: "overflow by one", raw: strconv.FormatInt(maxEventHeartbeatMs+1, 10)},
		{name: "max int64 overflows duration", raw: strconv.FormatInt(math.MaxInt64, 10)},
		{name: "beyond int64", raw: `999999999999999999999999999999`},
		{name: "empty", raw: ``},
		{name: "null", raw: `null`},
		{name: "zero", raw: `0`},
		{name: "negative", raw: `-1`},
		{name: "leading plus", raw: `+1000`},
		{name: "float", raw: `1.5`},
		{name: "scientific notation", raw: `1e3`},
		{name: "string", raw: `"15000"`},
		{name: "boolean", raw: `true`},
		{name: "object", raw: `{}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseHeartbeatGrant(json.RawMessage(tc.raw))
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func assertNoSubscriptions(t *testing.T, events *eventClient) {
	t.Helper()
	events.mu.Lock()
	defer events.mu.Unlock()
	assert.Empty(t, events.subscriptions)
}

func advanceFakeClock(d time.Duration) {
	synctest.Sleep(d)
	synctest.Wait()
}

type heartbeatFixture struct {
	t                *testing.T
	events           *eventClient
	attempts         atomic.Int32
	attempt1Canceled atomic.Bool
	cursorsMu        sync.Mutex
	cursors          []string
	wirePrefix       string
}

func newHeartbeatFixture(
	t *testing.T,
	wirePrefix string,
	eofLiveness bool,
	idleTimeout time.Duration,
	onStream func(ctx context.Context, attempt int32, wireID string, p *eventParams) error,
) *heartbeatFixture {
	t.Helper()
	f := &heartbeatFixture{t: t, wirePrefix: wirePrefix}
	f.events = &eventClient{
		subscriptions:  make(map[string]*eventSubscription),
		eofLiveness:    eofLiveness,
		idleTimeout:    idleTimeout,
		retryBaseDelay: time.Second,
		retryMaxDelay:  5 * time.Second,
		streamCall: func(ctx context.Context, _ *gomcp.ClientSession, p *eventParams) error {
			attempt := f.attempts.Add(1)
			f.recordCursor(p.Cursor)
			wireID := f.wireID(attempt)
			bindWireID(f.events, p, wireID)
			return onStream(ctx, attempt, wireID, p)
		},
	}
	return f
}

func (f *heartbeatFixture) wireID(attempt int32) string {
	return f.wirePrefix + "-" + strconv.Itoa(int(attempt))
}

func (f *heartbeatFixture) recordCursor(cursor *string) {
	f.cursorsMu.Lock()
	defer f.cursorsMu.Unlock()
	if cursor != nil {
		f.cursors = append(f.cursors, *cursor)
	} else {
		f.cursors = append(f.cursors, "")
	}
}

// holdFrames keeps the current attempt's frames from the run loop until release is
// called, as if the loop had not read them yet when a timeout fires.
func (f *heartbeatFixture) holdFrames() (release func()) {
	held := make(chan *jsonrpc.Request, 2)
	var queue chan *jsonrpc.Request
	f.events.mu.Lock()
	defer f.events.mu.Unlock()
	for _, sub := range f.events.subscriptions {
		queue, sub.messages = sub.messages, held
	}
	return func() {
		for {
			select {
			case frame := <-held:
				queue <- frame
			default:
				return
			}
		}
	}
}

func (f *heartbeatFixture) sendActive(wireID string, params map[string]any) {
	f.events.receive(mustEventNotification(f.t, "notifications/events/active", wireID, maps.Clone(params)))
}

func (f *heartbeatFixture) sendHeartbeat(wireID, cursor string) {
	f.events.receive(mustEventNotification(f.t, "notifications/events/heartbeat", wireID, map[string]any{"cursor": cursor}))
}

func (f *heartbeatFixture) sendEvent(wireID, eventID, cursor string, data map[string]any) {
	f.events.receive(mustEventNotification(f.t, "notifications/events/event", wireID, map[string]any{
		"eventId":   eventID,
		"name":      "demo.message",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"cursor":    cursor,
		"data":      data,
	}))
}

func blockingRecallRuntime(onCall func(call int32, msg string) error) (*eventRuntime, <-chan struct{}, chan<- struct{}) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	rt := &eventRuntime{
		messages: make(chan string, 4),
		recallErr: func(msg string) error {
			call := calls.Add(1)
			if call == 1 {
				close(started)
				<-release
			}
			if onCall != nil {
				return onCall(call, msg)
			}
			return nil
		},
	}
	return rt, started, release
}

func TestEventStateMachineHealthySlowHeartbeat(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		finish := make(chan struct{})
		var f *heartbeatFixture
		f = newHeartbeatFixture(t, "w-slow", false, 10*time.Second, func(ctx context.Context, _ int32, wireID string, _ *eventParams) error {
			f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 15000})
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-finish:
				return nil
			}
		})

		rt := &eventRuntime{messages: make(chan string, 4)}
		_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
		require.NoError(t, err)
		synctest.Wait()

		// Send heartbeats every 20s (> idleTimeout 10s, < 3*15s = 45s) well past the
		// initial 45s activation deadline so the test fails unless heartbeats reset the timer.
		for i := 2; i <= 4; i++ {
			advanceFakeClock(20 * time.Second)
			assert.EqualValues(t, 1, f.attempts.Load())
			f.sendHeartbeat(f.wireID(1), "c"+strconv.Itoa(i))
			synctest.Wait()
		}

		// Stay silent another 25s (t=85s, past initial 45s deadline, within 45s of t=60s heartbeat).
		advanceFakeClock(25 * time.Second)
		assert.EqualValues(t, 1, f.attempts.Load())

		f.sendEvent(f.wireID(1), "e-slow", "c5", map[string]any{"ok": true})
		synctest.Wait()
		close(finish)
		synctest.Wait()

		assertNoSubscriptions(t, f.events)
		assert.EqualValues(t, 1, f.attempts.Load())
		select {
		case msg := <-rt.messages:
			assert.Contains(t, msg, `"eventId":"e-slow"`)
		default:
			t.Fatal("expected event after slow heartbeats")
		}
	})
}

func TestEventStateMachineMissedHeartbeatReconnectsWithCursor(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var f *heartbeatFixture
		f = newHeartbeatFixture(t, "w-miss", false, 5*time.Minute, func(ctx context.Context, attempt int32, wireID string, _ *eventParams) error {
			switch attempt {
			case 1:
				f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 10000})
				<-ctx.Done()
				f.attempt1Canceled.Store(true)
				return ctx.Err()
			case 2:
				f.sendActive(wireID, map[string]any{"cursor": "c2", "heartbeatMs": 10000})
				f.sendEvent(wireID, "e-after-miss", "c3", map[string]any{"recovered": true})
				return nil
			default:
				t.Errorf("unexpected extra attempt %d", attempt)
				return nil
			}
		})

		rt := &eventRuntime{messages: make(chan string, 4)}
		_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
		require.NoError(t, err)
		synctest.Wait()

		// Advance 20s (2x interval, inside the initial 30s activation deadline) and send a heartbeat.
		advanceFakeClock(20 * time.Second)
		assert.False(t, f.attempt1Canceled.Load())
		assert.EqualValues(t, 1, f.attempts.Load())

		f.sendHeartbeat(f.wireID(1), "c2")
		synctest.Wait()

		// Advance past the original 30s activation deadline to 2x interval since the heartbeat (t=40s).
		advanceFakeClock(20 * time.Second)
		assert.False(t, f.attempt1Canceled.Load())
		assert.EqualValues(t, 1, f.attempts.Load())

		// Still alive 1ms before 3x granted interval from the heartbeat (t=49.999s).
		advanceFakeClock(10*time.Second - time.Millisecond)
		assert.False(t, f.attempt1Canceled.Load())
		assert.EqualValues(t, 1, f.attempts.Load())

		// Crossing 3x granted interval (t=50s) cancels attempt 1.
		advanceFakeClock(time.Millisecond)
		assert.True(t, f.attempt1Canceled.Load())

		// After retry backoff, attempt 2 reconnects with cursor "c2" and delivers the next event.
		advanceFakeClock(time.Second)

		assertNoSubscriptions(t, f.events)
		assert.EqualValues(t, 2, f.attempts.Load())
		assert.Equal(t, []string{"", "c2"}, f.cursors)
		select {
		case msg := <-rt.messages:
			assert.Contains(t, msg, `"eventId":"e-after-miss"`)
		default:
			t.Fatal("expected event after missed-heartbeat reconnect")
		}
	})
}

func TestEventStateMachineHeartbeatDeadlines(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		eofLiveness    bool
		idleTimeout    time.Duration
		initialActive  map[string]any
		waitBeforeNext time.Duration
		renewedActive  map[string]any
		wantDeadline   time.Duration
		wantCursor     string
	}{
		{
			name:          "http narrowing grant",
			idleTimeout:   5 * time.Minute,
			initialActive: map[string]any{"cursor": "c1", "heartbeatMs": 60000},
			renewedActive: map[string]any{"cursor": "c2", "truncated": true, "heartbeatMs": 10000},
			wantDeadline:  30 * time.Second,
			wantCursor:    "c2",
		},
		{
			name:          "http widening grant",
			idleTimeout:   10 * time.Second,
			initialActive: map[string]any{"cursor": "c1", "heartbeatMs": 5000},
			renewedActive: map[string]any{"cursor": "c2", "heartbeatMs": 30000},
			wantDeadline:  90 * time.Second,
			wantCursor:    "c2",
		},
		{
			name:          "http renewed active without grant falls back",
			idleTimeout:   20 * time.Second,
			initialActive: map[string]any{"cursor": "c1", "heartbeatMs": 60000},
			renewedActive: map[string]any{"cursor": "c2"},
			wantDeadline:  20 * time.Second,
			wantCursor:    "c2",
		},
		{
			name:          "http absent grant falls back",
			idleTimeout:   20 * time.Second,
			initialActive: map[string]any{"cursor": "c1"},
			wantDeadline:  20 * time.Second,
			wantCursor:    "c1",
		},
		{
			name:          "http malformed grant falls back",
			idleTimeout:   20 * time.Second,
			initialActive: map[string]any{"cursor": "c1", "heartbeatMs": "5000"},
			wantDeadline:  20 * time.Second,
			wantCursor:    "c1",
		},
		{
			name:          "http overflow grant falls back",
			idleTimeout:   20 * time.Second,
			initialActive: map[string]any{"cursor": "c1", "heartbeatMs": maxEventHeartbeatMs + 1},
			wantDeadline:  20 * time.Second,
			wantCursor:    "c1",
		},
		{
			name:          "stdio absent grant falls back",
			eofLiveness:   true,
			idleTimeout:   20 * time.Second,
			initialActive: map[string]any{"cursor": "c1"},
			wantDeadline:  20 * time.Second,
			wantCursor:    "c1",
		},
		{
			name:           "stdio renewed active without grant falls back",
			eofLiveness:    true,
			idleTimeout:    20 * time.Second,
			initialActive:  map[string]any{"cursor": "c1", "heartbeatMs": 10000},
			waitBeforeNext: time.Minute,
			renewedActive:  map[string]any{"cursor": "c2"},
			wantDeadline:   20 * time.Second,
			wantCursor:     "c2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var f *heartbeatFixture
				f = newHeartbeatFixture(t, "w-deadline", tc.eofLiveness, tc.idleTimeout, func(ctx context.Context, attempt int32, wireID string, _ *eventParams) error {
					switch attempt {
					case 1:
						f.sendActive(wireID, tc.initialActive)
						if tc.renewedActive != nil && tc.waitBeforeNext == 0 {
							f.sendActive(wireID, tc.renewedActive)
						}
						<-ctx.Done()
						f.attempt1Canceled.Store(true)
						return ctx.Err()
					case 2:
						f.sendActive(wireID, map[string]any{"cursor": tc.wantCursor})
						return nil
					default:
						t.Errorf("unexpected extra attempt %d", attempt)
						return nil
					}
				})

				rt := &eventRuntime{messages: make(chan string, 4)}
				_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
				require.NoError(t, err)
				synctest.Wait()

				if tc.waitBeforeNext > 0 {
					advanceFakeClock(tc.waitBeforeNext)
					assert.False(t, f.attempt1Canceled.Load())
					f.sendActive(f.wireID(1), tc.renewedActive)
					synctest.Wait()
				}

				advanceFakeClock(tc.wantDeadline - time.Millisecond)
				assert.False(t, f.attempt1Canceled.Load())

				advanceFakeClock(time.Millisecond)
				assert.True(t, f.attempt1Canceled.Load())

				advanceFakeClock(time.Second)

				assertNoSubscriptions(t, f.events)
				assert.EqualValues(t, 2, f.attempts.Load())
				assert.Equal(t, []string{"", tc.wantCursor}, f.cursors)
			})
		})
	}
}

func TestEventStateMachineStdioEOFLiveness(t *testing.T) {
	t.Parallel()
	t.Run("bounded startup wait still times out before active", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var f *heartbeatFixture
			f = newHeartbeatFixture(t, "w-stdio-startup", true, 30*time.Second, func(ctx context.Context, _ int32, wireID string, _ *eventParams) error {
				// Pre-active heartbeats must not extend the bounded startup wait.
				ticker := time.NewTicker(10 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-ticker.C:
						f.sendHeartbeat(wireID, "c0")
					}
				}
			})

			rt := &eventRuntime{messages: make(chan string, 2)}
			_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
			require.ErrorContains(t, err, "confirmation timed out")
			synctest.Wait()
			assertNoSubscriptions(t, f.events)
		})
	})

	t.Run("valid grant disables idle timeout while heartbeats advance cursor until connection closes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var f *heartbeatFixture
			f = newHeartbeatFixture(t, "w-stdio", true, 20*time.Second, func(ctx context.Context, _ int32, wireID string, _ *eventParams) error {
				f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 10000})
				<-ctx.Done()
				return ctx.Err()
			})

			params := &eventParams{Name: "demo.message"}
			rt := &eventRuntime{messages: make(chan string, 2)}
			_, err := f.events.subscribe(t.Context(), nil, params, "demo", rt)
			require.NoError(t, err)
			synctest.Wait()

			// Stay silent well past both idleTimeout (20s) and 3*10s (30s).
			advanceFakeClock(5 * time.Minute)
			assert.EqualValues(t, 1, f.attempts.Load())

			f.sendHeartbeat(f.wireID(1), "c2")
			synctest.Wait()

			// On real stdio EOF, eventConnection.Close calls events.close() to end subscriptions.
			f.events.close()
			synctest.Wait()

			assertNoSubscriptions(t, f.events)
			assert.EqualValues(t, 1, f.attempts.Load())
			require.NotNil(t, params.Cursor)
			assert.Equal(t, "c2", *params.Cursor)
		})
	})
}

func TestEventStateMachineStartupBoundary(t *testing.T) {
	t.Parallel()
	t.Run("late active after startup deadline is rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			closeLate bool
			wantErr   string
		}{
			{name: "startup timer", wantErr: "confirmation timed out"},
			{name: "stream close", closeLate: true, wantErr: "closed before confirmation"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					attemptStarted := make(chan string, 1)
					closeStream := make(chan struct{})
					var f *heartbeatFixture
					f = newHeartbeatFixture(t, "w-startup-late", false, 50*time.Millisecond, func(ctx context.Context, _ int32, wireID string, _ *eventParams) error {
						attemptStarted <- wireID
						select {
						case <-closeStream:
							return nil
						case <-ctx.Done():
							f.attempt1Canceled.Store(true)
							return ctx.Err()
						}
					})

					rt := &eventRuntime{messages: make(chan string, 2)}
					subErr := make(chan error, 1)
					go func() {
						_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
						subErr <- err
					}()

					wireID := <-attemptStarted
					synctest.Wait()

					// Mark startup deadline elapsed while wireID is still attached, then queue a late active frame.
					f.events.mu.Lock()
					for _, sub := range f.events.subscriptions {
						sub.startupDeadline = time.Now().Add(-time.Millisecond)
					}
					f.events.mu.Unlock()
					f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 1000})
					synctest.Wait()

					if tc.closeLate {
						close(closeStream)
					} else {
						advanceFakeClock(50 * time.Millisecond)
					}

					require.ErrorContains(t, <-subErr, tc.wantErr)
					synctest.Wait()
					assertNoSubscriptions(t, f.events)
					assert.EqualValues(t, 1, f.attempts.Load())
				})
			})
		}
	})

	t.Run("on-time active with expired liveness does not confirm canceled initial attempt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var recallCalled atomic.Bool

			var f *heartbeatFixture
			f = newHeartbeatFixture(t, "w-startup-expired-initial", false, 50*time.Millisecond, func(ctx context.Context, _ int32, wireID string, _ *eventParams) error {
				release := f.holdFrames()
				f.sendActive(wireID, map[string]any{"cursor": "c1", "truncated": true, "heartbeatMs": 5})
				<-ctx.Done()
				f.attempt1Canceled.Store(true)
				release()
				return ctx.Err()
			})

			rt := &eventRuntime{
				messages: make(chan string, 2),
				recallErr: func(_ string) error {
					recallCalled.Store(true)
					return nil
				},
			}
			_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
			synctest.Wait()

			require.ErrorContains(t, err, "confirmation timed out")
			assert.True(t, f.attempt1Canceled.Load())
			assert.False(t, recallCalled.Load(), "timeout drain must not confirm an attempt it already canceled")
			assertNoSubscriptions(t, f.events)
			assert.EqualValues(t, 1, f.attempts.Load())
		})
	})

	t.Run("on-time active and event queued during reconnect are drained on timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var deliveredMu sync.Mutex
			var delivered []string
			var deliveredBeforeAttempt3 int

			var f *heartbeatFixture
			f = newHeartbeatFixture(t, "w-reconnect-drain", false, 50*time.Millisecond, func(ctx context.Context, attempt int32, wireID string, _ *eventParams) error {
				switch attempt {
				case 1:
					f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 100})
					return errors.New("stream dropped")
				case 2:
					release := f.holdFrames()
					f.sendActive(wireID, map[string]any{"cursor": "c2", "heartbeatMs": 5})
					f.sendEvent(wireID, "e-reconnect", "c3", map[string]any{"ok": true})
					<-ctx.Done()
					release()
					return ctx.Err()
				case 3:
					deliveredMu.Lock()
					deliveredBeforeAttempt3 = len(delivered)
					deliveredMu.Unlock()
					f.sendActive(wireID, map[string]any{"cursor": "c3", "heartbeatMs": 100})
					return nil
				default:
					t.Errorf("unexpected extra attempt %d", attempt)
					return nil
				}
			})

			rt := &eventRuntime{
				messages: make(chan string, 4),
				recallErr: func(msg string) error {
					deliveredMu.Lock()
					defer deliveredMu.Unlock()
					delivered = append(delivered, msg)
					return nil
				},
			}
			_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
			require.NoError(t, err)

			// Attempt 1 fails -> 1s backoff -> Attempt 2 times out at +50ms -> backoff -> Attempt 3 finishes.
			advanceFakeClock(time.Second)
			advanceFakeClock(50 * time.Millisecond)
			advanceFakeClock(2 * time.Second)

			assertNoSubscriptions(t, f.events)
			assert.EqualValues(t, 3, f.attempts.Load())
			assert.Equal(t, 1, deliveredBeforeAttempt3)
			require.Len(t, delivered, 1)
			assert.Contains(t, delivered[0], `"eventId":"e-reconnect"`)
			assert.Equal(t, []string{"", "c1", "c3"}, f.cursors)
		})
	})

	t.Run("active right at the startup deadline is on time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sub := &eventSubscription{
				name:            "demo.message",
				wireID:          "w-boundary",
				messages:        make(chan *jsonrpc.Request, 1),
				startupDeadline: time.Now().Add(50 * time.Millisecond),
			}
			events := &eventClient{subscriptions: map[string]*eventSubscription{"event-1": sub}}

			advanceFakeClock(50 * time.Millisecond)
			events.receive(mustEventNotification(t, "notifications/events/active", "w-boundary", map[string]any{"cursor": "c1", "heartbeatMs": 5}))
			assert.Len(t, sub.messages, 1)

			_, activated, _ := events.tryExpireStream(sub, false, time.Minute, sub.startupDeadline)
			assert.True(t, activated)
		})
	})

	t.Run("tryExpireStream evaluates latest liveness and detaches atomically", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			events := &eventClient{subscriptions: make(map[string]*eventSubscription)}
			sub := &eventSubscription{
				name:            "demo.message",
				wireID:          "w-atomic",
				messages:        make(chan *jsonrpc.Request, 4),
				startupDeadline: time.Now().Add(time.Minute),
			}
			events.subscriptions["event-1"] = sub

			events.receive(mustEventNotification(t, "notifications/events/active", "w-atomic", map[string]any{"cursor": "c1", "heartbeatMs": 25}))
			advanceFakeClock(74 * time.Millisecond)

			expired, activated, remaining := events.tryExpireStream(sub, true, time.Minute, sub.startupDeadline)
			assert.False(t, expired)
			assert.True(t, activated)
			assert.Equal(t, time.Millisecond, remaining)
			assert.Equal(t, "w-atomic", sub.wireID)

			// A fresh heartbeat updates lastFrameAt before expiry and keeps the stream attached.
			events.receive(mustEventNotification(t, "notifications/events/heartbeat", "w-atomic", map[string]any{"cursor": "c2"}))
			advanceFakeClock(50 * time.Millisecond)
			expired, activated, remaining = events.tryExpireStream(sub, true, time.Minute, sub.startupDeadline)
			assert.False(t, expired)
			assert.True(t, activated)
			assert.Equal(t, 25*time.Millisecond, remaining)
			assert.Equal(t, "w-atomic", sub.wireID)

			// Once the 75ms window elapses, tryExpireStream detaches atomically so later frames are dropped.
			advanceFakeClock(25 * time.Millisecond)
			expired, activated, remaining = events.tryExpireStream(sub, true, time.Minute, sub.startupDeadline)
			assert.True(t, expired)
			assert.True(t, activated)
			assert.Zero(t, remaining)
			assert.Empty(t, sub.wireID)

			events.receive(mustEventNotification(t, "notifications/events/heartbeat", "w-atomic", map[string]any{"cursor": "c3"}))
			assert.Len(t, sub.messages, 2)
		})
	})
}

func TestEventStateMachineSlowRecallDoesNotTimeoutHealthyStream(t *testing.T) {
	t.Parallel()
	t.Run("heartbeats keep stream alive during blocked recall", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var f *heartbeatFixture
			f = newHeartbeatFixture(t, "w-recall", false, time.Minute, func(ctx context.Context, attempt int32, wireID string, _ *eventParams) error {
				switch attempt {
				case 1:
					f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 25})
					<-ctx.Done()
					f.attempt1Canceled.Store(true)
					return ctx.Err()
				case 2:
					f.sendActive(wireID, map[string]any{"cursor": "c5", "heartbeatMs": 25})
					return nil
				default:
					t.Errorf("unexpected extra attempt %d", attempt)
					return nil
				}
			})

			rt, recallStarted, releaseRecall := blockingRecallRuntime(nil)
			_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
			require.NoError(t, err)
			synctest.Wait()

			// Deliver an event whose Recall will block past the 75ms (3*25ms) deadline.
			f.sendEvent(f.wireID(1), "e1", "c2", map[string]any{"ok": true})
			<-recallStarted
			synctest.Wait()

			// While Recall is blocked for 100ms, heartbeats keep arriving every 25ms.
			advanceFakeClock(25 * time.Millisecond)
			f.sendHeartbeat(f.wireID(1), "c3")
			advanceFakeClock(25 * time.Millisecond)
			f.sendHeartbeat(f.wireID(1), "c4")
			advanceFakeClock(25 * time.Millisecond)
			f.sendHeartbeat(f.wireID(1), "c5")
			advanceFakeClock(25 * time.Millisecond)

			// Unblock Recall at t=100ms (25ms past the original 75ms deadline, 25ms after c5 arrived).
			close(releaseRecall)
			synctest.Wait()

			// Stream must remain healthy and drain queued heartbeats; deadline is t=75ms+75ms=150ms (50ms from now).
			assert.False(t, f.attempt1Canceled.Load())
			assert.EqualValues(t, 1, f.attempts.Load())

			advanceFakeClock(50*time.Millisecond - time.Millisecond)
			assert.False(t, f.attempt1Canceled.Load())

			advanceFakeClock(time.Millisecond)
			assert.True(t, f.attempt1Canceled.Load())

			advanceFakeClock(time.Second)

			assertNoSubscriptions(t, f.events)
			assert.EqualValues(t, 2, f.attempts.Load())
			assert.Equal(t, []string{"", "c5"}, f.cursors)
		})
	})

	t.Run("widening active renewal during blocked recall applies new grant", func(t *testing.T) {
		for range 16 {
			synctest.Test(t, func(t *testing.T) {
				var f *heartbeatFixture
				f = newHeartbeatFixture(t, "w-recall-widen", false, time.Minute, func(ctx context.Context, attempt int32, wireID string, _ *eventParams) error {
					switch attempt {
					case 1:
						f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 25})
						<-ctx.Done()
						f.attempt1Canceled.Store(true)
						return ctx.Err()
					case 2:
						f.sendActive(wireID, map[string]any{"cursor": "c3", "heartbeatMs": 1000})
						return nil
					default:
						t.Errorf("unexpected extra attempt %d", attempt)
						return nil
					}
				})

				rt, recallStarted, releaseRecall := blockingRecallRuntime(nil)
				_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
				require.NoError(t, err)
				synctest.Wait()

				// Deliver an event whose Recall blocks from t=0 to t=125ms.
				f.sendEvent(f.wireID(1), "e1", "c2", map[string]any{"ok": true})
				<-recallStarted
				synctest.Wait()

				// At t=25ms, a renewed active frame widens heartbeatMs to 1000ms (3s deadline -> t=3025ms).
				advanceFakeClock(25 * time.Millisecond)
				f.sendActive(f.wireID(1), map[string]any{"cursor": "c3", "heartbeatMs": 1000})

				// Advance to t=125ms: 100ms since renewal (> old 75ms deadline, << new 3000ms deadline).
				advanceFakeClock(100 * time.Millisecond)
				close(releaseRecall)
				synctest.Wait()

				// Even if select picks timerC before messages, the stream must stay healthy.
				require.False(t, f.attempt1Canceled.Load())
				require.EqualValues(t, 1, f.attempts.Load())

				// New deadline is t=25ms + 3000ms = t=3025ms (2900ms from now).
				advanceFakeClock(2900*time.Millisecond - time.Millisecond)
				assert.False(t, f.attempt1Canceled.Load())

				advanceFakeClock(time.Millisecond)
				assert.True(t, f.attempt1Canceled.Load())

				advanceFakeClock(time.Second)

				assertNoSubscriptions(t, f.events)
				assert.EqualValues(t, 2, f.attempts.Load())
				assert.Equal(t, []string{"", "c3"}, f.cursors)
			})
		}
	})
}

func TestEventStateMachineTimeoutDrainsQueuedNotifications(t *testing.T) {
	t.Parallel()
	t.Run("delivers queued event before reconnect after liveness deadline passes", func(t *testing.T) {
		for range 16 {
			synctest.Test(t, func(t *testing.T) {
				var deliveredMu sync.Mutex
				var delivered []string
				var deliveredBeforeAttempt2 int

				var f *heartbeatFixture
				f = newHeartbeatFixture(t, "w-drain", false, time.Minute, func(ctx context.Context, attempt int32, wireID string, _ *eventParams) error {
					switch attempt {
					case 1:
						f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 25})
						<-ctx.Done()
						f.attempt1Canceled.Store(true)
						return ctx.Err()
					case 2:
						deliveredMu.Lock()
						deliveredBeforeAttempt2 = len(delivered)
						deliveredMu.Unlock()
						f.sendActive(wireID, map[string]any{"cursor": "c4", "heartbeatMs": 25})
						return nil
					default:
						t.Errorf("unexpected extra attempt %d", attempt)
						return nil
					}
				})

				rt, recallStarted, releaseRecall := blockingRecallRuntime(func(_ int32, msg string) error {
					deliveredMu.Lock()
					defer deliveredMu.Unlock()
					delivered = append(delivered, msg)
					return nil
				})
				_, err := f.events.subscribe(t.Context(), nil, &eventParams{Name: "demo.message"}, "demo", rt)
				require.NoError(t, err)
				synctest.Wait()

				// Deliver e1 whose Recall blocks past the liveness deadline.
				f.sendEvent(f.wireID(1), "e1", "c2", map[string]any{"seq": 1})
				<-recallStarted
				synctest.Wait()

				// Queue a heartbeat and e2 while Recall is blocked, then let the 75ms deadline pass.
				advanceFakeClock(25 * time.Millisecond)
				f.sendHeartbeat(f.wireID(1), "c3")
				f.sendEvent(f.wireID(1), "e2", "c4", map[string]any{"seq": 2})
				advanceFakeClock(100 * time.Millisecond)

				close(releaseRecall)
				synctest.Wait()

				require.True(t, f.attempt1Canceled.Load())

				advanceFakeClock(time.Second)

				assertNoSubscriptions(t, f.events)
				assert.EqualValues(t, 2, f.attempts.Load())
				assert.Equal(t, 2, deliveredBeforeAttempt2)
				require.Len(t, delivered, 2)
				assert.Contains(t, delivered[0], `"eventId":"e1"`)
				assert.Contains(t, delivered[1], `"eventId":"e2"`)
				assert.Equal(t, []string{"", "c4"}, f.cursors)
			})
		}
	})

	t.Run("stops without advancing cursor past failed delivery during drain", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var f *heartbeatFixture
			f = newHeartbeatFixture(t, "w-drain-fail", false, time.Minute, func(ctx context.Context, attempt int32, wireID string, _ *eventParams) error {
				if attempt != 1 {
					t.Errorf("unexpected reconnect attempt %d after failed delivery", attempt)
					return nil
				}
				f.sendActive(wireID, map[string]any{"cursor": "c1", "heartbeatMs": 25})
				<-ctx.Done()
				return ctx.Err()
			})

			var recallCalls atomic.Int32
			rt, recallStarted, releaseRecall := blockingRecallRuntime(func(call int32, _ string) error {
				recallCalls.Store(call)
				switch call {
				case 1:
					return nil
				case 2:
					return errors.New("delivery failed")
				default:
					t.Errorf("unexpected recall after failed delivery")
					return nil
				}
			})
			params := &eventParams{Name: "demo.message"}
			_, err := f.events.subscribe(t.Context(), nil, params, "demo", rt)
			require.NoError(t, err)
			synctest.Wait()

			f.sendEvent(f.wireID(1), "e1", "c2", map[string]any{"seq": 1})
			<-recallStarted
			synctest.Wait()

			// Queue e2 (which will fail), e3, and a heartbeat, then let the deadline pass.
			advanceFakeClock(25 * time.Millisecond)
			f.sendEvent(f.wireID(1), "e2", "c3", map[string]any{"seq": 2})
			f.sendEvent(f.wireID(1), "e3", "c4", map[string]any{"seq": 3})
			f.sendHeartbeat(f.wireID(1), "c5")
			advanceFakeClock(100 * time.Millisecond)

			close(releaseRecall)
			synctest.Wait()

			advanceFakeClock(time.Second)

			assertNoSubscriptions(t, f.events)
			assert.EqualValues(t, 1, f.attempts.Load())
			assert.EqualValues(t, 2, recallCalls.Load())
			require.NotNil(t, params.Cursor)
			assert.Equal(t, "c2", *params.Cursor)
		})
	})
}

func TestStdioEventsIgnoreInvalidParamHeaderAnnotations(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	invalidDescriptor := eventDescriptor{
		Name:     "stdio.invalid.header",
		Delivery: []string{"push"},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"region": map[string]any{"type": "number", "x-mcp-header": "Bad Header"},
			},
		},
		PayloadSchema: map[string]any{"type": "object"},
	}

	events := &eventClient{
		subscriptions: make(map[string]*eventSubscription),
		httpHeaders:   false,
		listCall: func(_ context.Context, _ *gomcp.ClientSession) ([]eventDescriptor, error) {
			return []eventDescriptor{invalidDescriptor}, nil
		},
	}

	descriptors, err := events.discoverEvents(ctx, nil)
	require.NoError(t, err)
	require.Len(t, descriptors, 1)
	assert.Equal(t, "stdio.invalid.header", descriptors[0].Name)

	// Stdio prepareRequest strips local metadata and emits no HTTP parameter headers.
	sub := &eventSubscription{
		name:          "stdio.invalid.header",
		cancel:        cancel,
		messages:      make(chan *jsonrpc.Request, 1),
		paramBindings: []eventParamHeaderBinding{{path: []string{"region"}, header: "Region", valueType: "string"}},
	}
	events.subscriptions["event-1"] = sub
	msg, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":5,"method":"events/stream","params":{"name":"stdio.invalid.header","arguments":{"region":"us-east-1"},"_meta":{"docker-agent/eventSubscription":"event-1"}}}`))
	require.NoError(t, err)

	prepared, err := events.prepareRequest(msg)
	require.NoError(t, err)
	assert.Empty(t, prepared.paramHeaders)
	assert.Equal(t, "5", sub.wireID)
	wire, err := jsonrpc.EncodeMessage(prepared.msg)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), localSubscriptionMeta)
	assert.Contains(t, string(wire), `"region":"us-east-1"`)

	// Non-object arguments fail unmarshaling before discovery/sending, while null and {} are omitted on the wire.
	var bad eventParams
	require.ErrorContains(t, json.Unmarshal([]byte(`{"name":"stdio.invalid.header","arguments":[]}`), &bad), "JSON object")

	for _, omitted := range []string{`null`, `{}`} {
		omittedMsg, decodeErr := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":6,"method":"events/stream","params":{"name":"stdio.invalid.header","arguments":` + omitted + `,"_meta":{"docker-agent/eventSubscription":"event-1"}}}`))
		require.NoError(t, decodeErr)
		omittedPrepared, prepErr := events.prepareRequest(omittedMsg)
		require.NoError(t, prepErr)
		omittedWire, encErr := jsonrpc.EncodeMessage(omittedPrepared.msg)
		require.NoError(t, encErr)
		assert.NotContains(t, string(omittedWire), `"arguments"`)
	}
}

var _ io.Closer = (*eventConnection)(nil)
