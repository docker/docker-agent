package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSBXVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                            string
		output                          string
		wantMajor, wantMinor, wantPatch int
		wantDevSuffix                   bool
		wantOK                          bool
	}{
		{
			name:      "user dev build after v0.56",
			output:    "sbx version v0.56.0-3201-g1dc0d70747 1dc0d707472f1dba7aaf6aec0e3503de973c0026 (build 49453180645.1)\n",
			wantMajor: 0, wantMinor: 56, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "nightly build anchored on v0.50.0",
			output:    "sbx version v0.50.0-1408-g86a77a6efc 86a77a6efc\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "sbx dirty nightly build with .m suffix",
			output:    "sbx version v0.50.0-1408-g86a77a6efc.m 86a77a6efc\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "dev build stamped from newer stable tag",
			output:    "sbx version v0.55.1-0-g6449339abc 6449339abc\n",
			wantMajor: 0, wantMinor: 55, wantPatch: 1, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "dirty tagged release with .m suffix",
			output:    "sbx version v0.50.0.m\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "dirty prerelease with .m suffix",
			output:    "sbx version v0.51.0-rc1.m\n",
			wantMajor: 0, wantMinor: 51, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "nightly build with dirty suffix",
			output:    "sbx version v0.50.0-1408-g86a77a6efc-dirty\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "dirty local build on v0.50.0",
			output:    "sbx version v0.50.0+dirty\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "post-tag build after rc1",
			output:    "sbx version v0.50.0-rc1-12-g6b595df4e3\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantDevSuffix: true, wantOK: true,
		},
		{
			name:      "non-hex git-like suffix is not a post-tag dev build",
			output:    "sbx version v0.50.0-1-g123xyz\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantDevSuffix: false, wantOK: true,
		},
		{
			name:      "v0.51.0 release",
			output:    "sbx version v0.51.0 abcdef123456\n",
			wantMajor: 0, wantMinor: 51, wantPatch: 0, wantOK: true,
		},
		{
			name:      "v0.51.0-rc1 first v3 default",
			output:    "sbx version v0.51.0-rc1 abcdef123456\n",
			wantMajor: 0, wantMinor: 51, wantPatch: 0, wantOK: true,
		},
		{
			name:      "v0.51.0-rc6 with homebrew suffix",
			output:    "sbx version v0.51.0-rc6 abcdef (Homebrew docker/tap/sbx 0.51.0-rc6)\n",
			wantMajor: 0, wantMinor: 51, wantPatch: 0, wantOK: true,
		},
		{
			name:      "v0.50.1 legacy release",
			output:    "sbx version v0.50.1 abcdef\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 1, wantOK: true,
		},
		{
			name:      "v0.50.0-rc2 legacy prerelease",
			output:    "sbx version v0.50.0-rc2 abcdef\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantOK: true,
		},
		{
			name:      "v0.49.2 pre-v3 release",
			output:    "sbx version v0.49.2 abcdef\n",
			wantMajor: 0, wantMinor: 49, wantPatch: 2, wantOK: true,
		},
		{
			name:      "v1.0.0-alpha.1 major release",
			output:    "sbx version v1.0.0-alpha.1\n",
			wantMajor: 1, wantMinor: 0, wantPatch: 0, wantOK: true,
		},
		{
			name:      "bare version without v prefix",
			output:    "0.52.3\n",
			wantMajor: 0, wantMinor: 52, wantPatch: 3, wantOK: true,
		},
		{
			name:      "leading blank lines",
			output:    "\n  \nsbx version v0.53.0\n",
			wantMajor: 0, wantMinor: 53, wantPatch: 0, wantOK: true,
		},
		{
			name:   "unstamped dev build v0.0.0+unknown",
			output: "sbx version v0.0.0+unknown\n",
			wantOK: false,
		},
		{
			name:   "unstamped dirty build v0.0.0.m",
			output: "sbx version v0.0.0.m\n",
			wantOK: false,
		},
		{
			name:   "unstamped dev build ignores homebrew version suffix",
			output: "sbx version v0.0.0+unknown (Homebrew docker/tap/sbx 0.50.0)\n",
			wantOK: false,
		},
		{
			name:   "warning banner on stdout does not false-positive",
			output: "Warning: update available v0.56.0\n",
			wantOK: false,
		},
		{
			name:   "unparseable dev string",
			output: "sbx version dev\n",
			wantOK: false,
		},
		{
			name:   "empty output",
			output: "",
			wantOK: false,
		},
		{
			name:   "two-part version rejected",
			output: "sbx version v0.51\n",
			wantOK: false,
		},
		{
			name:   "missing delimiter before suffix rejected",
			output: "sbx version v0.51.0beta1\n",
			wantOK: false,
		},
		{
			name:   "signed digit rejected",
			output: "sbx version v0.+51.0\n",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := parseSBXVersion(tt.output)
			assert.Equal(t, tt.wantOK, got.ok)
			assert.Equal(t, tt.wantMajor, got.major)
			assert.Equal(t, tt.wantMinor, got.minor)
			assert.Equal(t, tt.wantPatch, got.patch)
			assert.Equal(t, tt.wantDevSuffix, got.devSuffix)
		})
	}
}

func TestParseDefaultWorkloadHelpV3(t *testing.T) {
	t.Parallel()

	errExit1 := errors.New("exit status 1")

	tests := []struct {
		name   string
		stdout string
		stderr string
		runErr error
		wantV3 bool
		wantOK bool
	}{
		{
			name:   "sbx v0.56 unknown help topic on stderr with exit 1",
			stderr: "error: sbx: unknown help topic: create docker-agent\n  try: sbx create --help\n",
			runErr: errExit1,
			wantV3: true,
			wantOK: true,
		},
		{
			name:   "cobra unknown help topic with exit 0 is v3 not v2",
			stdout: "Unknown help topic [`create` `docker-agent`]\nUsage:\n  sbx create [flags]\n",
			runErr: nil,
			wantV3: true,
			wantOK: true,
		},
		{
			name:   "cobra unknown help topic on stderr with exit 0",
			stderr: "Unknown help topic [`docker-agent`]\n",
			stdout: "Usage:\n  sbx create AGENT|SANDBOX_KIT [PATH...] [flags]\n",
			runErr: nil,
			wantV3: true,
			wantOK: true,
		},
		{
			name:   "embedded v2 create docker-agent usage block",
			stdout: "Description:\n  Create a sandbox for docker-agent.\n\nUsage:\n  sbx create docker-agent [PATH...] [flags]\n\nExamples:\n  sbx create docker-agent .\n",
			runErr: nil,
			wantV3: false,
			wantOK: true,
		},
		{
			name:   "embedded v2 inline usage line",
			stdout: "Usage: sbx create docker-agent [PATH...] [flags]\n",
			runErr: nil,
			wantV3: false,
			wantOK: true,
		},
		{
			name: "parent create help mentioning create docker-agent only in examples is inconclusive",
			stdout: "Description:\n  Create a sandbox with sbx create docker-agent.\n\n" +
				"Usage:\n  sbx create AGENT|SANDBOX_KIT [PATH...] [flags]\n  sbx create COMMAND\n\n" +
				"Examples:\n  sbx create docker-agent .\n",
			runErr: nil,
			wantV3: false,
			wantOK: false,
		},
		{
			name:   "prefix collision in usage line is inconclusive",
			stdout: "Usage:\n  sbx create docker-agent-extra [PATH...] [flags]\n",
			runErr: nil,
			wantV3: false,
			wantOK: false,
		},
		{
			name:   "unknown help topic for parent create without docker-agent is inconclusive",
			stderr: "error: sbx: unknown help topic: create\n",
			runErr: errExit1,
			wantV3: false,
			wantOK: false,
		},
		{
			name:   "unknown help topic for different token prefix is inconclusive",
			stderr: "error: sbx: unknown help topic: create docker-agent-extra\n",
			runErr: errExit1,
			wantV3: false,
			wantOK: false,
		},
		{
			name:   "non-zero exit with usage output is inconclusive",
			stdout: "Usage:\n  sbx create docker-agent [PATH...] [flags]\n",
			runErr: errExit1,
			wantV3: false,
			wantOK: false,
		},
		{
			name:   "generic command failure is inconclusive",
			stderr: "error: daemon unavailable\n",
			runErr: errExit1,
			wantV3: false,
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotV3, gotOK := parseDefaultWorkloadHelpV3(tt.stdout, tt.stderr, tt.runErr)
			assert.Equal(t, tt.wantV3, gotV3)
			assert.Equal(t, tt.wantOK, gotOK)
		})
	}
}

func TestLoginKitSpecPath(t *testing.T) {
	t.Parallel()

	t.Run("v2 only", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		want := filepath.Join(dir, "spec.yaml")
		require.NoError(t, os.WriteFile(want, []byte("v2"), 0o600))
		got, err := loginKitSpecPath(dir)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("v3 only", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		want := filepath.Join(dir, "gateway.yaml")
		require.NoError(t, os.WriteFile(want, []byte("v3"), 0o600))
		got, err := loginKitSpecPath(dir)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("ambiguous both descriptors", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "spec.yaml"), []byte("v2"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "gateway.yaml"), []byte("v3"), 0o600))
		_, err := loginKitSpecPath(dir)
		require.ErrorContains(t, err, "ambiguous login kit")
	})

	t.Run("missing descriptor", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		_, err := loginKitSpecPath(dir)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}
