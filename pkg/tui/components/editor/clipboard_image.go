package editor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/docker/go-units"

	"github.com/docker/docker-agent/pkg/chat"
)

type (
	clipboardTextReader  func(context.Context) (string, error)
	clipboardImageReader func(context.Context) ([]byte, error)
	clipboardFilesReader func(context.Context) ([]string, error)
)

const clipboardReadTimeout = 3 * time.Second

var errClipboardTooLarge = fmt.Errorf("clipboard content is too large (max %s)", units.BytesSize(float64(chat.MaxInlineBinarySize)))

func readBoundedClipboardStream(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errClipboardTooLarge
	}
	return data, err
}

func parseFileURI(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.Path == "" {
		return "", false
	}
	return cleanFileURIPath(u.Path, runtime.GOOS == "windows"), true
}

func cleanFileURIPath(rawPath string, isWindows bool) string {
	// Strip the URI-only leading slash before a Windows drive letter (/C:/... -> C:/...).
	if isWindows && len(rawPath) >= 3 && rawPath[0] == '/' && isASCIIAlpha(rawPath[1]) && rawPath[2] == ':' {
		rawPath = rawPath[1:]
	}
	return filepath.Clean(filepath.FromSlash(rawPath))
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func clipboardReadContext() (context.Context, context.CancelFunc) {
	// Bubble Tea commands do not carry a request context; bound each read by a short timeout.
	//rubocop:disable Lint/ContextConnectivity
	return context.WithTimeout(context.Background(), clipboardReadTimeout)
}

// ClipboardMsg carries a single paste result back to its originating editor.
type ClipboardMsg struct {
	Target Editor
	id     uint64
	text   string
	files  []string
	data   []byte
	err    error
}

// A missing clipboard format allows fallback. A failed filename lookup must
// never resolve a potentially unrelated file in the working directory.
func (m *ClipboardMsg) read(ctx context.Context, text clipboardTextReader, files clipboardFilesReader, image clipboardImageReader) {
	var textErr, fileErr error
	if text != nil {
		content, err := text(ctx)
		if errors.Is(err, errClipboardTooLarge) {
			m.err = err
			return
		}
		if err == nil && utf8.ValidString(content) && !strings.ContainsRune(content, '\x00') {
			m.text = normalizePasteNewlines(content)
		}
		textErr = err
	}
	if m.text != "" && !looksLikeBareSupportedFilenames(m.text) {
		return
	}
	if files != nil && ctx.Err() == nil {
		paths, err := files(ctx)
		if err == nil && matchClipboardFiles(m.text, paths) {
			m.files = paths
			return
		}
		fileErr = err
	}
	if m.text == "" && image != nil && ctx.Err() == nil {
		m.data, m.err = image(ctx)
		if m.err != nil || len(m.data) > 0 {
			return
		}
	}
	m.err = errors.Join(ctx.Err(), fileErr, textErr)
}

func readClipboardCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := readBoundedClipboardStream(stdout, chat.MaxInlineBinarySize)
	if readErr != nil {
		_ = stdout.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, readErr
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return nil, waitErr
	}
	return data, nil
}
