package files

import (
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

// maxReadBytes bounds one resourceRead answer, to stay within a message.
// Larger reads are answered as a range, with the total size.
const maxReadBytes = 4 << 20

// Reads of the host's file system. A client holding the host's token can
// already have an agent read any file, so reads are not limited to trusted
// folders.

func resourceList(p ahptypes.ResourceListParams) (ahptypes.ResourceListResult, error) {
	dir, err := wire.FilePath(p.Uri)
	if err != nil {
		return ahptypes.ResourceListResult{}, protocol.InvalidParams("%v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ahptypes.ResourceListResult{}, fsError(p.Uri, err)
	}
	result := ahptypes.ResourceListResult{Entries: make([]ahptypes.DirectoryEntry, 0, len(entries))}
	for _, e := range entries {
		kind := ahptypes.ResourceTypeFile
		// Entries are files or directories: a link counts as its target.
		if info, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && info.IsDir() {
			kind = ahptypes.ResourceTypeDirectory
		}
		result.Entries = append(result.Entries, ahptypes.DirectoryEntry{Name: e.Name(), Type: string(kind)})
	}
	slices.SortFunc(result.Entries, func(a, b ahptypes.DirectoryEntry) int { return strings.Compare(a.Name, b.Name) })
	return result, nil
}

func resourceResolve(p ahptypes.ResourceResolveParams) (ahptypes.ResourceResolveResult, error) {
	path, err := wire.FilePath(p.Uri)
	if err != nil {
		return ahptypes.ResourceResolveResult{}, protocol.InvalidParams("%v", err)
	}
	follow := p.FollowSymlinks == nil || *p.FollowSymlinks
	resolved := path
	var info fs.FileInfo
	if follow {
		if resolved, err = filepath.EvalSymlinks(path); err == nil {
			info, err = os.Stat(resolved)
		}
	} else {
		info, err = os.Lstat(path)
	}
	if err != nil {
		return ahptypes.ResourceResolveResult{}, fsError(p.Uri, err)
	}

	result := ahptypes.ResourceResolveResult{Uri: p.Uri, Mtime: new(wire.Timestamp(info.ModTime()))}
	if resolved != path {
		result.Uri = wire.FileURI(resolved)
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		result.Type = ahptypes.ResourceTypeSymlink
	case info.IsDir():
		result.Type = ahptypes.ResourceTypeDirectory
	default:
		result.Type = ahptypes.ResourceTypeFile
		result.Size = new(info.Size())
		result.Etag = new(etag(info))
		if ct := mime.TypeByExtension(filepath.Ext(resolved)); ct != "" {
			result.ContentType = &ct
		}
	}
	return result, nil
}

func resourceRead(p ahptypes.ResourceReadParams) (ahptypes.ResourceReadResult, error) {
	path, err := wire.FilePath(p.Uri)
	if err != nil {
		return ahptypes.ResourceReadResult{}, protocol.InvalidParams("%v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return ahptypes.ResourceReadResult{}, fsError(p.Uri, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ahptypes.ResourceReadResult{}, fsError(p.Uri, err)
	}
	if info.IsDir() {
		return ahptypes.ResourceReadResult{}, protocol.InvalidParams("%s is a directory", p.Uri)
	}

	size := info.Size()
	position := min(max(deref(p.Position), 0), size)
	length := size - position
	if p.Length != nil {
		length = min(max(*p.Length, 0), length)
	}
	ranged := p.Position != nil || p.Length != nil || length > maxReadBytes
	length = min(length, maxReadBytes)

	data := make([]byte, length)
	// Short when the file shrank since Stat.
	n, err := f.ReadAt(data, position)
	if err != nil && !errors.Is(err, io.EOF) {
		return ahptypes.ResourceReadResult{}, fsError(p.Uri, err)
	}
	data, length = data[:n], int64(n)

	result := ahptypes.ResourceReadResult{ContentType: new(contentType(path, data))}
	if ranged {
		result.Size = &size
	}
	text := data
	if ranged && position+length < size {
		// A range must not split a UTF-8 sequence.
		text = wire.TrimPartialRune(data)
	}
	wantsBase64 := p.Encoding != nil && *p.Encoding == ahptypes.ContentEncodingBase64
	// A range holding only part of a character comes as base64, so a
	// reader paging by what it gets always moves on.
	if !wantsBase64 && utf8.Valid(text) && (len(text) > 0 || len(data) == 0) {
		result.Data, result.Encoding = string(text), ahptypes.ContentEncodingUtf8
	} else {
		result.Data, result.Encoding = base64.StdEncoding.EncodeToString(data), ahptypes.ContentEncodingBase64
	}
	return result, nil
}

// resourceRequest grants read access to anything, and write access where
// writes are allowed.
func (f *Files) resourceRequest(p ahptypes.ResourceRequestParams) (struct{}, error) {
	if p.Write != nil && *p.Write {
		if _, err := f.writablePath(p.Uri, wire.RealPath); err != nil {
			return struct{}{}, err
		}
	}
	return struct{}{}, nil
}

func contentType(path string, data []byte) string {
	if ct := mime.TypeByExtension(filepath.Ext(path)); ct != "" {
		return ct
	}
	return http.DetectContentType(data)
}

func fsError(uri ahptypes.URI, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return protocol.Errorf(ahptypes.ErrorCodeNotFound, "%s does not exist", uri)
	case errors.Is(err, fs.ErrPermission):
		return protocol.Errorf(ahptypes.ErrorCodePermissionDenied, "%s cannot be accessed", uri)
	default:
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
			return protocol.InvalidParams("%s: %v", uri, pathErr.Err)
		}
		return err
	}
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
