//go:build !windows

package atomicfile

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// write publishes r at path via a sibling temp file synced and chmod-ed before
// rename so a write or permission failure never replaces an existing file.
func write(path string, r io.Reader, mode os.FileMode) error {
	return writeFile(path, r, mode, (*os.File).Chmod)
}

func writeFile(path string, r io.Reader, mode os.FileMode, chmod func(*os.File, os.FileMode) error) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".atomic-*")
	if err != nil {
		return fmt.Errorf("creating temp file in %q: %w", dir, err)
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()

	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing temp file %q: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("flushing temp file %q: %w", tmp, err)
	}
	if err := chmod(f, mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("setting mode on temp file %q: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing temp file %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replacing %q with temp file %q: %w", path, tmp, err)
	}
	renamed = true
	return nil
}
