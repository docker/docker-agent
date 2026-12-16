package sandbox_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/paths"
	"github.com/docker/docker-agent/pkg/sandbox"
)

// loginKitSpec mirrors the subset of the sbx kit schema the generated
// spec must produce; parsing (rather than substring-matching) the YAML
// catches host values that would alter the document structure.
type loginKitSpec struct {
	SchemaVersion string `yaml:"schemaVersion"`
	Kind          string `yaml:"kind"`
	Name          string `yaml:"name"`
	Credentials   []struct {
		Service string `yaml:"service"`
		APIKey  struct {
			Name         string `yaml:"name"`
			ProxyManaged bool   `yaml:"proxyManaged"`
			Inject       []struct {
				Domain string `yaml:"domain"`
				Header string `yaml:"header"`
				Format string `yaml:"format"`
			} `yaml:"inject"`
		} `yaml:"apiKey"`
	} `yaml:"credentials"`
}

func TestLoginKit_DockerGateway(t *testing.T) {
	cacheDir := t.TempDir()
	paths.SetCacheDir(cacheDir)
	t.Cleanup(func() { paths.SetCacheDir("") })

	dir, err := sandbox.LoginKit("https://api.docker.com/v1/gateway?x=1", false)
	require.NoError(t, err)
	require.NotEmpty(t, dir)
	assert.Equal(t, filepath.Join(cacheDir, "sandbox-login-kit", "api.docker.com"), dir)

	data, err := os.ReadFile(filepath.Join(dir, "spec.yaml"))
	require.NoError(t, err)

	var spec loginKitSpec
	require.NoError(t, yaml.Unmarshal(data, &spec))
	assert.Equal(t, "2", spec.SchemaVersion)
	assert.Equal(t, "mixin", spec.Kind)
	assert.Equal(t, "docker-agent-gateway-auth", spec.Name)
	require.Len(t, spec.Credentials, 1)
	cred := spec.Credentials[0]
	assert.Equal(t, "sbx-login", cred.Service)
	assert.Equal(t, "DOCKER_TOKEN", cred.APIKey.Name)
	assert.True(t, cred.APIKey.ProxyManaged)
	require.Len(t, cred.APIKey.Inject, 1)
	assert.Equal(t, "api.docker.com", cred.APIKey.Inject[0].Domain)
	assert.Equal(t, "Authorization", cred.APIKey.Inject[0].Header)
	assert.Equal(t, "Bearer %s", cred.APIKey.Inject[0].Format)
}

func TestLoginKit_HostIsLowercasedAndPortStripped(t *testing.T) {
	cacheDir := t.TempDir()
	paths.SetCacheDir(cacheDir)
	t.Cleanup(func() { paths.SetCacheDir("") })

	dir, err := sandbox.LoginKit("https://Gateway.Docker.com:443/proxy", false)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(cacheDir, "sandbox-login-kit", "gateway.docker.com"), dir)
}

func TestLoginKit_RejectedGateways(t *testing.T) {
	t.Parallel()

	// The sandbox proxy only ever injects the login token into
	// docker.com hosts over HTTPS, and the hostname is interpolated
	// into YAML / used as a directory name — anything else must not
	// produce a kit.
	for _, gateway := range []string{
		"",
		"https://models.example.com",
		"http://api.docker.com",           // plaintext
		"https://notdocker.com",           // suffix trickery
		"https://docker.com.evil.example", // prefix trickery
		"http://localhost:8080",
		"::bogus::",
		// url.Parse accepts these, but the hosts are not conventional
		// DNS names and would alter the generated YAML structure.
		"https://!x.docker.com",
		"https://&x.docker.com",
		"https://*x.docker.com",
		"https://-x.docker.com",
	} {
		dir, err := sandbox.LoginKit(gateway, false)
		require.NoError(t, err, "gateway %q", gateway)
		assert.Empty(t, dir, "gateway %q must not produce a login kit", gateway)
	}
}

func TestLoginKitV3(t *testing.T) {
	paths.SetCacheDir(t.TempDir())
	t.Cleanup(func() { paths.SetCacheDir("") })
	dir, err := sandbox.LoginKit("https://api.docker.com", true)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(dir, "gateway.yaml"))
	require.NoError(t, err)
	var spec struct {
		Version      string `yaml:"schemaVersion"`
		Kind         string `yaml:"kind"`
		Capabilities []struct {
			Type   string         `yaml:"type"`
			Config map[string]any `yaml:"config"`
		} `yaml:"capabilities"`
	}
	require.NoError(t, yaml.Unmarshal(data, &spec))
	assert.Equal(t, "3", spec.Version)
	assert.Equal(t, "mixin", spec.Kind)
	require.Len(t, spec.Capabilities, 2)
	assert.Equal(t, "com.docker.sandbox/network-policy@1", spec.Capabilities[0].Type)
	assert.Equal(t, "com.docker.sandbox/credential@1", spec.Capabilities[1].Type)
	assert.Equal(t, "runtime", spec.Capabilities[1].Config["phase"])
	assert.Equal(t, "sbx-login", spec.Capabilities[1].Config["service"])
	_, err = os.Stat(filepath.Join(dir, "spec.yaml"))
	assert.True(t, os.IsNotExist(err), "a legacy descriptor would mask v3 source detection")
}

func TestBackendLoginKit_SelectsFormatByVersionAndHelpProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sbx stub")
	}

	const (
		helpEmbeddedV2     = "printf 'Usage:\\n  sbx create docker-agent [PATH...] [flags]\\n'"
		helpExtractedV3    = "printf 'error: sbx: unknown help topic: create docker-agent\\n' >&2; exit 1"
		helpCobraExitZero  = "printf 'Unknown help topic [`create` `docker-agent`]\\nUsage:\\n  sbx create [flags]\\n'"
		helpParentExamples = "printf 'Usage:\\n  sbx create AGENT [PATH...] [flags]\\n\\nExamples:\\n  sbx create docker-agent .\\n'"
	)

	tests := []struct {
		name              string
		versionOut        string
		versionStderr     string
		versionFail       bool
		helpBody          string
		opts              sandbox.Options
		skipCheckAvail    bool
		wantV3            bool
		wantErrContains   []string
		wantNoVersionCall bool
		wantHelpCall      bool
	}{
		{
			name:         "v0.56 dev build probes help and selects v3",
			versionOut:   "sbx version v0.56.0-3201-g1dc0d70747 1dc0d70747 (build 49453180645.1)",
			helpBody:     helpExtractedV3,
			wantV3:       true,
			wantHelpCall: true,
		},
		{
			name:            "v0.56 dev build with inconclusive help returns actionable error",
			versionOut:      "sbx version v0.56.0-3201-g1dc0d70747 1dc0d70747",
			helpBody:        helpParentExamples,
			wantErrContains: []string{"cannot determine", "v0.56.0-3201-g1dc0d70747", "inconclusive", "--sandbox-kit"},
			wantHelpCall:    true,
		},
		{
			name:       "v0.56.0 clean release uses v3 directly from cached version",
			versionOut: "sbx version v0.56.0 abcdef",
			// Even if a future clean release exposed `help create docker-agent`, tagged version >= 0.51 wins.
			helpBody: helpEmbeddedV2,
			wantV3:   true,
		},
		{
			name:         "pre-extraction dev build stamped from newer stable tag v0.55.1 uses v2 via help probe",
			versionOut:   "sbx version v0.55.1-0-g6449339abc 6449339abc",
			helpBody:     helpEmbeddedV2,
			wantV3:       false,
			wantHelpCall: true,
		},
		{
			name:         "dirty nightly v0.50.0-1408-g86a77a6efc.m with extracted v3 default uses v3 via help probe",
			versionOut:   "sbx version v0.50.0-1408-g86a77a6efc.m 86a77a6efc",
			helpBody:     helpExtractedV3,
			wantV3:       true,
			wantHelpCall: true,
		},
		{
			name:         "dirty v0.50.0.m build with extracted v3 default uses v3 via help probe",
			versionOut:   "sbx version v0.50.0.m",
			helpBody:     helpExtractedV3,
			wantV3:       true,
			wantHelpCall: true,
		},
		{
			name:       "v0.51.0-rc1 prerelease uses v3 directly from version",
			versionOut: "sbx version v0.51.0-rc1 abcdef",
			wantV3:     true,
		},
		{
			name:       "v0.51.0 release uses v3 directly from version",
			versionOut: "sbx version v0.51.0 abcdef",
			wantV3:     true,
		},
		{
			name:       "v1.0.0 major release uses v3 directly from version",
			versionOut: "sbx version v1.0.0 abcdef",
			wantV3:     true,
		},
		{
			name:       "v0.50.1 legacy release uses v2 directly from version",
			versionOut: "sbx version v0.50.1 abcdef",
			wantV3:     false,
		},
		{
			name:       "v0.50.0-rc2 legacy prerelease uses v2 directly from version",
			versionOut: "sbx version v0.50.0-rc2 abcdef",
			wantV3:     false,
		},
		{
			name:       "v0.49.2 legacy release uses v2 even if help lacks create docker-agent",
			versionOut: "sbx version v0.49.2 abcdef",
			helpBody:   helpExtractedV3,
			wantV3:     false,
		},
		{
			name:         "nightly v0.50.0-1408-g86a77a6efc with extracted v3 default uses v3 via help probe",
			versionOut:   "sbx version v0.50.0-1408-g86a77a6efc 86a77a6efc",
			helpBody:     helpExtractedV3,
			wantV3:       true,
			wantHelpCall: true,
		},
		{
			name:         "nightly v0.50.0-10-gabcdef with embedded v2 default uses v2 via help probe",
			versionOut:   "sbx version v0.50.0-10-gabcdef abcdef",
			helpBody:     helpEmbeddedV2,
			wantV3:       false,
			wantHelpCall: true,
		},
		{
			name:         "nightly v0.50.0-1408-g86a77a6efc with cobra exit-0 unknown help topic uses v3",
			versionOut:   "sbx version v0.50.0-1408-g86a77a6efc 86a77a6efc",
			helpBody:     helpCobraExitZero,
			wantV3:       true,
			wantHelpCall: true,
		},
		{
			name:            "nightly v0.50.0-1408-g86a77a6efc with inconclusive help returns actionable error",
			versionOut:      "sbx version v0.50.0-1408-g86a77a6efc 86a77a6efc",
			helpBody:        helpParentExamples,
			wantErrContains: []string{"cannot determine", "v0.50.0-1408-g86a77a6efc", "inconclusive", "--sandbox-kit"},
			wantHelpCall:    true,
		},
		{
			name:            "nightly v0.50.0-1408-g86a77a6efc with failing help probe returns actionable error",
			versionOut:      "sbx version v0.50.0-1408-g86a77a6efc 86a77a6efc",
			helpBody:        "printf 'error: unexpected help failure\\n' >&2; exit 1",
			wantErrContains: []string{"cannot determine", "v0.50.0-1408-g86a77a6efc", "unexpected help failure", "--sandbox-kit"},
			wantHelpCall:    true,
		},
		{
			name:         "unstamped v0.0.0+unknown built from v0.50.1 embedded v2 uses v2 via help probe",
			versionOut:   "sbx version v0.0.0+unknown",
			helpBody:     helpEmbeddedV2,
			wantV3:       false,
			wantHelpCall: true,
		},
		{
			name:         "unstamped v0.0.0+unknown built from extracted v3 main uses v3 via help probe",
			versionOut:   "sbx version v0.0.0+unknown",
			helpBody:     helpExtractedV3,
			wantV3:       true,
			wantHelpCall: true,
		},
		{
			name:            "unstamped v0.0.0+unknown with inconclusive help returns actionable error",
			versionOut:      "sbx version v0.0.0+unknown",
			helpBody:        helpParentExamples,
			wantErrContains: []string{"cannot determine", "v0.0.0+unknown", "inconclusive", "--sandbox-kit"},
			wantHelpCall:    true,
		},
		{
			name:            "unparseable version with failing help returns actionable error",
			versionOut:      "sbx version dev",
			helpBody:        "printf 'error: daemon unavailable\\n' >&2; exit 1",
			wantErrContains: []string{"cannot determine", "sbx version dev", "daemon unavailable", "--sandbox-kit"},
			wantHelpCall:    true,
		},
		{
			name:            "empty version output with inconclusive help returns actionable error",
			versionOut:      "",
			helpBody:        helpParentExamples,
			wantErrContains: []string{"cannot determine", "empty sbx version output", "inconclusive", "--sandbox-kit"},
			wantHelpCall:    true,
		},
		{
			name:          "stderr noise on sbx version does not corrupt parsing",
			versionOut:    "sbx version v0.50.1 abcdef",
			versionStderr: "warning: update available v0.56.0",
			wantV3:        false,
		},
		{
			name:           "lazy version query works when CheckAvailable was not called first",
			versionOut:     "sbx version v0.56.0 abcdef",
			skipCheckAvail: true,
			wantV3:         true,
		},
		{
			name:            "lazy version query failure returns error without probing help",
			versionStderr:   "sbx broken",
			versionFail:     true,
			skipCheckAvail:  true,
			wantErrContains: []string{"querying sbx version", "sbx broken"},
		},
		{
			name:              "explicit workload always uses v3 without querying sbx",
			versionOut:        "sbx version v0.49.2 abcdef",
			opts:              sandbox.Options{Workload: "docker/workload:v3"},
			skipCheckAvail:    true,
			wantV3:            true,
			wantNoVersionCall: true,
		},
	}

	const gateway = "https://ai-backend-service-stage.docker.com/proxy"

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cacheDir := t.TempDir()
			paths.SetCacheDir(cacheDir)
			t.Cleanup(func() { paths.SetCacheDir("") })

			fakeDir := t.TempDir()
			callsFile := filepath.Join(fakeDir, "calls")
			helpBody := tt.helpBody
			if helpBody == "" {
				helpBody = "exit 99"
			}
			versionBody := fmt.Sprintf("printf '%%s\\n' %q", tt.versionOut)
			if tt.versionOut == "" {
				versionBody = ":"
			}
			if tt.versionStderr != "" {
				versionBody = fmt.Sprintf("printf '%%s\\n' %q >&2; %s", tt.versionStderr, versionBody)
			}
			if tt.versionFail {
				versionBody += "; exit 1"
			}

			// Unexpected subcommands (including settings and kit inspect) fail loudly.
			writeMockScript(t, fakeDir, "sbx", fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
case "$1" in
  version) %s ;;
  help) %s ;;
  *) exit 99 ;;
esac`, callsFile, versionBody, helpBody))
			t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			backend := sandbox.NewBackend(false)
			if !tt.skipCheckAvail {
				require.NoError(t, backend.CheckAvailable(t.Context()))
			}

			dir, err := backend.LoginKit(t.Context(), gateway, tt.opts)
			if len(tt.wantErrContains) > 0 {
				require.Error(t, err)
				assert.Empty(t, dir)
				for _, substr := range tt.wantErrContains {
					require.ErrorContains(t, err, substr)
				}
				_, statErr := os.Stat(filepath.Join(cacheDir, "sandbox-login-kit"))
				assert.True(t, os.IsNotExist(statErr), "failed detection must not materialize login kit")
			} else {
				require.NoError(t, err)

				wantDir := filepath.Join(cacheDir, "sandbox-login-kit", "ai-backend-service-stage.docker.com")
				wantFile := "spec.yaml"
				if tt.wantV3 {
					wantDir += "-v3"
					wantFile = "gateway.yaml"
				}
				assert.Equal(t, wantDir, dir)
				_, err = os.Stat(filepath.Join(dir, wantFile))
				require.NoError(t, err, "expected %s in %s", wantFile, dir)
			}

			callsBytes, _ := os.ReadFile(callsFile)
			calls := string(callsBytes)
			if tt.wantNoVersionCall {
				assert.NotContains(t, calls, "version")
			} else {
				// CheckAvailable caches version output so LoginKit does not re-run sbx version.
				assert.Equal(t, 1, strings.Count(calls, "version"))
			}
			if tt.wantHelpCall {
				assert.Contains(t, calls, "help create docker-agent")
			} else {
				assert.NotContains(t, calls, "help ")
			}
			assert.NotContains(t, calls, "settings")
			assert.NotContains(t, calls, "kit ")
		})
	}
}

func TestBackendLoginKit_CanceledContextPropagatesOnProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sbx stub")
	}

	cacheDir := t.TempDir()
	paths.SetCacheDir(cacheDir)
	t.Cleanup(func() { paths.SetCacheDir("") })

	fakeDir := t.TempDir()
	writeMockScript(t, fakeDir, "sbx", `
case "$1" in
  version) printf 'sbx version v0.50.0-1408-g86a77a6efc\n' ;;
  help) printf 'error: sbx: unknown help topic: create docker-agent\n' >&2; exit 1 ;;
  *) exit 99 ;;
esac`)
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	backend := sandbox.NewBackend(false)
	require.NoError(t, backend.CheckAvailable(t.Context()))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	dir, err := backend.LoginKit(ctx, "https://api.docker.com/proxy", sandbox.Options{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, dir)
}

func TestBackendLoginKit_NonDockerGatewaySkipsProbes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sbx stub")
	}

	fakeDir := t.TempDir()
	writeMockScript(t, fakeDir, "sbx", "exit 99")
	t.Setenv("PATH", fakeDir)

	backend := sandbox.NewBackend(false)
	for _, gw := range []string{"", "http://localhost:8080", "https://models.example.com/proxy"} {
		dir, err := backend.LoginKit(t.Context(), gw, sandbox.Options{})
		require.NoError(t, err)
		assert.Empty(t, dir)
	}
}
