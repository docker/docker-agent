// Package wire spells host values as the protocol does: file: URIs for
// native paths, ISO 8601 timestamps, whole UTF-8 sequences.
package wire

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func PathStyle() ahptypes.PathStyle {
	if goruntime.GOOS == "windows" {
		return ahptypes.PathStyleWindows
	}
	return ahptypes.PathStylePosix
}

// FileURI turns an absolute native path into a file: URI.
func FileURI(path string) ahptypes.URI {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		// Windows drive paths: file:///C:/dir
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// FilePath returns the native absolute path of a local file: URI.
func FilePath(uri ahptypes.URI) (string, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") {
		return "", fmt.Errorf("%s is not a local file: URI", uri)
	}
	p := u.Path
	if goruntime.GOOS == "windows" {
		p = strings.TrimPrefix(p, "/")
	}
	p = filepath.Clean(filepath.FromSlash(p))
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s is not an absolute path", uri)
	}
	return p, nil
}

// LocalDir returns the native path of a file: URI naming an existing
// directory on this host.
func LocalDir(uri ahptypes.URI) (string, error) {
	p, err := FilePath(uri)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("%s: %w", uri, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", uri)
	}
	return p, nil
}

func Timestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// RealPath resolves the links of a native path as far as it exists: a
// path still to create resolves through its existing ancestors.
func RealPath(path string) string {
	rest := ""
	for p := filepath.Clean(path); ; {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Clean(path)
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// RealEntry resolves the links of the directories a path is in, but not
// of its last element: what removing or renaming the path acts on.
func RealEntry(path string) string {
	path = filepath.Clean(path)
	return filepath.Join(RealPath(filepath.Dir(path)), filepath.Base(path))
}

// TrimPartialRune drops an incomplete UTF-8 sequence at the end of data.
func TrimPartialRune(data []byte) []byte {
	for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
		if utf8.RuneStart(data[len(data)-i]) {
			if !utf8.FullRune(data[len(data)-i:]) {
				return data[:len(data)-i]
			}
			break
		}
	}
	return data
}

// ErrNotRegular refuses a path that is not a regular file.
var ErrNotRegular = errors.New("not a regular file")

// OpenRegular opens a regular file for reading. Opening anything else,
// such as a FIFO without a writer, could block.
func OpenRegular(path string) (*os.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &fs.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	return os.Open(path)
}
