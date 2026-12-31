//go:build !windows

package image

import (
	"bytes"
	"context"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/term"
)

const da1Reply = "\x1b[?62;4c"

type chunkedProbeReader struct {
	done     <-chan struct{}
	mu       sync.Mutex
	chunks   [][]byte
	canceled chan struct{}
	once     sync.Once
}

func newChunkedProbeReader(ctx context.Context, chunks ...string) *chunkedProbeReader {
	raw := make([][]byte, len(chunks))
	for i, c := range chunks {
		raw[i] = []byte(c)
	}
	return &chunkedProbeReader{
		done:     ctx.Done(),
		chunks:   raw,
		canceled: make(chan struct{}),
	}
}

func (r *chunkedProbeReader) nextChunk(p []byte) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.chunks) == 0 {
		return 0, false
	}
	chunk := r.chunks[0]
	n := copy(p, chunk)
	if n < len(chunk) {
		r.chunks[0] = chunk[n:]
	} else {
		r.chunks = r.chunks[1:]
	}
	return n, true
}

func (r *chunkedProbeReader) Read(p []byte) (int, error) {
	if n, ok := r.nextChunk(p); ok {
		return n, nil
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-r.canceled:
		return 0, io.EOF
	case <-r.done:
		return 0, context.Canceled
	case <-timer.C:
		return 0, context.DeadlineExceeded
	}
}

func (r *chunkedProbeReader) Cancel() bool {
	r.once.Do(func() { close(r.canceled) })
	return true
}

func TestSupportsKittyGraphics(t *testing.T) {
	t.Parallel()

	t.Run("non-terminal", func(t *testing.T) {
		t.Parallel()
		file, err := os.Open(os.DevNull)
		require.NoError(t, err)
		defer file.Close()

		start := time.Now()
		assert.False(t, SupportsKittyGraphics(file, file))
		assert.Less(t, time.Since(start), kittyProbeTimeout)
	})

	t.Run("supported", func(t *testing.T) {
		t.Parallel()
		ptmx, tty, err := pty.Open()
		require.NoError(t, err)
		defer ptmx.Close()
		defer tty.Close()

		go answerKittyProbe(ptmx, kittyProbeOK+da1Reply)
		assert.True(t, SupportsKittyGraphics(tty, tty))
	})

	t.Run("unsupported", func(t *testing.T) {
		t.Parallel()
		ptmx, tty, err := pty.Open()
		require.NoError(t, err)
		defer ptmx.Close()
		defer tty.Close()

		go answerKittyProbe(ptmx, "\x1b_Gi=4242;ENOTSUP\x1b\\"+da1Reply)
		start := time.Now()
		assert.False(t, SupportsKittyGraphics(tty, tty))
		assert.Less(t, time.Since(start), kittyProbeTimeout)
	})

	// tmux and most terminals ignore the graphics query but answer DA1.
	t.Run("graphics query ignored", func(t *testing.T) {
		t.Parallel()
		ptmx, tty, err := pty.Open()
		require.NoError(t, err)
		defer ptmx.Close()
		defer tty.Close()

		go answerKittyProbe(ptmx, da1Reply)
		start := time.Now()
		assert.False(t, SupportsKittyGraphics(tty, tty))
		assert.Less(t, time.Since(start), kittyProbeTimeout)
	})

	t.Run("supported without DA1 reply", func(t *testing.T) {
		t.Parallel()
		ptmx, tty, err := pty.Open()
		require.NoError(t, err)
		defer ptmx.Close()
		defer tty.Close()

		go answerKittyProbe(ptmx, kittyProbeOK)
		assert.True(t, SupportsKittyGraphics(tty, tty))
	})

	t.Run("silent terminal", func(t *testing.T) {
		t.Parallel()
		ptmx, tty, err := pty.Open()
		require.NoError(t, err)
		defer ptmx.Close()
		defer tty.Close()

		assert.False(t, SupportsKittyGraphics(tty, tty))
	})
}

// A reply left unread would reach the TUI as keystrokes.
func TestSupportsKittyGraphicsConsumesReplies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		chunks    []string
		supported bool
	}{
		{name: "supported", chunks: []string{kittyProbeOK, da1Reply, "x"}, supported: true},
		{name: "graphics query ignored", chunks: []string{da1Reply, "x"}, supported: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader := newChunkedProbeReader(t.Context(), tc.chunks...)
			var out bytes.Buffer
			assert.Equal(t, tc.supported, probeKittyGraphics(reader, &out, kittyProbeTimeout))
			assert.Equal(t, kittyProbeQuery+da1Query, out.String())

			buf := make([]byte, 64)
			n, ok := reader.nextChunk(buf)
			require.True(t, ok, "trailing input should remain unread")
			assert.Equal(t, "x", string(buf[:n]))
		})
	}

	t.Run("pty raw mode", func(t *testing.T) {
		t.Parallel()
		ptmx, tty, err := pty.Open()
		require.NoError(t, err)
		defer ptmx.Close()
		defer tty.Close()

		// Raw mode, so the read below is not line-buffered.
		state, err := term.MakeRaw(int(tty.Fd()))
		require.NoError(t, err)
		defer func() { _ = term.Restore(int(tty.Fd()), state) }()

		done := make(chan struct{})
		go func() {
			defer close(done)
			answerKittyProbe(ptmx, kittyProbeOK+da1Reply)
		}()
		t.Cleanup(func() {
			_ = ptmx.Close()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("kitty probe responder did not exit")
			}
		})

		assert.True(t, SupportsKittyGraphics(tty, tty))
		select {
		case <-done:
		case <-t.Context().Done():
			t.Fatal("test canceled waiting for kitty probe responder")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for kitty probe responder")
		}

		_, err = ptmx.WriteString("x")
		require.NoError(t, err)
		buf := make([]byte, 64)
		n, err := tty.Read(buf)
		require.NoError(t, err)
		assert.Equal(t, "x", string(buf[:n]))
	})
}

func TestDA1Answered(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		response string
		answered bool
	}{
		{name: "reply", response: da1Reply, answered: true},
		{name: "single attribute", response: "\x1b[?6c", answered: true},
		{name: "after graphics reply", response: kittyProbeOK + da1Reply, answered: true},
		{name: "after another private reply", response: "\x1b[?2026;2$y" + da1Reply, answered: true},
		{name: "incomplete", response: "\x1b[?62;4"},
		{name: "other private reply", response: "\x1b[?2026;2$y"},
		{name: "graphics reply only", response: kittyProbeOK},
		{name: "silence"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.answered, da1Answered([]byte(tt.response)))
		})
	}
}

func TestKittyProbeResponse(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		response  string
		supported bool
		answered  bool
	}{
		{name: "supported", response: kittyProbeOK, supported: true, answered: true},
		{name: "unsupported", response: "\x1b_Gi=4242;ENOTSUP\x1b\\", answered: true},
		{name: "error", response: "\x1b_Gi=4242;EINVAL: invalid query\x1b\\", answered: true},
		{name: "wrong ID", response: "\x1b_Gi=42;OK\x1b\\"},
		{name: "empty", response: "\x1b_Gi=4242;\x1b\\"},
		{name: "incomplete", response: "\x1b_Gi=4242;OK\x1b"},
		{name: "silence"},
		{name: "unrelated reply", response: "\x1b_Gi=42;OK\x1b\\" + kittyProbeOK, supported: true, answered: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			supported, answered := kittyProbeResponse([]byte(tt.response))
			assert.Equal(t, tt.supported, supported)
			assert.Equal(t, tt.answered, answered)
		})
	}
}

func TestKittyProbeResponseFragmented(t *testing.T) {
	t.Parallel()
	for _, response := range []string{kittyProbeOK, "\x1b_Gi=4242;ENOTSUP\x1b\\"} {
		for end := range len(response) {
			_, answered := kittyProbeResponse([]byte(response[:end]))
			assert.False(t, answered, "partial reply %q", response[:end])
		}
		_, answered := kittyProbeResponse([]byte(response))
		assert.True(t, answered)
	}
}

func answerKittyProbe(terminal *os.File, response string) {
	var seen []byte
	buf := make([]byte, 128)
	for {
		n, err := terminal.Read(buf)
		if err != nil {
			return
		}
		seen = append(seen, buf[:n]...)
		if bytes.Contains(seen, []byte(kittyProbeQuery+da1Query)) {
			_, _ = terminal.WriteString(response)
			return
		}
	}
}

func TestSupportsKittyGraphicsFragmentedReply(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{"OK", "ENOTSUP"} {
		t.Run(payload, func(t *testing.T) {
			t.Parallel()
			reader := newChunkedProbeReader(t.Context(), "\x1b_Gi=4242;"+payload+"\x1b", "\\"+da1Reply)
			var out bytes.Buffer
			assert.Equal(t, payload == "OK", probeKittyGraphics(reader, &out, kittyProbeTimeout))
			assert.Equal(t, kittyProbeQuery+da1Query, out.String())
		})
	}
}
