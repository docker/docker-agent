package acp

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
)

// steeringRuntime models the runtime's steer queue: a run reads it when it
// starts and before it stops.
type steeringRuntime struct {
	fakeRuntime

	started chan int
	release chan struct{}

	mu      sync.Mutex
	calls   int
	queue   []runtime.QueuedMessage
	drained [][]string
}

func newSteeringRuntime() *steeringRuntime {
	return &steeringRuntime{started: make(chan int, 8), release: make(chan struct{})}
}

func (r *steeringRuntime) RunStream(ctx context.Context, sess *session.Session) <-chan runtime.Event {
	r.mu.Lock()
	r.calls++
	call := r.calls
	r.drained = append(r.drained, r.drainLocked(sess))
	r.mu.Unlock()
	r.started <- call
	ch := make(chan runtime.Event)
	go func() {
		defer close(ch)
		select {
		case <-r.release:
			r.mu.Lock()
			defer r.mu.Unlock()
			r.drained[call-1] = append(r.drained[call-1], r.drainLocked(sess)...)
		case <-ctx.Done():
		}
	}()
	return ch
}

func (r *steeringRuntime) drainLocked(sess *session.Session) []string {
	var contents []string
	for _, msg := range r.queue {
		contents = append(contents, msg.Content)
		sess.AddMessage(session.UserMessage(msg.Content))
	}
	r.queue = nil
	return contents
}

func (r *steeringRuntime) Steer(_ context.Context, msg runtime.QueuedMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = append(r.queue, msg)
	return nil
}

func (r *steeringRuntime) runs() (int, [][]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, slices.Clone(r.drained)
}

func steer(t *testing.T, a *Agent, text string, meta map[string]any) (steerResponse, error) {
	t.Helper()
	params := map[string]any{"sessionId": testSessionID, "prompt": []acpsdk.ContentBlock{acpsdk.TextBlock(text)}}
	if meta != nil {
		params["_meta"] = meta
	}
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	resp, err := a.HandleExtensionMethod(t.Context(), steeringMethod, raw)
	if err != nil {
		return steerResponse{}, err
	}
	return resp.(steerResponse), nil
}

func TestInitializeAdvertisesSteering(t *testing.T) {
	t.Parallel()
	a := clientMCPAgent(t)
	a.team = nil
	a.agentSource = config.NewBytesSource("test", nil)
	response, err := a.Initialize(t.Context(), acpsdk.InitializeRequest{})
	require.NoError(t, err)
	wire, err := json.Marshal(response)
	require.NoError(t, err)
	assert.Contains(t, string(wire), `"_meta":{"steering":{"supported":true}}`)
}

func TestSteerRejectsInvalidRequests(t *testing.T) {
	t.Parallel()
	a, _, _ := newPromptTestAgent(t, newSteeringRuntime())

	for params, code := range map[string]int{
		`{"prompt":[{"type":"text","text":"x"}]}`:                                            -32602,
		`{"sessionId":"` + testSessionID + `","prompt":[]}`:                                  -32602,
		`{"sessionId":"missing","prompt":[{"type":"text","text":"x"}]}`:                      -32002,
		`{"sessionId":"` + testSessionID + `","prompt":[{"type":"text","text":"/compact"}]}`: -32602,
	} {
		_, err := a.HandleExtensionMethod(t.Context(), steeringMethod, json.RawMessage(params))
		var rpcErr *acpsdk.RequestError
		require.ErrorAs(t, err, &rpcErr, params)
		assert.Equal(t, code, rpcErr.Code, params)
	}
}

func TestSteerInjectsIntoRunningTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rt := newSteeringRuntime()
		a, sess, _ := newPromptTestAgent(t, rt)

		done := promptAsync(a, t.Context(), promptRequest("first"))
		<-rt.started
		resp, err := steer(t, a, "also this", nil)
		require.NoError(t, err)
		assert.Equal(t, steerResponse{Outcome: steerInjected}, resp)

		close(rt.release)
		result := <-done
		require.NoError(t, result.err)
		assert.Equal(t, acpsdk.StopReasonEndTurn, result.response.StopReason)
		calls, drained := rt.runs()
		assert.Equal(t, 1, calls)
		assert.Equal(t, [][]string{{"also this"}}, drained)
		assert.Equal(t, []string{"first", "also this"}, sessionUserMessages(sess.sess))
	})
}

func TestSteerWhileIdleStartsTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rt := newSteeringRuntime()
		a, sess, _ := newPromptTestAgent(t, rt)

		resp, err := steer(t, a, "hello", nil)
		require.NoError(t, err)
		assert.Equal(t, steerResponse{Outcome: steerStartedNewTurn}, resp)
		<-rt.started

		resp, err = steer(t, a, "more", nil)
		require.NoError(t, err)
		assert.Equal(t, steerInjected, resp.Outcome, "the started turn takes later steers")

		close(rt.release)
		synctest.Wait()
		assert.Equal(t, []string{"hello", "more"}, sessionUserMessages(sess.sess))
	})
}

func TestSteerWhileIdleWithPromptRequired(t *testing.T) {
	t.Parallel()
	rt := newSteeringRuntime()
	a, sess, _ := newPromptTestAgent(t, rt)

	resp, err := steer(t, a, "hello", map[string]any{"steering": map[string]any{"idleBehavior": "promptRequired"}})
	require.NoError(t, err)
	assert.Equal(t, steerResponse{Outcome: steerPromptRequired, Reason: "noRunningTurn"}, resp)
	calls, _ := rt.runs()
	assert.Zero(t, calls)
	assert.Empty(t, sessionUserMessages(sess.sess))
}
