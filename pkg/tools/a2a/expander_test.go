package a2a

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	goa2a "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/js"
)

type recordingHeaderExpander struct{ calls int }

func (e *recordingHeaderExpander) ExpandMap(ctx context.Context, values map[string]string) map[string]string {
	e.calls++
	return map[string]string{"Authorization": "resolved"}
}

func TestNilExpander(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		expander headerExpander
	}{
		{"nil", nil}, {"typed nil", (*js.Expander)(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expander := NewToolset("test", "https://example.com", nil, WithExpander(tc.expander)).expander
			assert.Nil(t, expander.ExpandMap(t.Context(), nil))
			t.Run("nonempty map", func(t *testing.T) {
				if runtime.GOOS == "windows" {
					t.Skip("recovered hardware faults can corrupt memory on Windows: golang/go#81238")
				}
				assert.Panics(t, func() { expander.ExpandMap(t.Context(), map[string]string{}) })
			})
		})
	}
}

func TestHeaderExpanderAtStart(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(a2asrv.NewJSONRPCHandler(a2asrv.NewHandler(testV1Executor{})))
	t.Cleanup(server.Close)
	expander := &recordingHeaderExpander{}
	cardServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(testV1Card(goa2a.NewAgentInterface(server.URL, goa2a.TransportProtocolJSONRPC)))
	}))
	t.Cleanup(cardServer.Close)
	tool := NewToolset("test", cardServer.URL, map[string]string{"Authorization": "template"}, WithExpander(expander), WithAllowPrivateIPs(true))
	assert.Zero(t, expander.calls)
	require.NoError(t, tool.Start(t.Context()))
	assert.Equal(t, 1, expander.calls)
	require.NoError(t, tool.Stop(t.Context()))
}
