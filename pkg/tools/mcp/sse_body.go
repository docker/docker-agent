package mcp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A changed message replaces the frame. A nil replacement consumes only its payload.
type sseInspector func(jsonrpc.Message) (replacement jsonrpc.Message, changed bool, err error)

func newSSEBody(body io.ReadCloser, kind string, inspect sseInspector) *sseBody {
	return &sseBody{ReadCloser: body, reader: bufio.NewReader(body), kind: kind, inspect: inspect}
}

// Filtering is pull-driven, so Close directly closes the network body and no
// pipe writer or background reader can outlive an aborted HTTP request.
type sseBody struct {
	io.ReadCloser

	reader        *bufio.Reader
	kind          string
	inspect       sseInspector
	pending       []byte
	skipLF        bool
	seenFirstLine bool
}

const maxSSEFrameBytes = gomcp.DefaultMaxEventSize

// readSSELine reads one SSE line terminated by \n or \r without peeking past
// \r (which would block on a live CR-only stream). A trailing \n belonging to
// a CRLF pair is skipped via skipLF on the next read.
func (b *sseBody) readSSELine(remaining int) (text string, err error) {
	var line []byte
	for {
		ch, readErr := b.reader.ReadByte()
		if readErr != nil {
			return string(line), readErr
		}
		if b.skipLF {
			b.skipLF = false
			if ch == '\n' {
				continue
			}
		}
		if ch == '\n' {
			return string(line), nil
		}
		if ch == '\r' {
			if b.reader.Buffered() > 0 {
				if next, peekErr := b.reader.Peek(1); peekErr == nil && len(next) == 1 && next[0] == '\n' {
					_, _ = b.reader.ReadByte()
					return string(line), nil
				}
			}
			b.skipLF = true
			return string(line), nil
		}
		line = append(line, ch)
		if len(line)+1 > remaining {
			return "", fmt.Errorf("MCP %s SSE frame exceeds maximum size", b.kind)
		}
	}
}

func (b *sseBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(b.pending) == 0 {
		var frame bytes.Buffer
		var metaLines bytes.Buffer
		var data []string
		eventName := ""
		for {
			text, err := b.readSSELine(maxSSEFrameBytes - frame.Len())
			if !b.seenFirstLine {
				b.seenFirstLine = true
				text = strings.TrimPrefix(text, "\uFEFF")
			}
			if err != nil {
				if errors.Is(err, io.EOF) && (text != "" || frame.Len() > 0) {
					frame.WriteString(text)
					b.pending = frame.Bytes()
					break
				}
				return 0, err
			}
			// Normalize all completed lines to LF so the SDK's LF-oriented SSE
			// scanner handles CR-only streams and fragmented CRLF separators.
			frame.WriteString(text)
			frame.WriteByte('\n')
			if text == "" {
				b.pending, err = b.filter(frame.Bytes(), metaLines.Bytes(), eventName, data)
				if err != nil {
					return 0, err
				}
				break
			}
			field, value, _ := strings.Cut(text, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "data":
				data = append(data, value)
			case "event":
				eventName = value
			case "id", "retry":
				metaLines.WriteString(text)
				metaLines.WriteByte('\n')
			}
		}
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *sseBody) filter(frame, meta []byte, eventName string, data []string) ([]byte, error) {
	if eventName != "" && eventName != "message" {
		return frame, nil
	}
	msg, err := jsonrpc.DecodeMessage([]byte(strings.Join(data, "\n")))
	if err != nil {
		return frame, nil
	}
	replacement, changed, err := b.inspect(msg)
	if err != nil {
		return nil, err
	}
	if !changed {
		return frame, nil
	}

	// Preserve the reconnect cursor and retry delay even for consumed notifications.
	if replacement == nil {
		if len(meta) == 0 {
			return nil, nil
		}
		return append(meta, '\n'), nil
	}
	encoded, err := jsonrpc.EncodeMessage(replacement)
	if err != nil {
		return nil, err
	}
	out := bytes.NewBuffer(meta)
	if eventName != "" {
		out.WriteString("event: ")
		out.WriteString(eventName)
		out.WriteByte('\n')
	}
	out.WriteString("data: ")
	out.Write(encoded)
	out.WriteString("\n\n")
	return out.Bytes(), nil
}
