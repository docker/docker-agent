package pushsender

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

func statusEvent(state a2a.TaskState) a2a.Event {
	return &a2a.TaskStatusUpdateEvent{TaskID: "t1", ContextID: "ctx", Status: a2a.TaskStatus{State: state}}
}

func closeSender(t *testing.T, s *Sender) {
	t.Helper()
	require.NoError(t, s.Close(t.Context()))
}

func TestDeliversInOrderWithHeaders(t *testing.T) {
	t.Parallel()

	type hit struct {
		header http.Header
		state  a2a.TaskState
	}
	hits := make(chan hit, 8)
	webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var sr a2a.StreamResponse
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
			return
		}
		ev, _ := sr.Event.(*a2a.TaskStatusUpdateEvent)
		if !assert.NotNil(t, ev) {
			return
		}
		hits <- hit{header: r.Header.Clone(), state: ev.Status.State}
	}))
	t.Cleanup(webhook.Close)

	s := New(Config{AllowPrivateNetworks: true})
	cfg := &a2a.PushConfig{
		ID: "c1", TaskID: "t1", URL: webhook.URL, Token: "tok",
		Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "cred"},
	}
	for _, state := range []a2a.TaskState{a2a.TaskStateSubmitted, a2a.TaskStateWorking, a2a.TaskStateCompleted} {
		require.NoError(t, s.SendPush(t.Context(), cfg, statusEvent(state)))
	}
	closeSender(t, s)

	close(hits)
	var states []a2a.TaskState
	for h := range hits {
		assert.Equal(t, "tok", h.header.Get("A2A-Notification-Token"))
		assert.Equal(t, "Bearer cred", h.header.Get("Authorization"))
		assert.Equal(t, "application/json", h.header.Get("Content-Type"))
		states = append(states, h.state)
	}
	assert.Equal(t, []a2a.TaskState{a2a.TaskStateSubmitted, a2a.TaskStateWorking, a2a.TaskStateCompleted}, states)
}

func TestSendPushDoesNotBlockOnSlowWebhook(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var delivered atomic.Int32
	webhook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
		delivered.Add(1)
	}))
	t.Cleanup(webhook.Close)

	s := New(Config{AllowPrivateNetworks: true, Timeout: 30 * time.Second})
	cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL}

	start := time.Now()
	for range 3 {
		require.NoError(t, s.SendPush(t.Context(), cfg, statusEvent(a2a.TaskStateWorking)))
	}
	assert.Less(t, time.Since(start), time.Second, "SendPush must not wait for the webhook")
	assert.Zero(t, delivered.Load())

	close(release)
	closeSender(t, s)
	assert.Equal(t, int32(3), delivered.Load())
}

func TestQueueFullDropsAndLogs(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	webhook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(webhook.Close)

	logger, logs := testLogger()
	s := New(Config{AllowPrivateNetworks: true, QueueSize: 1, Logger: logger})
	cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL + "/hook?sig=secret"}
	for range 3 {
		require.NoError(t, s.SendPush(t.Context(), cfg, statusEvent(a2a.TaskStateWorking)))
	}
	close(release)
	closeSender(t, s)

	assert.Contains(t, logs.String(), "queue full")
	assert.NotContains(t, logs.String(), "secret")
}

func TestQueueFullKeepsFinalEvents(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	received := make(chan string, 32)
	webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-release
		var sr a2a.StreamResponse
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
			return
		}
		kind := "artifact"
		if ev, ok := sr.Event.(*a2a.TaskStatusUpdateEvent); ok {
			kind = string(ev.Status.State)
		}
		received <- kind
	}))
	t.Cleanup(webhook.Close)

	logger, logs := testLogger()
	s := New(Config{AllowPrivateNetworks: true, QueueSize: 2, Logger: logger})
	cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL}
	for range 10 {
		artifact := &a2a.TaskArtifactUpdateEvent{TaskID: "t1", ContextID: "ctx", Artifact: &a2a.Artifact{ID: "a1"}}
		require.NoError(t, s.SendPush(t.Context(), cfg, artifact))
	}
	for _, state := range []a2a.TaskState{a2a.TaskStateInputRequired, a2a.TaskStateFailed, a2a.TaskStateCompleted} {
		require.NoError(t, s.SendPush(t.Context(), cfg, statusEvent(state)))
	}
	close(release)
	closeSender(t, s)
	close(received)

	var kinds []string
	for k := range received {
		kinds = append(kinds, k)
	}
	assert.Contains(t, logs.String(), "queue full")
	require.GreaterOrEqual(t, len(kinds), 3)
	assert.Equal(t, []string{
		string(a2a.TaskStateInputRequired), string(a2a.TaskStateFailed), string(a2a.TaskStateCompleted),
	}, kinds[len(kinds)-3:], "final events must survive backpressure, in order")
}

// The guard must check the webhook itself: through a proxy, the dial-time IP
// check would only see the proxy address.
func TestGuardedSenderBypassesProxy(t *testing.T) {
	t.Parallel()

	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)

	// Let the loopback proxy through so only the destination check can block.
	allowLoopback := func(ip netip.Addr) bool { return !ip.IsLoopback() && isBlockedIP(ip) }
	privateTarget := &delivery{config: a2a.PushConfig{URL: "http://10.0.0.1:9/hook"}, body: []byte("{}")}

	guarded := New(Config{Timeout: 2 * time.Second, proxy: http.ProxyURL(proxyURL), blocked: allowLoopback})
	t.Cleanup(func() { _ = guarded.Close(t.Context()) })
	err = guarded.deliver(t.Context(), privateTarget)
	require.ErrorIs(t, err, errBlockedTarget)
	assert.Zero(t, proxied.Load(), "guarded delivery must not go through a proxy")

	open := New(Config{AllowPrivateNetworks: true, proxy: http.ProxyURL(proxyURL)})
	t.Cleanup(func() { _ = open.Close(t.Context()) })
	require.NoError(t, open.deliver(t.Context(), privateTarget))
	assert.Equal(t, int32(1), proxied.Load(), "unguarded delivery honors the proxy")
}

func TestBlocksPrivateTargets(t *testing.T) {
	t.Parallel()

	s := New(Config{Timeout: 2 * time.Second})
	t.Cleanup(func() { _ = s.Close(t.Context()) })
	for _, target := range []string{
		"http://127.0.0.1:9/hook",
		"http://[::1]:9/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://192.168.1.1/hook",
		"http://100.100.100.200/hook",
		"http://[::ffff:10.0.0.1]/hook",
		"http://[2002:a9fe:a9fe::]:9/hook",
	} {
		err := s.deliver(t.Context(), &delivery{config: a2a.PushConfig{URL: target}, body: []byte("{}")})
		require.ErrorIs(t, err, errBlockedTarget, target)
	}
}

func TestIsBlockedIP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		ip      string
		blocked bool
	}{
		// Public controls
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"2001:4860:4860::8888", false},

		// Existing blocked ranges
		{"127.0.0.1", true},
		{"::1", true},
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"192.168.0.1", true},
		{"169.254.169.254", true},
		{"fe80::1", true},
		{"fe80::1%eth0", true},
		{"224.0.0.1", true},
		{"0.0.0.0", true},
		{"::", true},

		// CGNAT RFC 6598 (100.64.0.0/10)
		{"100.64.0.1", true},
		{"100.127.255.254", true},
		{"100.63.255.255", false},
		{"100.128.0.1", false},

		// IPv4-mapped form
		{"::ffff:10.0.0.1", true},
		{"::ffff:8.8.8.8", false},

		// 6to4 (RFC 3056, 2002::/16)
		{"2002:a9fe:a9fe::", true},
		{"2002:0a00:0001::", true},
		{"2002::1", true},
		{"2001::1", false},
		{"2003::1", false},

		// NAT64 well-known (RFC 6052, 64:ff9b::/96)
		{"64:ff9b::a9fe:a9fe", true},
		{"64:ff9b::a00:1", true},
		{"64:ff9c::1", false},

		// NAT64 local-use (RFC 8215, 64:ff9b:1::/48)
		{"64:ff9b:1::1", true},
		{"64:ff9b:1:abcd::", true},
		{"64:ff9b:2::1", false},

		// Site-local (RFC 3879, fec0::/10)
		{"fec0::1", true},
		{"feff::1", true},
		{"febf::1", true}, // below fec0::/10 and within link-local fe80::/10
	}
	for _, tt := range tests {
		t.Run(tt.ip, func(t *testing.T) {
			t.Parallel()
			ip, err := netip.ParseAddr(tt.ip)
			require.NoError(t, err, "failed to parse IP %q", tt.ip)
			assert.Equal(t, tt.blocked, isBlockedIP(ip))
		})
	}
}

func TestDeliveryErrorsRedactURL(t *testing.T) {
	t.Parallel()

	logger, logs := testLogger()
	s := New(Config{Logger: logger, Timeout: 2 * time.Second})
	cfg := &a2a.PushConfig{
		ID: "c1", TaskID: "t1",
		URL: "https://user:pass-secret@127.0.0.1:9/hooks/path-secret?sig=query-secret",
	}
	require.NoError(t, s.SendPush(t.Context(), cfg, statusEvent(a2a.TaskStateCompleted)))
	closeSender(t, s)

	out := logs.String()
	assert.Contains(t, out, "Push notification delivery failed")
	assert.Contains(t, out, "https://127.0.0.1:9")
	for _, secret := range []string{"pass-secret", "path-secret", "query-secret"} {
		assert.NotContains(t, out, secret)
	}
}

// net/http quotes an unparsable Location header verbatim in its error.
func TestDeliveryErrorsRedactMalformedRedirect(t *testing.T) {
	t.Parallel()

	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/hooks/path-secret%zz?sig=query-secret")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(webhook.Close)

	logger, logs := testLogger()
	s := New(Config{AllowPrivateNetworks: true, Logger: logger})
	cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL + "/hook"}
	require.NoError(t, s.SendPush(t.Context(), cfg, statusEvent(a2a.TaskStateCompleted)))
	closeSender(t, s)

	out := logs.String()
	assert.Contains(t, out, "Push notification delivery failed")
	assert.Contains(t, out, errRequestFailed.Error())
	for _, secret := range []string{"path-secret", "query-secret", "Location"} {
		assert.NotContains(t, out, secret)
	}
}

func TestRedirectsStayOnRegisteredOrigin(t *testing.T) {
	t.Parallel()

	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(target.Close)
	targetURL, err := url.Parse(target.URL)
	require.NoError(t, err)

	redirector := func(t *testing.T, tls bool, location string) *httptest.Server {
		t.Helper()
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, location, http.StatusTemporaryRedirect)
		})
		srv := httptest.NewUnstartedServer(h)
		if tls {
			srv.StartTLS()
		} else {
			srv.Start()
		}
		t.Cleanup(srv.Close)
		return srv
	}

	for name, tc := range map[string]struct {
		tls      bool
		location string
	}{
		"cross host":      {location: "http://localhost:" + targetURL.Port() + "/hook"},
		"cross port":      {location: target.URL + "/hook"},
		"https to http":   {tls: true, location: target.URL + "/hook"},
		"scheme-relative": {location: "//localhost:" + targetURL.Port() + "/hook"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := redirector(t, tc.tls, tc.location)
			s := New(Config{AllowPrivateNetworks: true})
			t.Cleanup(func() { _ = s.Close(t.Context()) })
			if tc.tls {
				s.client.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			}
			before := reached.Load()
			err := s.deliver(t.Context(), &delivery{config: a2a.PushConfig{URL: srv.URL + "/hook?sig=x", Token: "tok"}, body: []byte("{}")})
			require.ErrorIs(t, err, errCrossOriginRedirect)
			assert.Equal(t, before, reached.Load(), "redirect target must not be reached")
		})
	}
}

func TestRedirectWithinOriginKeepsCredentialsDropsReferer(t *testing.T) {
	t.Parallel()

	type hit struct {
		method string
		body   string
		header http.Header
	}
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()

			got := make(chan hit, 1)
			mux := http.NewServeMux()
			mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/new", code)
			})
			mux.HandleFunc("/new", func(_ http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				got <- hit{method: r.Method, body: string(body), header: r.Header.Clone()}
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			s := New(Config{AllowPrivateNetworks: true})
			t.Cleanup(func() { _ = s.Close(t.Context()) })
			cfg := a2a.PushConfig{
				URL: srv.URL + "/old?sig=secret", Token: "tok",
				Auth: &a2a.PushAuthInfo{Scheme: "Bearer", Credentials: "cred"},
			}
			require.NoError(t, s.deliver(t.Context(), &delivery{config: cfg, body: []byte(`{"event":1}`)}))
			h := <-got
			assert.Equal(t, http.MethodPost, h.method)
			assert.JSONEq(t, `{"event":1}`, h.body)
			assert.Equal(t, "tok", h.header.Get("A2A-Notification-Token"))
			assert.Equal(t, "Bearer cred", h.header.Get("Authorization"))
			assert.Empty(t, h.header.Get("Referer"))
		})
	}
}

// Go follows 301/302/303 with a bodiless GET: a 200 there is not a delivery.
func TestRedirectDroppingBodyFails(t *testing.T) {
	t.Parallel()

	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()

			var reached atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/new", code)
			})
			mux.HandleFunc("/new", func(http.ResponseWriter, *http.Request) { reached.Add(1) })
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			s := New(Config{AllowPrivateNetworks: true})
			t.Cleanup(func() { _ = s.Close(t.Context()) })
			err := s.deliver(t.Context(), &delivery{config: a2a.PushConfig{URL: srv.URL + "/old"}, body: []byte("{}")})
			require.ErrorIs(t, err, errMethodRedirect)
			assert.Zero(t, reached.Load(), "redirect target must not be reached")
		})
	}
}

// net/http servers cannot send a custom reason phrase, so answer from raw TCP.
func TestDeliveryErrorsRedactReasonPhrase(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 502 /hooks/path-secret?sig=query-secret\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			}()
		}
	}()

	logger, logs := testLogger()
	s := New(Config{AllowPrivateNetworks: true, Logger: logger})
	cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: "http://" + ln.Addr().String() + "/hook"}
	require.NoError(t, s.SendPush(t.Context(), cfg, statusEvent(a2a.TaskStateCompleted)))
	closeSender(t, s)

	out := logs.String()
	assert.Contains(t, out, "non-success status 502")
	for _, secret := range []string{"path-secret", "query-secret"} {
		assert.NotContains(t, out, secret)
	}
}

func TestSendAfterCloseIsDropped(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	webhook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(webhook.Close)

	s := New(Config{AllowPrivateNetworks: true})
	closeSender(t, s)
	require.NoError(t, s.SendPush(t.Context(), &a2a.PushConfig{TaskID: "t1", URL: webhook.URL}, statusEvent(a2a.TaskStateCompleted)))
	assert.Zero(t, hits.Load())
}

func TestRedactURL(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "https://hook.example:8443", RedactURL("https://u:p@hook.example:8443/a/b?sig=x#frag"))
	assert.Equal(t, "<invalid url>", RedactURL("/relative?sig=x"))
	assert.Equal(t, "<invalid url>", RedactURL("https://hook.example/%zz"))
}

func serializedSize(t *testing.T, ev a2a.Event) int {
	t.Helper()
	b, err := json.Marshal(a2a.StreamResponse{Event: ev})
	require.NoError(t, err)
	return len(b)
}

func artifactEvent(taskID a2a.TaskID, id, pad string) a2a.Event {
	return &a2a.TaskArtifactUpdateEvent{
		TaskID:    taskID,
		ContextID: "ctx",
		Artifact:  &a2a.Artifact{ID: a2a.ArtifactID(id), Name: pad},
	}
}

func paddedStatusEvent(state a2a.TaskState, pad string) a2a.Event {
	return &a2a.TaskStatusUpdateEvent{
		TaskID:    "t1",
		ContextID: "ctx-" + pad,
		Status:    a2a.TaskStatus{State: state},
	}
}

func eventLabel(sr a2a.StreamResponse) string {
	switch ev := sr.Event.(type) {
	case *a2a.TaskArtifactUpdateEvent:
		return string(ev.Artifact.ID)
	case *a2a.TaskStatusUpdateEvent:
		return string(ev.Status.State)
	default:
		return "unknown"
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-ch:
	case <-t.Context().Done():
		t.Fatalf("context canceled waiting for %s: %v", what, t.Context().Err())
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", what)
	}
}

func receiveString(t *testing.T, ch <-chan string, what string) string {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-t.Context().Done():
		t.Fatalf("context canceled waiting for %s: %v", what, t.Context().Err())
		return ""
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", what)
		return ""
	}
}

func TestMaxPendingBytesDropsIntermediateKeepsExisting(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	received := make(chan string, 8)
	var first sync.Once
	webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		first.Do(func() {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		if r.Context().Err() != nil {
			return
		}
		var sr a2a.StreamResponse
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
			return
		}
		received <- eventLabel(sr)
	}))
	t.Cleanup(func() {
		releaseOnce()
		webhook.Close()
	})

	d0 := artifactEvent("t1", "a0", "")
	d1 := artifactEvent("t1", "a1", "payload")
	d2 := artifactEvent("t1", "a2", "payload")
	d3 := artifactEvent("t1", "a3", "payload")

	logger, logs := testLogger()
	s := New(Config{
		AllowPrivateNetworks: true,
		MaxPendingBytes:      serializedSize(t, d1) + serializedSize(t, d2),
		Logger:               logger,
	})
	cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL + "/hook?sig=secret"}

	require.NoError(t, s.SendPush(t.Context(), cfg, d0))
	waitSignal(t, started, "first delivery to start")

	require.NoError(t, s.SendPush(t.Context(), cfg, d1))
	require.NoError(t, s.SendPush(t.Context(), cfg, d2))
	require.NoError(t, s.SendPush(t.Context(), cfg, d3))

	releaseOnce()
	closeSender(t, s)
	close(received)

	var got []string
	for id := range received {
		got = append(got, id)
	}
	assert.Equal(t, []string{"a0", "a1", "a2"}, got)
	assert.Contains(t, logs.String(), "pending byte limit reached")
	assert.NotContains(t, logs.String(), "secret")
}

func TestMaxPendingBytesDropsOversizedWithoutEvicting(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	received := make(chan string, 8)
	var first sync.Once
	webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		first.Do(func() {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		if r.Context().Err() != nil {
			return
		}
		var sr a2a.StreamResponse
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
			return
		}
		received <- eventLabel(sr)
	}))
	t.Cleanup(func() {
		releaseOnce()
		webhook.Close()
	})

	d0 := artifactEvent("t1", "a0", "")
	d1 := artifactEvent("t1", "a1", "small")
	oversized := paddedStatusEvent(a2a.TaskStateCompleted, strings.Repeat("x", 512))
	maxBytes := serializedSize(t, d1) + 64
	require.Greater(t, serializedSize(t, oversized), maxBytes)

	logger, logs := testLogger()
	s := New(Config{
		AllowPrivateNetworks: true,
		MaxPendingBytes:      maxBytes,
		Logger:               logger,
	})
	cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL + "/hook?sig=secret"}

	require.NoError(t, s.SendPush(t.Context(), cfg, d0))
	waitSignal(t, started, "first delivery to start")

	require.NoError(t, s.SendPush(t.Context(), cfg, d1))
	require.NoError(t, s.SendPush(t.Context(), cfg, oversized))

	releaseOnce()
	closeSender(t, s)
	close(received)

	var got []string
	for id := range received {
		got = append(got, id)
	}
	assert.Equal(t, []string{"a0", "a1"}, got)
	assert.Contains(t, logs.String(), "payload exceeds pending byte limit")
	assert.NotContains(t, logs.String(), "secret")
}

func TestMaxPendingBytesFinalEvictsIntermediates(t *testing.T) {
	t.Parallel()

	t.Run("same queue", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		received := make(chan string, 8)
		var first sync.Once
		webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			first.Do(func() {
				started <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			if r.Context().Err() != nil {
				return
			}
			var sr a2a.StreamResponse
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
				return
			}
			received <- eventLabel(sr)
		}))
		t.Cleanup(func() {
			releaseOnce()
			webhook.Close()
		})

		d0 := artifactEvent("t1", "d0", "")
		inter1 := artifactEvent("t1", "i1", strings.Repeat("a", 128))
		inter2 := artifactEvent("t1", "i2", strings.Repeat("b", 128))
		finalEv := statusEvent(a2a.TaskStateCompleted)
		require.LessOrEqual(t, serializedSize(t, finalEv), serializedSize(t, inter1))

		s := New(Config{
			AllowPrivateNetworks: true,
			MaxPendingBytes:      serializedSize(t, inter1) + serializedSize(t, inter2),
		})
		cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL}

		require.NoError(t, s.SendPush(t.Context(), cfg, d0))
		waitSignal(t, started, "first delivery to start")

		require.NoError(t, s.SendPush(t.Context(), cfg, inter1))
		require.NoError(t, s.SendPush(t.Context(), cfg, inter2))
		require.NoError(t, s.SendPush(t.Context(), cfg, finalEv))

		releaseOnce()
		closeSender(t, s)
		close(received)

		var got []string
		for id := range received {
			got = append(got, id)
		}
		assert.Equal(t, []string{"d0", "i2", string(a2a.TaskStateCompleted)}, got)
	})

	t.Run("cross queue", func(t *testing.T) {
		t.Parallel()

		started1 := make(chan struct{}, 1)
		started2 := make(chan struct{}, 1)
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		received1 := make(chan string, 8)
		received2 := make(chan string, 8)
		var first1, first2 sync.Once
		webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			var sr a2a.StreamResponse
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
				return
			}
			label := eventLabel(sr)
			switch r.URL.Path {
			case "/q1":
				first1.Do(func() {
					started1 <- struct{}{}
					select {
					case <-release:
					case <-r.Context().Done():
					}
				})
				if r.Context().Err() != nil {
					return
				}
				received1 <- label
			case "/q2":
				first2.Do(func() {
					started2 <- struct{}{}
					select {
					case <-release:
					case <-r.Context().Done():
					}
				})
				if r.Context().Err() != nil {
					return
				}
				received2 <- label
			}
		}))
		t.Cleanup(func() {
			releaseOnce()
			webhook.Close()
		})

		d01 := artifactEvent("t1", "d0-1", "")
		d02 := artifactEvent("t2", "d0-2", "")
		final1 := paddedStatusEvent(a2a.TaskStateInputRequired, "f1")
		inter2 := artifactEvent("t2", "i2", strings.Repeat("p", 128))
		final2 := paddedStatusEvent(a2a.TaskStateCompleted, "f2")
		require.LessOrEqual(t, serializedSize(t, final2), serializedSize(t, inter2))

		s := New(Config{
			AllowPrivateNetworks: true,
			MaxPendingBytes:      serializedSize(t, final1) + serializedSize(t, inter2),
		})
		cfg1 := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL + "/q1"}
		cfg2 := &a2a.PushConfig{ID: "c2", TaskID: "t2", URL: webhook.URL + "/q2"}

		require.NoError(t, s.SendPush(t.Context(), cfg1, d01))
		require.NoError(t, s.SendPush(t.Context(), cfg2, d02))
		waitSignal(t, started1, "q1 first delivery to start")
		waitSignal(t, started2, "q2 first delivery to start")

		require.NoError(t, s.SendPush(t.Context(), cfg1, final1))
		require.NoError(t, s.SendPush(t.Context(), cfg2, inter2))
		require.NoError(t, s.SendPush(t.Context(), cfg1, final2))

		releaseOnce()
		closeSender(t, s)
		close(received1)
		close(received2)

		var got1, got2 []string
		for id := range received1 {
			got1 = append(got1, id)
		}
		for id := range received2 {
			got2 = append(got2, id)
		}
		assert.Equal(t, []string{"d0-1", string(a2a.TaskStateInputRequired), string(a2a.TaskStateCompleted)}, got1)
		assert.Equal(t, []string{"d0-2"}, got2)
	})

	t.Run("insufficient intermediates leaves state intact", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		received := make(chan string, 8)
		var first sync.Once
		webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			first.Do(func() {
				started <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			if r.Context().Err() != nil {
				return
			}
			var sr a2a.StreamResponse
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
				return
			}
			received <- eventLabel(sr)
		}))
		t.Cleanup(func() {
			releaseOnce()
			webhook.Close()
		})

		d0 := artifactEvent("t1", "d0", "")
		final1 := paddedStatusEvent(a2a.TaskStateInputRequired, strings.Repeat("a", 256))
		inter1 := artifactEvent("t1", "i1", "small")
		final2 := paddedStatusEvent(a2a.TaskStateCompleted, strings.Repeat("b", 256))

		maxBytes := serializedSize(t, final1) + serializedSize(t, inter1)
		require.LessOrEqual(t, serializedSize(t, final2), maxBytes)
		require.Greater(t, serializedSize(t, final1)+serializedSize(t, final2), maxBytes)

		logger, logs := testLogger()
		s := New(Config{
			AllowPrivateNetworks: true,
			MaxPendingBytes:      maxBytes,
			Logger:               logger,
		})
		cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL}

		require.NoError(t, s.SendPush(t.Context(), cfg, d0))
		waitSignal(t, started, "first delivery to start")

		require.NoError(t, s.SendPush(t.Context(), cfg, final1))
		require.NoError(t, s.SendPush(t.Context(), cfg, inter1))
		require.NoError(t, s.SendPush(t.Context(), cfg, final2))

		releaseOnce()
		closeSender(t, s)
		close(received)

		var got []string
		for id := range received {
			got = append(got, id)
		}
		assert.Equal(t, []string{"d0", string(a2a.TaskStateInputRequired), "i1"}, got)
		assert.Contains(t, logs.String(), "pending byte limit reached")
	})
}

func TestPendingBytesAccountingResetsAfterDrainAndAbandon(t *testing.T) {
	t.Parallel()

	t.Run("normal drain", func(t *testing.T) {
		t.Parallel()

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		received := make(chan string, 8)
		var first sync.Once
		webhook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			first.Do(func() {
				started <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			if r.Context().Err() != nil {
				return
			}
			var sr a2a.StreamResponse
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
				return
			}
			received <- eventLabel(sr)
		}))
		t.Cleanup(func() {
			releaseOnce()
			webhook.Close()
		})

		d0 := artifactEvent("t1", "a0", "same-size")
		d1 := artifactEvent("t1", "a1", "same-size")
		d2 := artifactEvent("t1", "a2", "same-size")

		logger, logs := testLogger()
		s := New(Config{
			AllowPrivateNetworks: true,
			MaxPendingBytes:      serializedSize(t, d1),
			Logger:               logger,
		})
		cfg := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: webhook.URL}

		require.NoError(t, s.SendPush(t.Context(), cfg, d0))
		waitSignal(t, started, "first delivery to start")

		require.NoError(t, s.SendPush(t.Context(), cfg, d1))
		releaseOnce()

		assert.Equal(t, "a0", receiveString(t, received, "a0 delivery"))
		assert.Equal(t, "a1", receiveString(t, received, "a1 delivery"))

		require.NoError(t, s.SendPush(t.Context(), cfg, d2))
		closeSender(t, s)

		assert.Equal(t, "a2", receiveString(t, received, "a2 delivery"))
		assert.Empty(t, logs.String())

		s.mu.Lock()
		pendingBytes := s.pendingBytes
		s.mu.Unlock()
		assert.Zero(t, pendingBytes)
	})

	t.Run("close abandons queued deliveries", func(t *testing.T) {
		t.Parallel()

		logger, logs := testLogger()
		s := New(Config{AllowPrivateNetworks: true, MaxConcurrent: 1, Logger: logger})
		// Hold the sole semaphore slot across Close so drain cannot deliver and
		// must abandon the remaining queued payloads when baseCtx is canceled.
		s.sem <- struct{}{}
		defer func() { <-s.sem }()

		cfg := &a2a.PushConfig{ID: "c2", TaskID: "t2", URL: "http://127.0.0.1:1/hook"}
		for _, id := range []string{"b1", "b2", "b3"} {
			require.NoError(t, s.SendPush(t.Context(), cfg, artifactEvent("t2", id, "queued")))
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := s.Close(ctx)
		require.ErrorIs(t, err, context.Canceled)

		assert.Contains(t, logs.String(), "Dropping push notifications on shutdown")
		s.mu.Lock()
		pendingBytes := s.pendingBytes
		queueCount := len(s.queues)
		s.mu.Unlock()
		assert.Zero(t, pendingBytes)
		assert.Zero(t, queueCount)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestMaxPendingBytesCountsSlotWaitingDeliveriesAcrossQueues(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		d1 := artifactEvent("t1", "a1", "payload")
		d2 := artifactEvent("t2", "a2", "payload")
		d3 := artifactEvent("t3", "a3", "payload")
		maxBytes := serializedSize(t, d1) + serializedSize(t, d2)

		var (
			mu  sync.Mutex
			got []string
		)
		logger, logs := testLogger()
		s := New(Config{
			AllowPrivateNetworks: true,
			MaxConcurrent:        1,
			MaxPendingBytes:      maxBytes,
			Logger:               logger,
		})
		s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var sr a2a.StreamResponse
			if assert.NoError(t, json.NewDecoder(r.Body).Decode(&sr)) {
				mu.Lock()
				got = append(got, eventLabel(sr))
				mu.Unlock()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})

		// Occupy the sole HTTP slot directly so both drains block on s.sem.
		s.sem <- struct{}{}
		releaseSlot := sync.OnceFunc(func() { <-s.sem })
		defer releaseSlot()

		cfg1 := &a2a.PushConfig{ID: "c1", TaskID: "t1", URL: "http://webhook.example/q1"}
		cfg2 := &a2a.PushConfig{ID: "c2", TaskID: "t2", URL: "http://webhook.example/q2"}
		cfg3 := &a2a.PushConfig{ID: "c3", TaskID: "t3", URL: "http://webhook.example/q3"}

		require.NoError(t, s.SendPush(t.Context(), cfg1, d1))
		require.NoError(t, s.SendPush(t.Context(), cfg2, d2))
		// Wait until both drain goroutines are durably blocked on s.sem.
		synctest.Wait()

		// Both slot-waiting deliveries must still count against MaxPendingBytes, so
		// a third queue's intermediate delivery is rejected.
		require.NoError(t, s.SendPush(t.Context(), cfg3, d3))

		s.mu.Lock()
		pendingWhileBlocked := s.pendingBytes
		s.mu.Unlock()
		assert.Equal(t, maxBytes, pendingWhileBlocked)

		releaseSlot()
		closeSender(t, s)

		mu.Lock()
		delivered := slices.Clone(got)
		mu.Unlock()
		assert.ElementsMatch(t, []string{"a1", "a2"}, delivered)
		assert.Contains(t, logs.String(), "pending byte limit reached")

		s.mu.Lock()
		pendingAfterClose := s.pendingBytes
		s.mu.Unlock()
		assert.Zero(t, pendingAfterClose)
	})
}
