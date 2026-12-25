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

// The pinned SDK serializes complete messages under its write mutex. Delay only
// command advertisements until the client knows the new session ID.
type sessionCommandOrderWriter struct {
	output io.Writer

	mu      sync.Mutex
	pending map[acp.SessionId][]byte
}

func (w *sessionCommandOrderWriter) deferForNewSession(id acp.SessionId) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending[id] = nil
}

func (w *sessionCommandOrderWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if len(w.pending) == 0 {
		w.mu.Unlock()
		return w.output.Write(p)
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(p, &msg) != nil {
		w.mu.Unlock()
		return w.output.Write(p)
	}
	if msg.Method == "session/update" && len(msg.ID) == 0 {
		var params struct {
			SessionID acp.SessionId `json:"sessionId"`
			Update    struct {
				Kind string `json:"sessionUpdate"`
			} `json:"update"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && params.Update.Kind == "available_commands_update" {
			if _, ok := w.pending[params.SessionID]; ok {
				w.pending[params.SessionID] = bytes.Clone(p)
				w.mu.Unlock()
				return len(p), nil
			}
		}
	}
	var buffered []byte
	if msg.Method == "" && len(msg.ID) != 0 {
		var result struct {
			SessionID acp.SessionId `json:"sessionId"`
		}
		if json.Unmarshal(msg.Result, &result) == nil {
			buffered = w.pending[result.SessionID]
			delete(w.pending, result.SessionID)
		}
	}
	w.mu.Unlock()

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
