package sandbox

import (
	"archive/zip"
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
		wantPostTag                     bool
		wantOK                          bool
	}{
		{
			name:      "user dev build after v0.56",
			output:    "sbx version v0.56.0-3201-g1dc0d70747 1dc0d707472f1dba7aaf6aec0e3503de973c0026 (build 49453180645.1)\n",
			wantMajor: 0, wantMinor: 56, wantPatch: 0, wantPostTag: true, wantOK: true,
		},
		{
			name:      "nightly build anchored on v0.50.0",
			output:    "sbx version v0.50.0-1408-g86a77a6efc 86a77a6efc\n",
			wantMajor: 0, wantMinor: 50, wantPatch: 0, wantPostTag: true, wantOK: true,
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
			name:      "v0.49.2 pre-shortcuts release",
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
			name:   "unstamped dev build ignores homebrew version suffix",
			output: "sbx version v0.0.0+unknown (Homebrew docker/tap/sbx 0.50.0)\n",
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
			assert.Equal(t, tt.wantPostTag, got.postTag)
		})
	}
}

func TestExtractUnconsumedKitArgKeys(t *testing.T) {
	t.Parallel()

	msg := `error: --kit-arg mixin_a: no kit declares this argument (available: version); --kit-arg other.flag: no kit named "other" was resolved (kits: my-kit); --kit-arg my-kit.extra: kit "my-kit" declares no argument "extra"`
	keys := extractUnconsumedKitArgKeys(msg)
	assert.Equal(t, map[string]bool{
		"mixin_a":      true,
		"other.flag":   true,
		"my-kit.extra": true,
	}, keys)

	// Missing required arg hints ("--kit-arg foo=<value>") must not be treated as unconsumed.
	unresolved := `error: kit "my-kit" requires an argument: version; supply it and re-run: --kit-arg version=<value>`
	assert.Nil(t, extractUnconsumedKitArgKeys(unresolved))
}

func TestDetectDirKitV3(t *testing.T) {
	t.Parallel()

	writeFiles := func(t *testing.T, files map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		for name, content := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
		}
		return dir
	}

	tests := []struct {
		name    string
		files   map[string]string
		wantV3  bool
		wantErr string
	}{
		{
			name:   "v2 spec.yaml",
			files:  map[string]string{"spec.yaml": "schemaVersion: \"2\"\nkind: sandbox\nname: docker-agent\n"},
			wantV3: false,
		},
		{
			name:   "v1 spec.yaml",
			files:  map[string]string{"spec.yaml": "schemaVersion: \"1\"\nkind: sandbox\nname: docker-agent\n"},
			wantV3: false,
		},
		{
			name:   "legacy spec.yml",
			files:  map[string]string{"spec.yml": "schemaVersion: \"2\"\nkind: sandbox\n"},
			wantV3: false,
		},
		{
			name: "legacy spec.yaml masks v3 descriptor",
			files: map[string]string{
				"spec.yaml":         "schemaVersion: \"2\"\nkind: sandbox\n",
				"docker-agent.yaml": "# syntax=docker/sandbox-kit:3\nschemaVersion: \"3\"\nkind: workload\n",
			},
			wantV3: false,
		},
		{
			name:   "v3 yaml descriptor",
			files:  map[string]string{"docker-agent.yaml": "# syntax=docker/sandbox-kit:3\nschemaVersion: \"3\"\nkind: workload\n"},
			wantV3: true,
		},
		{
			name:   "v3 spec.yaml descriptor",
			files:  map[string]string{"spec.yaml": "# syntax=docker/sandbox-kit:3\nschemaVersion: \"3\"\nkind: workload\n"},
			wantV3: true,
		},
		{
			name: "v3 dockerfile comment descriptor",
			files: map[string]string{
				"docker-agent.dockerfile": "# syntax=docker/sandbox-kit:3\n# kit:\n#   schemaVersion: \"3\"\n#   kind: workload\nFROM scratch\n",
			},
			wantV3: true,
		},
		{
			name: "ambiguous multiple v3 descriptors",
			files: map[string]string{
				"a.yaml": "schemaVersion: \"3\"\nkind: workload\n",
				"b.yaml": "schemaVersion: \"3\"\nkind: workload\n",
			},
			wantErr: "multiple v3 descriptors",
		},
		{
			name:    "empty directory",
			files:   map[string]string{},
			wantErr: "no recognizable kit descriptor",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := writeFiles(t, tt.files)
			v3, err := detectDirKitV3(dir)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantV3, v3)
		})
	}
}

func TestDetectZipKitV3(t *testing.T) {
	t.Parallel()

	writeZip := func(t *testing.T, filename string, files map[string]string) string {
		t.Helper()
		zipPath := filepath.Join(t.TempDir(), filename)
		f, err := os.Create(zipPath)
		require.NoError(t, err)
		zw := zip.NewWriter(f)
		for name, content := range files {
			w, err := zw.Create(name)
			require.NoError(t, err)
			_, err = w.Write([]byte(content))
			require.NoError(t, err)
		}
		require.NoError(t, zw.Close())
		require.NoError(t, f.Close())
		return zipPath
	}

	t.Run("v2 zip", func(t *testing.T) {
		t.Parallel()
		p := writeZip(t, "kit.zip", map[string]string{"spec.yaml": "schemaVersion: \"2\"\nkind: sandbox\n"})
		v3, err := detectZipKitV3(p)
		require.NoError(t, err)
		assert.False(t, v3)
	})

	t.Run("v2 zip without .zip suffix", func(t *testing.T) {
		t.Parallel()
		p := writeZip(t, "kit-archive", map[string]string{"spec.yaml": "schemaVersion: \"2\"\nkind: sandbox\n"})
		v3, err := NewBackend(false).detectShortcutKitV3(t.Context(), p, nil)
		require.NoError(t, err)
		assert.False(t, v3)
	})

	t.Run("v3 zip without .zip suffix", func(t *testing.T) {
		t.Parallel()
		p := writeZip(t, "kit-v3-bundle", map[string]string{"docker-agent.yaml": "schemaVersion: \"3\"\nkind: workload\n"})
		v3, err := NewBackend(false).detectShortcutKitV3(t.Context(), p, nil)
		require.NoError(t, err)
		assert.True(t, v3)
	})

	t.Run("v2 spec masks v3 yaml regardless of order", func(t *testing.T) {
		t.Parallel()
		p := writeZip(t, "kit.zip", map[string]string{
			"a-v3.yaml": "schemaVersion: \"3\"\nkind: workload\n",
			"spec.yaml": "schemaVersion: \"2\"\nkind: sandbox\n",
		})
		v3, err := detectZipKitV3(p)
		require.NoError(t, err)
		assert.False(t, v3)
	})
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
