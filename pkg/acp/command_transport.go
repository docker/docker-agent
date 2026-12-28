package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"

	"github.com/coder/acp-go-sdk"
)

type sessionCommandOrderKey struct{}

type sessionCommandOrderAgent struct {
	*Agent

	writer *sessionCommandOrderWriter
}

func (a *sessionCommandOrderAgent) NewSession(ctx context.Context, params acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return a.Agent.NewSession(context.WithValue(ctx, sessionCommandOrderKey{}, a.writer), params)
}

const maxPendingCommandBytes = 1 << 20

// The pinned SDK serializes complete messages under its write mutex. Delay only
// command advertisements until the client knows the new session ID.
type sessionCommandOrderWriter struct {
	output io.Writer

	mu               sync.Mutex
	pending          map[acp.SessionId][]byte
	retainedBytes    int
	maxRetainedBytes int
}

func (w *sessionCommandOrderWriter) byteLimit() int {
	if w.maxRetainedBytes > 0 {
		return w.maxRetainedBytes
	}
	return maxPendingCommandBytes
}

func (w *sessionCommandOrderWriter) deferForNewSession(id acp.SessionId) {
	if id == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending == nil {
		w.pending = make(map[acp.SessionId][]byte)
	}
	if prev := w.pending[id]; prev != nil {
		w.retainedBytes -= len(prev)
	}
	w.pending[id] = nil
}

func (w *sessionCommandOrderWriter) inspectWrite(p []byte) (buffered []byte, handled, dropped bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.pending) == 0 {
		return nil, false, false
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(p, &msg) != nil {
		return nil, false, false
	}
	if msg.Method == "session/update" && len(msg.ID) == 0 {
		var params struct {
			SessionID acp.SessionId `json:"sessionId"`
			Update    struct {
				Kind string `json:"sessionUpdate"`
			} `json:"update"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && params.Update.Kind == "available_commands_update" {
			if prev, ok := w.pending[params.SessionID]; ok {
				limit := w.byteLimit()
				if len(p) > limit || w.retainedBytes-len(prev) > limit-len(p) {
					return nil, true, true
				}
				w.pending[params.SessionID] = bytes.Clone(p)
				w.retainedBytes = w.retainedBytes - len(prev) + len(p)
				return nil, true, false
			}
		}
	}
	if msg.Method == "" && len(msg.ID) != 0 {
		var result struct {
			SessionID acp.SessionId `json:"sessionId"`
		}
		if json.Unmarshal(msg.Result, &result) == nil && result.SessionID != "" {
			if buffered, ok := w.pending[result.SessionID]; ok {
				delete(w.pending, result.SessionID)
				w.retainedBytes -= len(buffered)
				return buffered, false, false
			}
		}
	}
	return nil, false, false
}

func (w *sessionCommandOrderWriter) Write(p []byte) (int, error) {
	buffered, handled, dropped := w.inspectWrite(p)
	if handled {
		if dropped {
			slog.Debug("Dropped deferred available commands update exceeding buffer budget", "bytes", len(p), "limit", w.byteLimit())
		}
		return len(p), nil
	}

	n, err := w.output.Write(p)
	if err != nil {
		return n, err
	}
	if n != len(p) {
		return n, io.ErrShortWrite
	}
	if buffered != nil {
		m, err := w.output.Write(buffered)
		if err == nil && m != len(buffered) {
			err = io.ErrShortWrite
		}
		if err != nil {
			slog.Debug("Failed to emit initial available commands", "error", err)
			return n, err
		}
	}
	return n, nil
}
