package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgageot/rubocop-go/config"
	"github.com/dgageot/rubocop-go/prog"
	"github.com/dgageot/rubocop-go/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCorrectnessCopSuppressions(t *testing.T) {
	cases := []struct {
		dir    string
		cop    prog.Cop
		source string
	}{
		{
			dir: "bounded",
			cop: BoundedCommandPipeLifetime,
			source: `package sample
import ("context"; "io"; "os/exec")
func f(ctx context.Context) { cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 2 & wait"); stdout, _ := cmd.StdoutPipe(); _ = cmd.Start(); _, _ = io.ReadAll(stdout); _ = cmd.Wait() } // offense
`,
		},
		{
			dir: "limited",
			cop: SilentLimitedRead,
			source: `package sample
import ("io"; "os")
func f(r io.Reader) error { body, _ := io.ReadAll(io.LimitReader(r, 1024)); return os.WriteFile("cache", body, 0600) } // offense
`,
		},
		{
			dir: "lifetime",
			cop: SplitGoroutineLifetime,
			source: lifetimeFixture + `
func (w *Worker) Begin() { go func(){ <-w.stop }() } // offense
func (w *Worker) End() { close(w.stop) }
`,
		},
	}

	dir := t.TempDir()
	// The runner resolves relative module patterns from its current directory.
	t.Chdir(dir)
	require.NoError(t, os.WriteFile("go.mod", []byte("module github.com/docker/docker-agent\n\ngo 1.27\n"), 0o600))

	cops := make([]prog.Cop, 0, len(cases))
	for _, tc := range cases {
		cops = append(cops, tc.cop)
		for variant, data := range map[string]string{
			"reported":   tc.source,
			"inline":     strings.ReplaceAll(tc.source, "// offense", "//rubocop:disable "+tc.cop.Name()),
			"suppressed": "//rubocop:disable-file " + tc.cop.Name() + "\n" + tc.source,
		} {
			name := filepath.Join(tc.dir, variant, "sample.go")
			require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o700))
			require.NoError(t, os.WriteFile(name, []byte(data), 0o600))
		}
	}

	var output bytes.Buffer
	r := runner.New(nil, config.DefaultConfig(), &output).WithProgramCops(cops)
	count, err := r.Run([]string{"."})
	require.NoError(t, err)
	assert.Equal(t, len(cases), count, output.String())
	for _, tc := range cases {
		assert.Contains(t, output.String(), filepath.Join(tc.dir, "reported", "sample.go"))
		assert.NotContains(t, output.String(), filepath.Join(tc.dir, "inline", "sample.go"))
		assert.NotContains(t, output.String(), filepath.Join(tc.dir, "suppressed", "sample.go"))
	}
}
