package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpNameHeader   = "Mcp-Name"
	mcpBase64Prefix = "=?base64?"
	mcpBase64Suffix = "?="
)

func encodeMCPHeaderName(s string) string {
	if s == "" {
		return s
	}
	needsEncoding := s[0] == ' ' || s[0] == '\t' || s[len(s)-1] == ' ' || s[len(s)-1] == '\t' ||
		(strings.HasPrefix(s, mcpBase64Prefix) && strings.HasSuffix(s, mcpBase64Suffix))
	if !needsEncoding {
		for _, r := range s {
			if r < 0x20 || r > 0x7E {
				needsEncoding = true
				break
			}
		}
	}
	if !needsEncoding {
		return s
	}
	return mcpBase64Prefix + base64.StdEncoding.EncodeToString([]byte(s)) + mcpBase64Suffix
}

type eventParamHeaderRules struct {
	managed []string
	values  []eventParamHeader
}

type eventParamHeaderRulesKey struct{}

func withEventParamHeaderRules(ctx context.Context, rules *eventParamHeaderRules) context.Context {
	return context.WithValue(ctx, eventParamHeaderRulesKey{}, rules)
}

func eventParamHeaderRulesFromContext(ctx context.Context) *eventParamHeaderRules {
	rules, _ := ctx.Value(eventParamHeaderRulesKey{}).(*eventParamHeaderRules)
	return rules
}

func (r *eventParamHeaderRules) apply(h http.Header) {
	if r == nil {
		return
	}
	for _, name := range r.managed {
		h.Del(name)
	}
	for _, kv := range r.values {
		h.Set(mcpParamHeaderPrefix+kv.name, kv.value)
	}
}

func applyEventParamHeaderRules(ctx context.Context, h http.Header) {
	eventParamHeaderRulesFromContext(ctx).apply(h)
}

// eventHeaderEnforcerTransport sits beneath configured-header transports so
// derived Mcp-Param-* values and omissions remain authoritative over manual
// headers while leaving unrelated custom and auth headers untouched.
type eventHeaderEnforcerTransport struct {
	base http.RoundTripper
}

func (t *eventHeaderEnforcerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rules := eventParamHeaderRulesFromContext(req.Context())
	if rules == nil {
		return t.base.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	rules.apply(clone.Header)
	return t.base.RoundTrip(clone)
}

// Intercept events/stream POSTs and SSE GET streams, preserving the SDK's
// concrete connection and leaving authentication, redirects, and origin policy
// to the inner client.
type eventHTTPTransport struct {
	base   http.RoundTripper
	events *eventClient
}

func (t *eventHTTPTransport) wrapEventStream(resp *http.Response) *http.Response {
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode == http.StatusOK && mediaType == "text/event-stream" {
		resp.Body = newSSEBody(resp.Body, "event", t.events.inspectSSE)
	}
	return resp
}

func (t *eventHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		resp, err := t.base.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		return t.wrapEventStream(resp), nil
	}
	if req.Method != http.MethodPost || req.GetBody == nil {
		return t.base.RoundTrip(req)
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(body, 1024*1024+1))
	closeErr := body.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(data) > 1024*1024 {
		if req.Header.Get("Mcp-Method") == "events/stream" || bytes.Contains(data, []byte(localSubscriptionMeta)) {
			_ = req.Body.Close()
			return nil, errors.New("MCP events/stream request exceeds 1 MiB")
		}
		return t.base.RoundTrip(req)
	}
	var envelope struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.Method != "events/stream" {
		return t.base.RoundTrip(req)
	}
	defer req.Body.Close()
	msg, err := jsonrpc.DecodeMessage(data)
	if err != nil {
		return nil, err
	}
	prepared, err := t.events.prepareRequest(msg)
	if err != nil {
		return nil, err
	}
	data, err = jsonrpc.EncodeMessage(prepared.msg)
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	if prepared.eventName != "" {
		clone.Header.Set(mcpNameHeader, encodeMCPHeaderName(prepared.eventName))
	}
	if len(prepared.managedHeaders) > 0 || len(prepared.paramHeaders) > 0 {
		rules := &eventParamHeaderRules{
			managed: prepared.managedHeaders,
			values:  prepared.paramHeaders,
		}
		rules.apply(clone.Header)
		clone = clone.WithContext(withEventParamHeaderRules(clone.Context(), rules))
	}
	clone.Body = io.NopCloser(bytes.NewReader(data))
	clone.ContentLength = int64(len(data))
	clone.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	resp, err := t.base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	return t.wrapEventStream(resp), nil
}

func (c *eventClient) inspectSSE(msg jsonrpc.Message) (jsonrpc.Message, bool, error) {
	req, ok := msg.(*jsonrpc.Request)
	if !ok || req.IsCall() || !isEventNotification(req.Method) {
		return msg, false, nil
	}
	c.receive(req)
	return nil, true, nil
}

func (c *sessionClient) enableHTTPEvents(client *gomcp.Client, httpClient *http.Client) error {
	events, err := newEventClient(client)
	if err != nil {
		return err
	}
	events.sanitizeError = c.safeError
	events.nextID = &c.nextEventID
	events.httpHeaders = true
	c.mu.Lock()
	c.events = events
	c.mu.Unlock()
	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	httpClient.Transport = &eventHTTPTransport{base: base, events: events}
	return nil
}

// The SDK owns HTTP connections, so their teardown cannot use eventConnection.Close.
func (c *sessionClient) closeEvents() {
	c.mu.RLock()
	events := c.events
	c.mu.RUnlock()
	if events != nil {
		events.close()
	}
}

func (c *sessionClient) watchEventConnection() {
	session := c.getSession()
	c.mu.RLock()
	events := c.events
	c.mu.RUnlock()
	go func() { _ = session.Wait(); events.close() }()
}
