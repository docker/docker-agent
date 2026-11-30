package recorder

import (
	"fmt"
	"os"
	"strings"
)

// WriteTest writes a draft test next to the cassette without overwriting an
// existing test. Like GenerateTest, it must be called after the program stops.
func (r *Recorder) WriteTest(opts GenerateOptions) (string, error) {
	src := r.GenerateTest(opts)
	return writeUniqueFile(strings.TrimSuffix(opts.CassettePath, ".yaml"), []byte(src))
}

// writeUniqueFile writes content to <base>_test.go, or <base>_N_test.go when
// that already exists, and never overwrites: --record paths are
// user-controlled, so silently clobbering an unrelated *_test.go would be
// destructive.
func writeUniqueFile(base string, content []byte) (string, error) {
	for n := 1; n <= 100; n++ {
		path := base + "_test.go"
		if n > 1 {
			path = fmt.Sprintf("%s_%d_test.go", base, n)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		// Remove on failure: a leftover empty file would permanently occupy
		// this O_EXCL slot on every subsequent --record run.
		if _, err := f.Write(content); err != nil {
			f.Close()
			os.Remove(path)
			return "", err
		}
		if err := f.Close(); err != nil {
			os.Remove(path)
			return "", err
		}
		return path, nil
	}
	return "", fmt.Errorf("no available file name for %s_test.go", base)
}
