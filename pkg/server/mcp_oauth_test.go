package server

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/config"
	"github.com/docker/docker-agent/pkg/config/sources"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
	"github.com/docker/docker-agent/pkg/tools/mcp"
)

// httpPostStatus is a slim variant of httpDo that sends a POST request and
// exposes the response status code. The standard helper assumes 2xx and only
// returns the body; these tests assert on 4xx, so they need direct access to
// the status.
func httpPostStatus(t *testing.T, ctx context.Context, socketPath, path string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://_"+path, http.NoBody)
	require.NoError(t, err)
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", strings.TrimPrefix(socketPath, "unix://"))
			},
		},
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	return resp.StatusCode
}

func startServerBare(t *testing.T, ctx context.Context) string {
	t.Helper()
	var store mockStore
	runConfig := config.RuntimeConfig{}
	agentSources, err := sources.ResolveSources(t.TempDir(), nil)
	require.NoError(t, err)
	srv, err := New(ctx, store, &runConfig, 0, agentSources, "", 0)
	require.NoError(t, err)

	socketPath := "unix://" + filepath.Join(t.TempDir(), "sock")
	ln, err := Listen(ctx, socketPath)
	require.NoError(t, err)
	go func() { <-ctx.Done(); _ = ln.Close() }()
	go func() { _ = srv.Serve(ctx, ln) }()
	return socketPath
}

// The happy path (waiter registered, callback delivered) is covered end
// to end in TestUnmanagedOAuthFlow_DriveFlow_AcceptsDirectCallback in
// pkg/tools/mcp. The server-side tests here focus on the input
// validation and the 404 response shape so the embedder's HTTP client
// can rely on it.

// Short test names because the macOS unix-socket path limit (104 bytes)
// includes t.TempDir() which embeds the test name.

func TestMcpOAuthCb_Unknown(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lnPath := startServerBare(t, ctx)

	status := httpPostStatus(t, ctx, lnPath,
		"/api/mcp-oauth/callback?state=unknown-state&code=abc")
	assert.Equal(t, http.StatusNotFound, status)
}

func TestMcpOAuthCb_NoState(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lnPath := startServerBare(t, ctx)

	status := httpPostStatus(t, ctx, lnPath,
		"/api/mcp-oauth/callback?code=abc")
	assert.Equal(t, http.StatusBadRequest, status)
}

func TestMcpOAuthCb_NoCode(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lnPath := startServerBare(t, ctx)

	status := httpPostStatus(t, ctx, lnPath,
		"/api/mcp-oauth/callback?state=some-state")
	assert.Equal(t, http.StatusBadRequest, status)
}

func TestMcpOAuthCb_DupIss(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lnPath := startServerBare(t, ctx)

	status := httpPostStatus(t, ctx, lnPath,
		"/api/mcp-oauth/callback?state=some-state&code=abc&iss=https://a.example&iss=https://b.example")
	assert.Equal(t, http.StatusBadRequest, status)
}

func TestMcpOAuthCb_BadQuery(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lnPath := startServerBare(t, ctx)

	status := httpPostStatus(t, ctx, lnPath,
		"/api/mcp-oauth/callback?state=some-state&code=abc&iss=%ZZ")
	assert.Equal(t, http.StatusBadRequest, status)
}

func TestMcpOAuthCb_IssRelay(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	var store mockStore
	runConfig := config.RuntimeConfig{}
	agentSources, err := sources.ResolveSources(t.TempDir(), nil)
	require.NoError(t, err)
	srv, err := New(ctx, store, &runConfig, 0, agentSources, "", 0)
	require.NoError(t, err)

	delivered := make(chan mcp.PendingOAuthCallback, 3)
	srv.deliverOAuthCallback = func(state string, cb mcp.PendingOAuthCallback) error {
		if state != "live-state" {
			return mcp.ErrPendingOAuthNoWaiter
		}
		delivered <- cb
		return nil
	}

	socketPath := "unix://" + filepath.Join(t.TempDir(), "sock")
	ln, err := Listen(ctx, socketPath)
	require.NoError(t, err)
	go func() { <-ctx.Done(); _ = ln.Close() }()
	go func() { _ = srv.Serve(ctx, ln) }()

	recvDelivered := func() mcp.PendingOAuthCallback {
		t.Helper()
		select {
		case cb := <-delivered:
			return cb
		default:
			t.Fatal("expected callback delivery before HTTP response")
			return mcp.PendingOAuthCallback{}
		}
	}

	status := httpPostStatus(t, ctx, socketPath,
		"/api/mcp-oauth/callback?state=live-state&code=abc&iss=https%3A%2F%2Fauth.example.com%2Fteam%252Fblue")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, mcp.PendingOAuthCallback{
		Code:      "abc",
		Issuer:    "https://auth.example.com/team%2Fblue",
		HasIssuer: true,
	}, recvDelivered())

	status = httpPostStatus(t, ctx, socketPath,
		"/api/mcp-oauth/callback?state=live-state&code=abc&iss=")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, mcp.PendingOAuthCallback{
		Code:      "abc",
		Issuer:    "",
		HasIssuer: true,
	}, recvDelivered())

	status = httpPostStatus(t, ctx, socketPath,
		"/api/mcp-oauth/callback?state=live-state&code=abc")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, mcp.PendingOAuthCallback{
		Code:      "abc",
		Issuer:    "",
		HasIssuer: false,
	}, recvDelivered())
}

type tokenExchangingElicitationRuntime struct {
	elicitationRecordingRuntime

	tokenURL   string
	httpClient *http.Client
}

func (r *tokenExchangingElicitationRuntime) ResumeElicitation(ctx context.Context, action tools.ElicitationAction, content map[string]any, elicitationID ...string) error {
	if err := r.elicitationRecordingRuntime.ResumeElicitation(ctx, action, content, elicitationID...); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.tokenURL, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func TestElicitationEndpoint_RejectsDuplicateIssBeforeTokenExchange(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	var tokenHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer tokenSrv.Close()

	sess := session.New()
	rt := &tokenExchangingElicitationRuntime{
		tokenURL:   tokenSrv.URL + "/token",
		httpClient: tokenSrv.Client(),
	}
	sm := newTestSessionManager(t, sess, rt)
	srv := NewWithManager(sm, "")

	post := func(rawBody string) int {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sessions/"+sess.ID+"/elicitation", bytes.NewBufferString(rawBody))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.e.ServeHTTP(rec, req)
		return rec.Code
	}

	// Duplicate iss member where the last value matches the valid issuer must still be rejected.
	status := post(`{"action":"accept","content":{"code":"ok","state":"s1","iss":"https://evil.example","iss":"` + tokenSrv.URL + `"}}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Zero(t, tokenHits.Load(), "duplicate iss must be rejected before token exchange")
	assert.Empty(t, rt.recordedCalls())

	// Duplicate content member must also be rejected before collapsing.
	status = post(`{"action":"accept","content":{"iss":"https://evil.example"},"content":{"code":"ok","state":"s1","iss":"` + tokenSrv.URL + `"}}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Zero(t, tokenHits.Load(), "duplicate content must be rejected before token exchange")
	assert.Empty(t, rt.recordedCalls())

	// Single iss member succeeds and reaches the runtime.
	status = post(`{"action":"accept","content":{"code":"ok","state":"s1","iss":"` + tokenSrv.URL + `"}}`)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, int32(1), tokenHits.Load())
	assert.Len(t, rt.recordedCalls(), 1)
}
