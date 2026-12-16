package files

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/internal/wire"
	"github.com/docker/docker-agent/pkg/ahphost/protocol"
)

// errorCodeConflict is the protocol's Conflict error, which the Go SDK
// does not declare.
const errorCodeConflict int32 = -32011

// Writes follow workspace trust: anywhere while it is disabled, as the
// host's agents may, and only in trusted folders once it is enabled.
// Every write runs on the path that trust allowed, links resolved, and
// writes from all clients run one at a time, so a check and the write it
// guards are not interleaved with another.

// writablePath returns where a write to what uri leads to goes, links
// resolved.
func (f *Files) writablePath(uri ahptypes.URI) (string, error) {
	return f.authorize(uri, wire.RealPath, func(path string) string { return path })
}

// writableEntry returns the entry uri names, its directory's links resolved,
// for changing the entry itself. The directory holding it is what changes.
func (f *Files) writableEntry(uri ahptypes.URI) (string, error) {
	return f.authorize(uri, wire.RealEntry, filepath.Dir)
}

func (f *Files) authorize(uri ahptypes.URI, resolve, changed func(string) string) (string, error) {
	path, err := wire.FilePath(uri)
	if err != nil {
		return "", protocol.InvalidParams("%v", err)
	}
	path = resolve(path)
	if !f.trust.Allows(changed(path)) {
		write := true
		return "", &protocol.Error{
			Code:    ahptypes.ErrorCodePermissionDenied,
			Message: uri + " is not in a trusted folder",
			Data:    ahptypes.PermissionDeniedErrorData{Request: &ahptypes.ResourceRequestParams{Channel: ahptypes.RootResourceURI, Uri: uri, Write: &write}},
		}
	}
	return path, nil
}

func (f *Files) resourceWrite(p ahptypes.ResourceWriteParams) (struct{}, error) {
	f.writes.Lock()
	defer f.writes.Unlock()
	path, err := f.writablePath(p.Uri)
	if err != nil {
		return struct{}{}, err
	}
	data, err := decodeData(p.Data, p.Encoding)
	if err != nil {
		return struct{}{}, protocol.InvalidParams("data: %v", err)
	}
	createOnly := p.CreateOnly != nil && *p.CreateOnly

	staged, err := stageWrite(path, p, data)
	if err != nil {
		return struct{}{}, err
	}
	if err := installFile(staged, path, createOnly); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return struct{}{}, protocol.Errorf(ahptypes.ErrorCodeAlreadyExists, "%s already exists", p.Uri)
		}
		return struct{}{}, fsError(p.Uri, err)
	}
	return struct{}{}, nil
}

// stageWrite checks a write against the file at path, then stages what
// the file holds once written.
func stageWrite(path string, p ahptypes.ResourceWriteParams, data []byte) (string, error) {
	var current io.ReaderAt = bytes.NewReader(nil)
	var size int64
	// The mode of the file the write replaces; a new file gets the default.
	var keep *fs.FileMode
	f, err := wire.OpenRegular(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if p.IfMatch != nil {
			return "", protocol.Errorf(errorCodeConflict, "%s changed since it was read", p.Uri)
		}
	case err != nil:
		return "", fsError(p.Uri, err)
	default:
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return "", fsError(p.Uri, err)
		}
		switch {
		case p.CreateOnly != nil && *p.CreateOnly:
			return "", protocol.Errorf(ahptypes.ErrorCodeAlreadyExists, "%s already exists", p.Uri)
		case p.IfMatch != nil && etag(info) != *p.IfMatch:
			return "", protocol.Errorf(errorCodeConflict, "%s changed since it was read", p.Uri)
		}
		current, size, keep = f, info.Size(), new(info.Mode().Perm())
	}

	content, err := placeData(current, size, data, p.Mode, deref(p.Position))
	if err != nil {
		return "", protocol.InvalidParams("%v", err)
	}
	staged, err := stageFile(path, keep, content)
	if err != nil {
		return "", fsError(p.Uri, err)
	}
	return staged, nil
}

// placeData is current, of size bytes, with data written in as mode says,
// position counting as the protocol defines for each mode.
func placeData(current io.ReaderAt, size int64, data []byte, mode *ahptypes.ResourceWriteMode, position int64) (io.Reader, error) {
	if position < 0 || position > size {
		return nil, fmt.Errorf("position %d is outside the file", position)
	}
	write := ahptypes.ResourceWriteModeTruncate
	if mode != nil {
		write = *mode
	}
	var head, tail int64
	switch write {
	case ahptypes.ResourceWriteModeTruncate:
		head, tail = position, size
	case ahptypes.ResourceWriteModeAppend:
		head, tail = size-position, size-position
	case ahptypes.ResourceWriteModeInsert:
		head, tail = position, position
	default:
		return nil, fmt.Errorf("unknown write mode %q", write)
	}
	return io.MultiReader(io.NewSectionReader(current, 0, head), bytes.NewReader(data), io.NewSectionReader(current, tail, size-tail)), nil
}

// stageFile writes content to a new file beside path, for installFile to
// move into place once what content reads from is closed. keep, when set,
// is the mode the file takes.
func stageFile(path string, keep *fs.FileMode, content io.Reader) (string, error) {
	tmp, err := createStaged(path, keep)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(tmp, content)
	if keep != nil {
		err = errors.Join(err, tmp.Chmod(*keep))
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// createStaged creates a file beside path to stage its content in, with
// the kept mode, or, like a new file written in place, the default mode
// less the umask.
func createStaged(path string, keep *fs.FileMode) (*os.File, error) {
	// Private content must never sit in a file others may open.
	perm := fs.FileMode(0o666)
	if keep != nil {
		perm = *keep
	}
	for {
		name := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+"."+strconv.FormatUint(rand.Uint64(), 36))
		f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, fs.ErrExist) {
			return f, err
		}
	}
}

// installFile moves a staged file to path, so no reader sees a partial
// file. With createOnly, an existing path is left alone and the error is
// fs.ErrExist.
func installFile(staged, path string, createOnly bool) error {
	defer os.Remove(staged)
	if createOnly {
		return os.Link(staged, path)
	}
	return os.Rename(staged, path)
}

func decodeData(data string, encoding ahptypes.ContentEncoding) ([]byte, error) {
	switch encoding {
	case ahptypes.ContentEncodingBase64:
		return base64.StdEncoding.DecodeString(data)
	case ahptypes.ContentEncodingUtf8, "":
		return []byte(data), nil
	}
	return nil, fmt.Errorf("unknown encoding %q", encoding)
}

func (f *Files) resourceMkdir(p ahptypes.ResourceMkdirParams) (struct{}, error) {
	f.writes.Lock()
	defer f.writes.Unlock()
	path, err := f.writablePath(p.Uri)
	if err != nil {
		return struct{}{}, err
	}
	if err := os.MkdirAll(path, 0o750); err != nil {
		if info, statErr := os.Stat(path); statErr == nil && !info.IsDir() {
			return struct{}{}, protocol.Errorf(ahptypes.ErrorCodeAlreadyExists, "%s already exists", p.Uri)
		}
		return struct{}{}, fsError(p.Uri, err)
	}
	return struct{}{}, nil
}

func (f *Files) resourceDelete(p ahptypes.ResourceDeleteParams) (struct{}, error) {
	f.writes.Lock()
	defer f.writes.Unlock()
	path, err := f.writableEntry(p.Uri)
	if err != nil {
		return struct{}{}, err
	}
	if _, err := os.Lstat(path); err != nil {
		return struct{}{}, fsError(p.Uri, err)
	}
	if p.Recursive != nil && *p.Recursive {
		err = os.RemoveAll(path)
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		return struct{}{}, fsError(p.Uri, err)
	}
	return struct{}{}, nil
}

// resourceMove changes both entries: the source leaves, the destination
// takes its place.
func (f *Files) resourceMove(p ahptypes.ResourceMoveParams) (struct{}, error) {
	f.writes.Lock()
	defer f.writes.Unlock()
	src, err := f.writableEntry(p.Source)
	if err != nil {
		return struct{}{}, err
	}
	dst, err := f.writableEntry(p.Destination)
	if err != nil {
		return struct{}{}, err
	}
	if err := checkTransfer(src, dst, p.Source, p.Destination, p.FailIfExists); err != nil {
		return struct{}{}, err
	}
	if err := os.Rename(src, dst); err != nil {
		return struct{}{}, fsError(p.Source, err)
	}
	return struct{}{}, nil
}

// resourceCopy reads its source, which reads allow anywhere, and writes
// only its destination.
func (f *Files) resourceCopy(p ahptypes.ResourceCopyParams) (struct{}, error) {
	f.writes.Lock()
	defer f.writes.Unlock()
	src, err := wire.FilePath(p.Source)
	if err != nil {
		return struct{}{}, protocol.InvalidParams("%v", err)
	}
	dst, err := f.writableEntry(p.Destination)
	if err != nil {
		return struct{}{}, err
	}
	if err := checkTransfer(src, dst, p.Source, p.Destination, p.FailIfExists); err != nil {
		return struct{}{}, err
	}
	info, err := os.Stat(src)
	if err != nil {
		return struct{}{}, fsError(p.Source, err)
	}
	if info.IsDir() {
		err = f.copyTree(src, dst)
	} else {
		err = copyFile(src, dst, info.Mode().Perm())
	}
	if err != nil {
		return struct{}{}, fsError(p.Destination, err)
	}
	return struct{}{}, nil
}

// copyTree copies the directory src into dst, replacing the files dst
// already has. Each entry it writes is checked as a write of its own, so a
// link inside dst cannot lead the copy out of the trusted folders.
func (f *Files) copyTree(src, dst string) error {
	if rel, err := filepath.Rel(wire.RealPath(src), wire.RealPath(dst)); err == nil && filepath.IsLocal(rel) {
		return protocol.InvalidParams("a directory cannot be copied into itself")
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		uri := wire.FileURI(filepath.Join(dst, rel))
		switch {
		case d.IsDir():
			dir, err := f.writablePath(uri)
			if err != nil {
				return err
			}
			return os.MkdirAll(dir, 0o750)
		case d.Type().IsRegular():
			file, err := f.writableEntry(uri)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			return copyFile(path, file, info.Mode().Perm())
		default:
			// Like os.CopyFS: links and special files are not copied.
			return &fs.PathError{Op: "copy", Path: path, Err: fs.ErrInvalid}
		}
	})
}

// checkTransfer checks that a move or copy has a source, and a free
// destination when it must not replace one.
func checkTransfer(src, dst string, source, destination ahptypes.URI, failIfExists *bool) error {
	if _, err := os.Lstat(src); err != nil {
		return fsError(source, err)
	}
	if failIfExists != nil && *failIfExists {
		if _, err := os.Lstat(dst); err == nil {
			return protocol.Errorf(ahptypes.ErrorCodeAlreadyExists, "%s already exists", destination)
		}
	}
	return nil
}

func copyFile(src, dst string, perm fs.FileMode) error {
	in, err := wire.OpenRegular(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	staged, err := stageFile(dst, &perm, in)
	if err != nil {
		return err
	}
	return installFile(staged, dst, false)
}

// etag identifies a version of a file, for resourceWrite's ifMatch.
func etag(info fs.FileInfo) string {
	return fmt.Sprintf("%x-%x", info.ModTime().UnixNano(), info.Size())
}
