package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpMethodHeader          = "Mcp-Method"
	mcpProtocolVersionHeader = "Mcp-Protocol-Version"
)

func isTaskMethod(method string) bool {
	return method == "tasks/get" || method == "tasks/update" || method == "tasks/cancel"
}

// taskHTTPTransport intercepts Streamable HTTP traffic for SEP-2663 Tasks:
//  1. Sets the SEP-2243 Mcp-Name header to params.taskId on tasks/get,
//     tasks/update, and tasks/cancel requests.
//  2. Inspects JSON and SSE responses (including GET Last-Event-ID resumptions)
//     for CreateTaskResult (resultType: "task") and rewrites the result to
//     carry the private task token in _meta.
type taskHTTPTransport struct {
	base           http.RoundTripper
	tasks          *taskClient
	mu             sync.Mutex
	pendingMethods map[string]string
}

func (t *taskHTTPTransport) trackPendingMethod(id, method string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pendingMethods[id] = method
}

func (t *taskHTTPTransport) takePendingMethod(id string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	method, ok := t.pendingMethods[id]
	if ok {
		delete(t.pendingMethods, id)
	}
	return method, ok
}

func (t *taskHTTPTransport) deletePendingMethod(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pendingMethods, id)
}

func (t *taskHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		if req.Header.Get("Last-Event-ID") == "" {
			return t.base.RoundTrip(req)
		}
		resp, err := t.base.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "text/event-stream" {
				resp.Body = t.wrapSSE(resp.Body, "")
			}
		}
		return resp, nil
	}
	if req.Method != http.MethodPost {
		return t.base.RoundTrip(req)
	}

	method := req.Header.Get(mcpMethodHeader)
	outReq := req
	var trackedID string

	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		var envelope struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				TaskID    string          `json:"taskId"`
				RequestID json.RawMessage `json:"requestId"`
			} `json:"params"`
		}
		decodeErr := json.NewDecoder(body).Decode(&envelope)
		closeErr := body.Close()
		if closeErr != nil {
			return nil, closeErr
		}
		if decodeErr == nil {
			if method == "" {
				method = envelope.Method
			}
			if id, ok := formatRawJSONID(envelope.ID); ok && method != "" {
				trackedID = id
				t.trackPendingMethod(trackedID, method)
			} else if envelope.Method == "notifications/cancelled" {
				if cancelID, ok := formatRawJSONID(envelope.Params.RequestID); ok {
					t.deletePendingMethod(cancelID)
				}
			}
			if isTaskMethod(envelope.Method) && envelope.Params.TaskID != "" &&
				req.Header.Get(mcpProtocolVersionHeader) >= tasksMinProtocolVersion {
				clone := req.Clone(req.Context())
				clone.Header.Set(mcpNameHeader, encodeMCPHeaderName(envelope.Params.TaskID))
				outReq = clone
			}
		}
	}

	resp, err := t.base.RoundTrip(outReq)
	if err != nil {
		if trackedID != "" {
			t.deletePendingMethod(trackedID)
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if trackedID != "" {
			t.deletePendingMethod(trackedID)
		}
		return resp, nil
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch mediaType {
	case "application/json":
		if trackedID != "" {
			t.deletePendingMethod(trackedID)
		}
		return t.inspectJSONResponse(method, resp)
	case "text/event-stream":
		resp.Body = t.wrapSSE(resp.Body, method)
		return resp, nil
	default:
		if trackedID != "" {
			t.deletePendingMethod(trackedID)
		}
		return resp, nil
	}
}

func (t *taskHTTPTransport) inspectJSONResponse(method string, resp *http.Response) (*http.Response, error) {
	bodyBytes, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}

	msg, decodeErr := jsonrpc.DecodeMessage(bodyBytes)
	if decodeErr == nil {
		if rpcResp, ok := msg.(*jsonrpc.Response); ok {
			rewritten, changed, inspectErr := t.tasks.inspectResponse(method, rpcResp)
			if inspectErr != nil {
				return nil, inspectErr
			}
			if changed {
				encoded, encodeErr := jsonrpc.EncodeMessage(rewritten)
				if encodeErr != nil {
					return nil, encodeErr
				}
				bodyBytes = encoded
			}
		}
	}

	resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	resp.ContentLength = int64(len(bodyBytes))
	resp.Header.Del("Content-Length")
	return resp, nil
}

func (t *taskHTTPTransport) wrapSSE(body io.ReadCloser, method string) io.ReadCloser {
	return newSSEBody(body, "task", func(msg jsonrpc.Message) (jsonrpc.Message, bool, error) {
		resp, ok := msg.(*jsonrpc.Response)
		if !ok {
			return msg, false, nil
		}
		requestMethod, found := t.takePendingMethod(formatSubscriptionID(resp.ID.Raw()))
		if !found {
			if method == "" {
				return msg, false, nil
			}
			requestMethod = method
		}
		return t.tasks.inspectResponse(requestMethod, resp)
	})
}

func (c *sessionClient) enableHTTPTasks(client *gomcp.Client, httpClient *http.Client) (*taskClient, error) {
	tasks, err := newTaskClient(client)
	if err != nil {
		return nil, err
	}
	tasks.sanitizeError = c.safeError
	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	httpClient.Transport = &taskHTTPTransport{
		base:           base,
		tasks:          tasks,
		pendingMethods: make(map[string]string),
	}
	return tasks, nil
}
