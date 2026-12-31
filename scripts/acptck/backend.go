package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	defaultModelID     = "acp-tck-model"
	defaultCancelHold  = 30 * time.Second
	defaultReplyText   = "Offline ACP TCK reply."
	defaultCancelChunk = "Streaming cancellable response... "
)

type backendConfig struct {
	CancelMarker   string
	CancelHold     time.Duration
	ModelID        string
	onCancelReturn func()
}

type mockOpenAIServer struct {
	server   *http.Server
	listener net.Listener
	url      string
}

type chatCompletionRequest struct {
	Model    string        `json:"model"`
	Stream   bool          `json:"stream"`
	Messages []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type chatContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func startMockOpenAIServer(ctx context.Context, cfg backendConfig) (*mockOpenAIServer, error) {
	if cfg.ModelID == "" {
		cfg.ModelID = defaultModelID
	}
	if cfg.CancelHold <= 0 {
		cfg.CancelHold = defaultCancelHold
	}

	lc := &net.ListenConfig{}
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback: %w", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []map[string]any{
				{"id": cfg.ModelID, "object": "model"},
			},
		})
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		handleChatCompletions(w, r, cfg)
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			_ = serveErr
		}
	}()

	return &mockOpenAIServer{
		server:   srv,
		listener: ln,
		url:      "http://" + ln.Addr().String(),
	}, nil
}

func (s *mockOpenAIServer) URL() string {
	return s.url
}

func (s *mockOpenAIServer) Close(ctx context.Context) error {
	if err := s.server.Shutdown(ctx); err != nil {
		return errors.Join(err, s.server.Close())
	}
	return nil
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request, cfg backendConfig) {
	var req chatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid json: %v", err), http.StatusBadRequest)
		return
	}

	modelID := req.Model
	if modelID == "" {
		modelID = cfg.ModelID
	}

	if !req.Stream {
		writeNonStreamingCompletion(w, modelID)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, _ := w.(http.Flusher)

	if requestMatchesMarker(req.Messages, cfg.CancelMarker) {
		writeSSEChunk(w, flusher, map[string]any{
			"id":     "chatcmpl-acp-tck-cancel",
			"object": "chat.completion.chunk",
			"model":  modelID,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         map[string]any{"role": "assistant", "content": defaultCancelChunk},
					"finish_reason": nil,
				},
			},
		})

		timer := time.NewTimer(cfg.CancelHold)
		defer timer.Stop()

		select {
		case <-r.Context().Done():
			if cfg.onCancelReturn != nil {
				cfg.onCancelReturn()
			}
			return
		case <-timer.C:
			writeSSEFinish(w, flusher, "chatcmpl-acp-tck-cancel", modelID)
			return
		}
	}

	writeSSEChunk(w, flusher, map[string]any{
		"id":     "chatcmpl-acp-tck-ok",
		"object": "chat.completion.chunk",
		"model":  modelID,
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         map[string]any{"role": "assistant", "content": defaultReplyText},
				"finish_reason": nil,
			},
		},
	})
	writeSSEFinish(w, flusher, "chatcmpl-acp-tck-ok", modelID)
}

func writeNonStreamingCompletion(w http.ResponseWriter, modelID string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":     "chatcmpl-acp-tck-sync",
		"object": "chat.completion",
		"model":  modelID,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": defaultReplyText,
				},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     16,
			"completion_tokens": 8,
			"total_tokens":      24,
		},
	})
}

func writeSSEChunk(w http.ResponseWriter, flusher http.Flusher, payload map[string]any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	if flusher != nil {
		flusher.Flush()
	}
}

func writeSSEFinish(w http.ResponseWriter, flusher http.Flusher, id, modelID string) {
	writeSSEChunk(w, flusher, map[string]any{
		"id":     id,
		"object": "chat.completion.chunk",
		"model":  modelID,
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     16,
			"completion_tokens": 8,
			"total_tokens":      24,
		},
	})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// requestMatchesMarker checks only the last user message so a cancelled turn
// does not cause subsequent turns in the same session history to hang.
func requestMatchesMarker(messages []chatMessage, marker string) bool {
	if marker == "" {
		return false
	}
	for _, msg := range slices.Backward(messages) {
		if msg.Role != "user" {
			continue
		}
		return strings.Contains(extractMessageText(msg.Content), marker)
	}
	return false
}

func extractMessageText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var parts []chatContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}
