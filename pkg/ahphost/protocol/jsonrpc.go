package protocol

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// rpcMessage is any JSON-RPC 2.0 message. The id stays raw so it is echoed
// back exactly, whatever its JSON type.
type rpcMessage struct {
	JSONRPC string                 `json:"jsonrpc"`
	ID      json.RawMessage        `json:"id,omitempty"`
	Method  string                 `json:"method,omitempty"`
	Params  json.RawMessage        `json:"params,omitempty"`
	Result  json.RawMessage        `json:"result,omitempty"`
	Error   *ahptypes.JsonRpcError `json:"error,omitempty"`
}

func (m *rpcMessage) isRequest() bool { return m.Method != "" && len(m.ID) > 0 }

func (m *rpcMessage) isNotification() bool { return m.Method != "" && len(m.ID) == 0 }

// Error is a JSON-RPC error a handler returns to its caller. Other errors
// reach the caller as internal errors.
type Error struct {
	Code    int32
	Message string
	Data    any
}

func (e *Error) Error() string { return e.Message }

func Errorf(code int32, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func InvalidParams(format string, args ...any) *Error {
	return Errorf(ahptypes.ErrorCodeInvalidParams, format, args...)
}

func toWireError(err error) *ahptypes.JsonRpcError {
	if e, ok := errors.AsType[*Error](err); ok {
		wire := &ahptypes.JsonRpcError{Code: e.Code, Message: e.Message}
		if e.Data != nil {
			wire.Data, _ = json.Marshal(e.Data)
		}
		return wire
	}
	return &ahptypes.JsonRpcError{Code: ahptypes.ErrorCodeInternalError, Message: err.Error()}
}

func notificationFrame(method string, params json.RawMessage) []byte {
	frame, _ := json.Marshal(rpcMessage{JSONRPC: "2.0", Method: method, Params: params})
	return frame
}

func resultFrame(id json.RawMessage, result any) ([]byte, error) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return json.Marshal(rpcMessage{JSONRPC: "2.0", ID: id, Result: encoded})
}

func errorFrame(id json.RawMessage, err error) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	frame, _ := json.Marshal(rpcMessage{JSONRPC: "2.0", ID: id, Error: toWireError(err)})
	return frame
}

func decodeParams[T any](raw json.RawMessage) (T, error) {
	var params T
	if len(raw) == 0 {
		return params, InvalidParams("missing params")
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return params, InvalidParams("invalid params: %v", err)
	}
	return params, nil
}
