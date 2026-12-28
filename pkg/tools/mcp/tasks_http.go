package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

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
	base  http.RoundTripper
	tasks *taskClient
}

func (t *taskHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		resp, err := t.base.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "text/event-stream" {
				resp.Body = t.wrapSSE(req.Context(), resp.Body, "", "", taskCallFromContext(req.Context()))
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
				t.tasks.trackPendingRequest(req.Context(), trackedID, method)
			} else if envelope.Method == "notifications/cancelled" {
				if cancelID, ok := formatRawJSONID(envelope.Params.RequestID); ok {
					t.tasks.cancelPendingRequest(cancelID)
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
			t.tasks.takePendingRequest(trackedID)
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if trackedID != "" {
			t.tasks.takePendingRequest(trackedID)
		}
		return resp, nil
	}

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch mediaType {
	case "application/json":
		return t.inspectJSONResponse(req.Context(), method, trackedID, resp)
	case "text/event-stream":
		if trackedID != "" {
			resp.Body = t.wrapSSE(req.Context(), resp.Body, trackedID, "", taskCallFromContext(req.Context()))
		} else {
			resp.Body = t.wrapSSE(req.Context(), resp.Body, "", method, taskCallFromContext(req.Context()))
		}
		return resp, nil
	default:
		if trackedID != "" {
			t.tasks.takePendingRequest(trackedID)
		}
		return resp, nil
	}
}

func (t *taskHTTPTransport) inspectJSONResponse(ctx context.Context, method, trackedID string, resp *http.Response) (*http.Response, error) {
	if trackedID != "" {
		defer t.tasks.takePendingRequest(trackedID)
	}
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
			inspect := true
			reused := false
			requestMethod := method
			call := taskCallFromContext(ctx)
			if trackedID != "" {
				if formatTypedJSONRPCID(rpcResp.ID.Raw()) != trackedID {
					inspect = false
				} else if pending, found := t.tasks.claimPendingRequest(trackedID); found {
					requestMethod = pending.method
					call = pending.call
				} else {
					reusedResp, ok, reuseErr := t.tasks.reuseCallHandoff(ctx, call, trackedID, rpcResp)
					if reuseErr != nil {
						return nil, reuseErr
					}
					switch {
					case ok:
						encoded, encodeErr := jsonrpc.EncodeMessage(reusedResp)
						if encodeErr != nil {
							return nil, encodeErr
						}
						bodyBytes = encoded
						inspect = false
						reused = true
					case t.tasks.isClosed():
						call = nil
					default:
						inspect = false
					}
				}
			}
			if !inspect && !reused && isCreateTaskResult(rpcResp) {
				return nil, errors.New("unexpected unclaimed MCP CreateTaskResult response")
			}
			if inspect {
				rewritten, changed, inspectErr := t.tasks.inspectResponse(requestMethod, call, rpcResp)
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
	}

	resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	resp.ContentLength = int64(len(bodyBytes))
	resp.Header.Del("Content-Length")
	return resp, nil
}

func (t *taskHTTPTransport) wrapSSE(ctx context.Context, body io.ReadCloser, trackedID, fallbackMethod string, call *activeTaskCall) io.ReadCloser {
	var usedFallback, usedReuse bool
	return newSSEBody(body, "task", func(msg jsonrpc.Message) (jsonrpc.Message, bool, error) {
		resp, ok := msg.(*jsonrpc.Response)
		if !ok {
			return msg, false, nil
		}
		wireID := formatTypedJSONRPCID(resp.ID.Raw())
		pending, found := t.tasks.claimPendingRequest(wireID)
		if !found {
			if call != nil && !usedReuse && (trackedID == "" || wireID == trackedID) {
				if reused, ok, err := t.tasks.reuseCallHandoff(ctx, call, wireID, resp); err != nil {
					return nil, false, err
				} else if ok {
					usedReuse = true
					return reused, true, nil
				}
			}
			if t.tasks.isClosed() {
				return t.tasks.inspectResponse("tools/call", nil, resp)
			}
			if fallbackMethod == "" || usedFallback {
				if isCreateTaskResult(resp) {
					return nil, true, nil
				}
				return msg, false, nil
			}
			usedFallback = true
			pending = pendingTaskRequest{method: fallbackMethod, call: call}
		}
		return t.tasks.inspectResponse(pending.method, pending.call, resp)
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
		base:  base,
		tasks: tasks,
	}
	return tasks, nil
}
