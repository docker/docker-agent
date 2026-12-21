package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testWSServerCapture starts a test WebSocket server that captures each
// response.create message into the returned slice and replies with the
// given canned events.
func testWSServerCapture(t *testing.T, events []map[string]any) (*httptest.Server, *[]map[string]json.RawMessage) {
	t.Helper()

	var captured []map[string]json.RawMessage

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("WebSocket upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		for {
			// Read a response.create message.
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}

			var createMsg map[string]json.RawMessage
			if err := json.Unmarshal(data, &createMsg); err != nil {
				t.Errorf("Failed to unmarshal response.create: %v", err)
				return
			}
			captured = append(captured, createMsg)

			// Send events.
			for _, event := range events {
				eventData, _ := json.Marshal(event)
				if err := conn.WriteMessage(websocket.TextMessage, eventData); err != nil {
					return
				}
			}
		}
	}))

	return srv, &captured
}

func completedEvent(responseID string) map[string]any {
	return map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     responseID,
			"output": []any{},
			"usage": map[string]any{
				"input_tokens":  5,
				"output_tokens": 1,
				"total_tokens":  6,
				"input_tokens_details": map[string]any{
					"cached_tokens": 0,
				},
				"output_tokens_details": map[string]any{
					"reasoning_tokens": 0,
				},
			},
		},
	}
}

func TestWSPool_InjectsPreviousResponseID(t *testing.T) {
	t.Parallel()

	events := []map[string]any{
		completedEvent("resp_first"),
	}

	srv, captured := testWSServerCapture(t, events)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	pool := newWSPool(wsURL, func(_ context.Context) (http.Header, error) {
		return http.Header{}, nil
	})
	defer pool.Close()

	ctx := t.Context()

	// --- First request: no previous_response_id should be set.
	stream1, err := pool.Stream(ctx, defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream1)

	// After draining, the pool should have captured the response ID.
	assert.Equal(t, "resp_first", pool.lastResponseID)

	// --- Second request: the pool should inject previous_response_id automatically.
	// Change events for the second request to return a different ID.
	// (The server always sends the same events we initialized, so we verify
	// the injection from the captured request.)
	stream2, err := pool.Stream(ctx, defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream2)

	// Verify captured messages.
	require.Len(t, *captured, 2)

	// First request: no previous_response_id.
	assertPreviousResponseID(t, (*captured)[0], "")

	// Second request: pool injects the ID from the first response.
	assertPreviousResponseID(t, (*captured)[1], "resp_first")
}

func TestWSPool_CallerPreviousResponseIDNotOverwritten(t *testing.T) {
	t.Parallel()

	events := []map[string]any{
		completedEvent("resp_pool"),
	}

	srv, captured := testWSServerCapture(t, events)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	pool := newWSPool(wsURL, func(_ context.Context) (http.Header, error) {
		return http.Header{}, nil
	})
	defer pool.Close()

	ctx := t.Context()

	// First request — populate lastResponseID.
	stream1, err := pool.Stream(ctx, defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream1)

	assert.Equal(t, "resp_pool", pool.lastResponseID)

	// Second request with caller-provided previous_response_id.
	params := defaultTestParams()
	params.PreviousResponseID = param.NewOpt("caller_resp_999")

	stream2, err := pool.Stream(ctx, params)
	require.NoError(t, err)
	drainStream(t, stream2)

	require.Len(t, *captured, 2)

	// The caller's ID must NOT be overwritten by the pool.
	assertPreviousResponseID(t, (*captured)[1], "caller_resp_999")
}

func TestWSPool_LastResponseIDSurvivesReconnect(t *testing.T) {
	t.Parallel()

	events := []map[string]any{
		completedEvent("resp_survive"),
	}

	srv, captured := testWSServerCapture(t, events)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	pool := newWSPool(wsURL, func(_ context.Context) (http.Header, error) {
		return http.Header{}, nil
	})
	defer pool.Close()

	ctx := t.Context()

	// First request.
	stream1, err := pool.Stream(ctx, defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream1)

	assert.Equal(t, "resp_survive", pool.lastResponseID)

	// Force a reconnect by closing the pooled connection.
	pool.Close()

	// Second request after reconnection.
	stream2, err := pool.Stream(ctx, defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream2)

	require.Len(t, *captured, 2)

	// The lastResponseID should survive the reconnect.
	assertPreviousResponseID(t, (*captured)[1], "resp_survive")
}

// drainStream reads all events from a responseEventStream until exhausted.
func drainStream(t *testing.T, stream responseEventStream) {
	t.Helper()
	for stream.Next() {
		// consume
	}
	require.NoError(t, stream.Err())
	require.NoError(t, stream.Close())
}

// assertPreviousResponseID checks that the captured response.create message
// contains (or omits) the expected previous_response_id.
func assertPreviousResponseID(t *testing.T, msg map[string]json.RawMessage, expected string) {
	t.Helper()

	raw, ok := msg["previous_response_id"]
	if expected == "" {
		// Either absent or null.
		if ok {
			assert.JSONEq(t, "null", string(raw),
				"expected previous_response_id to be absent or null")
		}
		return
	}

	require.True(t, ok, "expected previous_response_id in request")
	var got string
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, expected, got)
}

func TestWSPool_ExplicitNullPreventsHistoryChaining(t *testing.T) {
	t.Parallel()
	srv, captured := testWSServerCapture(t, []map[string]any{completedEvent("resp_previous")})
	defer srv.Close()
	pool := newWSPool(httpToWSURL(srv.URL), func(context.Context) (http.Header, error) { return http.Header{}, nil })
	defer pool.Close()
	stream, err := pool.Stream(t.Context(), defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream)
	params := defaultTestParams()
	params.PreviousResponseID = param.Null[string]()
	stream, err = pool.Stream(t.Context(), params)
	require.NoError(t, err)
	drainStream(t, stream)
	require.Len(t, *captured, 2)
	assert.JSONEq(t, `null`, string((*captured)[1]["previous_response_id"]))
}

func TestWSPool_ReauthInvalidatesIdleConnectionAndLastResponseID(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		dialHeaders     []http.Header
		capturedByModel = make(map[string]map[string]json.RawMessage)
	)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		dialHeaders = append(dialHeaders, r.Header.Clone())
		mu.Unlock()

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("WebSocket upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var msg map[string]json.RawMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				t.Errorf("Failed to unmarshal response.create: %v", err)
				return
			}
			var model string
			if err := json.Unmarshal(msg["model"], &model); err != nil {
				t.Errorf("Failed to unmarshal model: %v", err)
				return
			}
			mu.Lock()
			capturedByModel[model] = msg
			mu.Unlock()

			eventData, _ := json.Marshal(completedEvent("resp_" + model))
			if err := conn.WriteMessage(websocket.TextMessage, eventData); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	var token atomic.Value
	token.Store("token-first")

	pool := newWSPool(httpToWSURL(srv.URL), func(context.Context) (http.Header, error) {
		return http.Header{
			"Authorization": {"Bearer " + token.Load().(string)},
		}, nil
	})
	defer pool.Close()

	streamWithID := func(id string) responseEventStream {
		t.Helper()
		params := defaultTestParams()
		params.Model = id
		stream, err := pool.Stream(t.Context(), params)
		require.NoError(t, err)
		return stream
	}

	// Request 1 dials with token-first.
	drainStream(t, streamWithID("req1"))

	// Request 2 with unchanged token reuses the idle connection and chains previous_response_id.
	drainStream(t, streamWithID("req2"))

	// Start request 3 with token-first and hold it open while credentials change.
	stream3 := streamWithID("req3")

	// Simulate re-login switching to a new token/account.
	token.Store("token-second")

	// Request 4 must dial a fresh connection with token-second and must not carry over
	// previous_response_id from token-first.
	drainStream(t, streamWithID("req4"))

	// Finishing the stale in-flight stream from token-first must not clobber
	// lastResponseID or place its old-account connection back into the idle slot.
	drainStream(t, stream3)

	// Request 5 with token-second reuses req4's connection (no third dial) and
	// chains req4's response ID rather than req3's stale response ID.
	drainStream(t, streamWithID("req5"))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, dialHeaders, 2, "re-login must dial a new connection and reuse within each auth generation")
	assert.Equal(t, "Bearer token-first", dialHeaders[0].Get("Authorization"))
	assert.Equal(t, "Bearer token-second", dialHeaders[1].Get("Authorization"))

	require.Len(t, capturedByModel, 5)
	assertPreviousResponseID(t, capturedByModel["req1"], "")
	assertPreviousResponseID(t, capturedByModel["req2"], "resp_req1")
	assertPreviousResponseID(t, capturedByModel["req3"], "resp_req2")
	assertPreviousResponseID(t, capturedByModel["req4"], "")
	assertPreviousResponseID(t, capturedByModel["req5"], "resp_req4")
}

func TestWSPool_HeaderErrorClosesIdleConnection(t *testing.T) {
	t.Parallel()

	srv, _ := testWSServerCapture(t, []map[string]any{completedEvent("resp_1")})
	defer srv.Close()

	var failAuth atomic.Bool
	pool := newWSPool(httpToWSURL(srv.URL), func(context.Context) (http.Header, error) {
		if failAuth.Load() {
			return nil, errors.New("not signed in")
		}
		return http.Header{"Authorization": {"Bearer active-token"}}, nil
	})
	defer pool.Close()

	stream, err := pool.Stream(t.Context(), defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream)

	failAuth.Store(true)
	_, err = pool.Stream(t.Context(), defaultTestParams())
	require.ErrorContains(t, err, "not signed in")

	pool.mu.Lock()
	defer pool.mu.Unlock()
	assert.Nil(t, pool.conn, "idle connection must be closed when header resolution fails")
}

func TestWSPool_CloseWhileResolvingHeaders(t *testing.T) {
	t.Parallel()

	srv, captured := testWSServerCapture(t, []map[string]any{completedEvent("resp_reconnected")})
	defer srv.Close()
	started := make(chan struct{})
	resume := make(chan struct{})
	var calls atomic.Int32
	pool := newWSPool(httpToWSURL(srv.URL), func(ctx context.Context) (http.Header, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nil, nil
	})
	defer pool.Close()

	firstErr := make(chan error, 1)
	go func() {
		stream, err := pool.Stream(t.Context(), defaultTestParams())
		if stream != nil {
			_ = stream.Close()
		}
		firstErr <- err
	}()
	<-started
	pool.Close()
	close(resume)
	require.ErrorContains(t, <-firstErr, "closed during header resolution")

	stream, err := pool.Stream(t.Context(), defaultTestParams())
	require.NoError(t, err)
	drainStream(t, stream)
	require.Len(t, *captured, 1)
}

func TestWSPool_DelayedOldHeadersCannotReplaceNewAuth(t *testing.T) {
	t.Parallel()
	srv, _ := testWSServerCapture(t, []map[string]any{completedEvent("resp")})
	defer srv.Close()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var lookups atomic.Int32
	pool := newWSPool(httpToWSURL(srv.URL), func(context.Context) (http.Header, error) {
		if lookups.Add(1) == 1 {
			close(started)
			<-release
			return http.Header{"Authorization": {"Bearer old"}}, nil
		}
		return http.Header{"Authorization": {"Bearer new"}}, nil
	})
	defer pool.Close()

	type result struct {
		stream responseEventStream
		err    error
	}
	delayed := make(chan result, 1)
	go func() {
		stream, err := pool.Stream(t.Context(), defaultTestParams())
		delayed <- result{stream: stream, err: err}
	}()
	<-started
	next, err := pool.Stream(t.Context(), defaultTestParams())
	require.NoError(t, err)
	drainStream(t, next)
	unblock()

	first := <-delayed
	require.NoError(t, first.err)
	drainStream(t, first.stream)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	require.NotNil(t, pool.conn)
	assert.Equal(t, "Bearer new", pool.conn.headers.Get("Authorization"))
	assert.EqualValues(t, 3, lookups.Load())
}
