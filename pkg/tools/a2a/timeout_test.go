package a2a

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	goa2a "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tools"
)

func TestTimeoutLimitsSilenceNotTheWholeAnswer(t *testing.T) {
	t.Parallel()

	// Real time: long enough for a loaded machine to keep the stream active.
	const timeout = time.Second

	var silent atomic.Bool
	err := callAgent(t, timeout, func(w http.ResponseWriter, r *http.Request) {
		ticker := time.NewTicker(timeout / 20)
		defer ticker.Stop()
		for range 25 {
			_, _ = io.WriteString(w, ": keep-alive\n\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-ticker.C:
			case <-r.Context().Done():
				return
			}
		}
		silent.Store(true)
		<-r.Context().Done()
	})
	require.EqualError(t, err, "A2A call failed: no data from the agent for 1s")
	assert.True(t, silent.Load(), "the call was cut while the agent was sending")
}

func TestAnswerSizeIsLimited(t *testing.T) {
	t.Parallel()

	comment := ": " + strings.Repeat("x", 64<<10) + "\n\n"
	err := callAgent(t, 10*time.Second, func(w http.ResponseWriter, _ *http.Request) {
		for {
			if _, err := io.WriteString(w, comment); err != nil {
				return
			}
		}
	})
	require.EqualError(t, err, "A2A call failed: the agent sent more than 10 MB")
}

// callAgent calls a tool of an agent that answers with invoke.
func callAgent(t *testing.T, timeout time.Duration, invoke http.HandlerFunc) error {
	t.Helper()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	card := testV1Card(goa2a.NewAgentInterface(server.URL+"/invoke", goa2a.TransportProtocolJSONRPC))
	mux.Handle(a2asrv.WellKnownAgentCardPath, a2asrv.NewStaticAgentCardHandler(card))
	mux.HandleFunc("/invoke", func(w http.ResponseWriter, r *http.Request) {
		// The server notices a disconnection only once the request body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		invoke(w, r)
	})

	toolSet := NewToolset("test", server.URL, nil, WithAllowPrivateIPs(true), WithTimeout(timeout))
	require.NoError(t, toolSet.Start(t.Context()))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := toolSet.createHandler()(ctx, tools.ToolCall{Function: tools.FunctionCall{Arguments: `{"message":"hello"}`}}, tools.NopRuntime{})
	return err
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSilenceExcludesTimeSpentByTheCaller(t *testing.T) {
	t.Parallel()

	for _, timeout := range []time.Duration{0, time.Second} {
		synctest.Test(t, func(t *testing.T) {
			var sent *http.Request
			transport := &silenceTransport{timeout: timeout, base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				sent = req
				return &http.Response{Body: io.NopCloser(strings.NewReader("answer"))}, nil
			})}
			resp, err := transport.RoundTrip(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", http.NoBody))
			require.NoError(t, err)
			defer resp.Body.Close()

			_, err = resp.Body.Read(make([]byte, 1))
			require.NoError(t, err)
			<-time.After(time.Minute)
			require.NoError(t, sent.Context().Err())
		})
	}
}
