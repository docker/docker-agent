package sandbox_test

import (
	"archive/zip"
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

func TestBackendLoginKit_SelectsFormatByVersionAndShortcut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sbx stub")
	}

	v2LocalDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(v2LocalDir, "spec.yaml"),
		[]byte("schemaVersion: \"2\"\nkind: sandbox\nname: docker-agent\n"), 0o600))

	v3LocalDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(v3LocalDir, "docker-agent.yaml"),
		[]byte("# syntax=docker/sandbox-kit:3\nschemaVersion: \"3\"\nkind: workload\n"), 0o600))

	// Extensionless local ZIP archive (sbx classifies any regular file as RefZIP).
	v2ZipNoExt := filepath.Join(t.TempDir(), "legacy-docker-agent-archive")
	{
		f, err := os.Create(v2ZipNoExt)
		require.NoError(t, err)
		zw := zip.NewWriter(f)
		w, err := zw.Create("spec.yaml")
		require.NoError(t, err)
		_, err = w.Write([]byte("schemaVersion: \"2\"\nkind: sandbox\nname: docker-agent\n"))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		require.NoError(t, f.Close())
	}

	const (
		helpEmbeddedV2  = "printf 'Usage:\\n  sbx create docker-agent [PATH...] [flags]\\n'"
		helpExtractedV3 = "printf 'error: sbx: unknown help topic: create docker-agent\\n' >&2; exit 1"
	)

	tests := []struct {
		name               string
		versionOut         string
		versionStderr      string
		helpBody           string
		shortcutJSON       string
		shortcutFail       bool
		inspectBody        string
		opts               sandbox.Options
		wantV3             bool
		wantErr            string
		wantNoSettingsCall bool
		wantNoVersionCall  bool
	}{
		{
			name:         "v0.56 dev build with empty shortcut uses v3",
			versionOut:   "sbx version v0.56.0-3201-g1dc0d70747 1dc0d70747 (build 49453180645.1)",
			helpBody:     helpExtractedV3,
			shortcutJSON: `{"key":"kit.shortcuts.docker-agent","value":""}`,
			wantV3:       true,
		},
		{
			name:         "nightly v0.50.0-1408-g86a77a6efc with extracted v3 default uses v3",
			versionOut:   "sbx version v0.50.0-1408-g86a77a6efc 86a77a6efc",
			helpBody:     helpExtractedV3,
			shortcutJSON: `{"value":""}`,
			wantV3:       true,
		},
		{
			name:         "unstamped v0.0.0+unknown built from v0.50.1 embedded v2 uses v2",
			versionOut:   "sbx version v0.0.0+unknown",
			helpBody:     helpEmbeddedV2,
			shortcutJSON: `{"value":""}`,
			wantV3:       false,
		},
		{
			name:         "unstamped v0.0.0+unknown built from extracted v3 main uses v3",
			versionOut:   "sbx version v0.0.0+unknown",
			helpBody:     helpExtractedV3,
			shortcutJSON: `{"value":""}`,
			wantV3:       true,
		},
		{
			name:         "v0.51.0-rc1 prerelease uses v3 (version fallback)",
			versionOut:   "sbx version v0.51.0-rc1 abcdef",
			shortcutJSON: `{"value":""}`,
			wantV3:       true,
		},
		{
			name:         "v0.51.0 release uses v3 (version fallback)",
			versionOut:   "sbx version v0.51.0 abcdef",
			shortcutJSON: `{"value":""}`,
			wantV3:       true,
		},
		{
			name:         "v0.50.1 legacy release uses v2",
			versionOut:   "sbx version v0.50.1 abcdef",
			helpBody:     helpEmbeddedV2,
			shortcutJSON: `{"value":""}`,
			wantV3:       false,
		},
		{
			name:         "v0.50.0-rc2 legacy prerelease uses v2 (version fallback)",
			versionOut:   "sbx version v0.50.0-rc2 abcdef",
			shortcutJSON: `{"value":""}`,
			wantV3:       false,
		},
		{
			name:               "v0.49.2 pre-shortcuts release uses v2 without querying settings",
			versionOut:         "sbx version v0.49.2 abcdef",
			helpBody:           helpEmbeddedV2,
			wantV3:             false,
			wantNoSettingsCall: true,
		},
		{
			name:         "unparseable version defaults to v3 when help probe is inconclusive",
			versionOut:   "sbx version dev",
			shortcutFail: true,
			wantV3:       true,
		},
		{
			name:          "stderr noise on sbx version does not corrupt parsing",
			versionOut:    "sbx version v0.50.1 abcdef",
			versionStderr: "warning: update available v0.56.0",
			shortcutJSON:  `{"value":""}`,
			wantV3:        false,
		},
		{
			name:               "explicit workload always uses v3 even on pre-0.51 sbx",
			versionOut:         "sbx version v0.49.2 abcdef",
			opts:               sandbox.Options{Workload: "docker/workload:v3"},
			wantV3:             true,
			wantNoSettingsCall: true,
			wantNoVersionCall:  true,
		},
		{
			name:         "local v2 shortcut overrides v0.56 default to v2",
			versionOut:   "sbx version v0.56.0-3201-g1dc0d70747",
			shortcutJSON: fmt.Sprintf(`{"value":%q}`, v2LocalDir),
			wantV3:       false,
		},
		{
			name:         "local v2 ZIP shortcut without .zip suffix overrides v0.56 default to v2",
			versionOut:   "sbx version v0.56.0-3201-g1dc0d70747",
			shortcutJSON: fmt.Sprintf(`{"value":%q}`, v2ZipNoExt),
			wantV3:       false,
		},
		{
			name:         "local v3 shortcut overrides v0.50 default to v3",
			versionOut:   "sbx version v0.50.1",
			shortcutJSON: fmt.Sprintf(`{"value":%q}`, v3LocalDir),
			wantV3:       true,
		},
		{
			name:         "OCI v2 shortcut overrides v0.56 default to v2",
			versionOut:   "sbx version v0.56.0",
			shortcutJSON: `{"value":"myorg/docker-agent-v2:latest"}`,
			inspectBody:  `printf '{"schemaVersion":"2","kind":"sandbox"}\n'`,
			wantV3:       false,
		},
		{
			name:         "OCI v3 shortcut overrides v0.50 default to v3",
			versionOut:   "sbx version v0.50.1",
			shortcutJSON: `{"value":"docker.io/sbx/docker-agent:latest"}`,
			inspectBody:  `printf '{"schemaVersion":"3","kind":"sandbox"}\n'`,
			wantV3:       true,
		},
		{
			name:         "OCI v2 shortcut requiring kit-arg succeeds when launch supplies both base and padded mixin args",
			versionOut:   "sbx version v0.56.0",
			shortcutJSON: `{"value":"myorg/v2-arg-agent:latest"}`,
			opts: sandbox.Options{
				Kits:    []string{"myorg/v2-mixin:latest"},
				KitArgs: []string{"base_ver=2", "mixin_flag =on", " other.extra =1"},
			},
			// Simulate sbx: kit.ParseArg trims key whitespace before checkKitArgsConsumed,
			// so first call reports normalized keys mixin_flag & other.extra as unconsumed;
			// retry with only base_ver=2 succeeds.
			inspectBody: `
has_base=0; has_unconsumed=0
for arg in "$@"; do
  case "$arg" in
    base_ver=2) has_base=1 ;;
    *mixin_flag*=*|*other.extra*=*) has_unconsumed=1 ;;
  esac
done
if [ "$has_base" -eq 0 ]; then
  printf 'error: kit requires an argument: base_ver\n' >&2
  exit 1
fi
if [ "$has_unconsumed" -eq 1 ]; then
  printf 'error: --kit-arg mixin_flag: no kit declares this argument (available: base_ver); --kit-arg other.extra: no kit named "other" was resolved (kits: docker-agent)\n' >&2
  exit 1
fi
printf '{"schemaVersion":"2","kind":"sandbox"}\n'`,
			wantV3: false,
		},
		{
			name:         "failed inspect on configured shortcut errors instead of silently guessing built-in format",
			versionOut:   "sbx version v0.56.0",
			shortcutJSON: `{"value":"myorg/unreachable:latest"}`,
			inspectBody:  `printf 'error: registry unreachable\n' >&2; exit 1`,
			wantErr:      "determining kit format for kit.shortcuts.docker-agent",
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
			settingsBody := fmt.Sprintf("printf '%%s\\n' %q", tt.shortcutJSON)
			if tt.shortcutFail {
				settingsBody = "exit 1"
			}
			inspectBody := tt.inspectBody
			if inspectBody == "" {
				inspectBody = "exit 1"
			}
			helpBody := tt.helpBody
			if helpBody == "" {
				helpBody = "exit 99"
			}
			versionBody := fmt.Sprintf("printf '%%s\\n' %q", tt.versionOut)
			if tt.versionStderr != "" {
				versionBody = fmt.Sprintf("printf '%%s\\n' %q >&2; printf '%%s\\n' %q", tt.versionStderr, tt.versionOut)
			}

			writeMockScript(t, fakeDir, "sbx", fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
case "$1" in
  version) %s ;;
  help) %s ;;
  settings) %s ;;
  kit) %s ;;
  *) exit 99 ;;
esac`, callsFile, versionBody, helpBody, settingsBody, inspectBody))
			t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			backend := sandbox.NewBackend(false)
			if !tt.wantNoVersionCall {
				require.NoError(t, backend.CheckAvailable(t.Context()))
			}

			dir, err := backend.LoginKit(t.Context(), gateway, tt.opts)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, dir)
				return
			}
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

			callsBytes, _ := os.ReadFile(callsFile)
			calls := string(callsBytes)
			if tt.wantNoVersionCall {
				assert.NotContains(t, calls, "version")
			} else {
				// CheckAvailable caches version output so LoginKit does not re-run sbx version.
				assert.Equal(t, 1, strings.Count(calls, "version"))
			}
			if tt.wantNoSettingsCall {
				assert.NotContains(t, calls, "settings")
			}
		})
	}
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

func TestBackendLoginKitForLaunch_ReusesExistingSandboxDuringRemoteShortcutOutage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sbx stub")
	}

	const gateway = "https://ai-backend-service-stage.docker.com/proxy"
	const tmpl = "docker/docker-agent-sbx-templates:latest"

	cacheDir := t.TempDir()
	paths.SetCacheDir(cacheDir)
	t.Cleanup(func() { paths.SetCacheDir("") })

	workspace, err := sandbox.CanonicalPath(t.TempDir())
	require.NoError(t, err)
	configDir, err := sandbox.CanonicalPath(t.TempDir())
	require.NoError(t, err)

	fakeDir := t.TempDir()
	listingFile := filepath.Join(fakeDir, "listing.json")
	callsFile := filepath.Join(fakeDir, "calls")
	inspectModeFile := filepath.Join(fakeDir, "inspect.mode")
	require.NoError(t, os.WriteFile(listingFile, []byte("[]\n"), 0o600))
	require.NoError(t, os.WriteFile(inspectModeFile, []byte("ok-v2"), 0o600))

	writeMockScript(t, fakeDir, "sbx", fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
case "$1" in
  version) printf 'sbx version v0.50.1 abcdef\n' ;;
  settings) printf '{"key":"kit.shortcuts.docker-agent","value":"myorg/v2-agent:latest"}\n' ;;
  kit)
    if [ "$(cat %q)" = "ok-v2" ]; then
      printf '{"schemaVersion":"2","kind":"sandbox"}\n'
    else
      printf 'error: registry unreachable\n' >&2
      exit 1
    fi
    ;;
  ls) cat %q ;;
  create) ;;
  *) exit 99 ;;
esac`, callsFile, inspectModeFile, listingFile))
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	opts := sandbox.Options{Template: tmpl}

	// Online first run creates the v2 sandbox.
	b1 := sandbox.NewBackend(false)
	require.NoError(t, b1.CheckAvailable(t.Context()))
	v2Kit, err := b1.LoginKitForLaunch(t.Context(), workspace, nil, configDir, gateway, opts)
	require.NoError(t, err)
	assert.False(t, v2Kit.ReuseOnly())
	canonicalV2Kit, err := sandbox.CanonicalPath(v2Kit.Dir())
	require.NoError(t, err)
	v2Name, err := b1.EnsureForLaunch(t.Context(), workspace, nil, configDir, v2Kit, opts)
	require.NoError(t, err)

	// Simulate temporary registry outage: existing v2 sandbox must still be reused.
	require.NoError(t, os.WriteFile(inspectModeFile, []byte("outage"), 0o600))
	require.NoError(t, os.WriteFile(listingFile,
		fmt.Appendf(nil, `[{"name":%q,"workspaces":[%q,%q,%q]}]`, v2Name, workspace, canonicalV2Kit+":ro", configDir+":ro"),
		0o600))

	b2 := sandbox.NewBackend(false)
	require.NoError(t, b2.CheckAvailable(t.Context()))
	reusedKit, err := b2.LoginKitForLaunch(t.Context(), workspace, nil, configDir, gateway, opts)
	require.NoError(t, err)
	assert.True(t, reusedKit.ReuseOnly())
	assert.Equal(t, v2Kit.Dir(), reusedKit.Dir())
	reusedName, err := b2.EnsureForLaunch(t.Context(), workspace, nil, configDir, reusedKit, opts)
	require.NoError(t, err)
	assert.Equal(t, v2Name, reusedName)

	// Disappearance race: if the sandbox disappears between LoginKitForLaunch's
	// listing and EnsureForLaunch's listing, EnsureForLaunch must not create a
	// sandbox with an unverified kit format and must preserve the inspection error.
	require.NoError(t, os.WriteFile(listingFile, []byte("[]\n"), 0o600))
	_, err = b2.EnsureForLaunch(t.Context(), workspace, nil, configDir, reusedKit, opts)
	require.ErrorContains(t, err, "no longer available to reuse")
	require.ErrorContains(t, err, "determining kit format for kit.shortcuts.docker-agent")
	require.ErrorContains(t, err, "registry unreachable")

	// Launch drift: a reuse-only selection must not adopt or create a different launch.
	otherWorkspace, err := sandbox.CanonicalPath(t.TempDir())
	require.NoError(t, err)
	_, err = b2.EnsureForLaunch(t.Context(), otherWorkspace, nil, configDir, reusedKit, opts)
	require.ErrorContains(t, err, "launch configuration changed")
	require.ErrorContains(t, err, "determining kit format for kit.shortcuts.docker-agent")
	require.ErrorContains(t, err, "registry unreachable")

	// Conflicting mounts during outage reuse must still fail without creating.
	require.NoError(t, os.WriteFile(listingFile,
		fmt.Appendf(nil, `[{"name":%q,"workspaces":[%q,%q]}]`, v2Name, workspace, configDir+":ro"),
		0o600))
	_, err = b2.EnsureForLaunch(t.Context(), workspace, nil, configDir, reusedKit, opts)
	require.ErrorContains(t, err, "already exists with different mounts")

	calls, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(calls), "create "), "outage reuse and race failures must not invoke sbx create")

	// Without an existing matching sandbox, outage must fail rather than guess format.
	require.NoError(t, os.WriteFile(listingFile, []byte("[]\n"), 0o600))
	_, err = b2.LoginKitForLaunch(t.Context(), workspace, nil, configDir, gateway, opts)
	require.ErrorContains(t, err, "determining kit format for kit.shortcuts.docker-agent")

	// When both v2 and v3 sandboxes match the same launch, outage must fail as ambiguous.
	v3Kit, err := sandbox.LoginKit(gateway, true)
	require.NoError(t, err)
	canonicalV3Kit, err := sandbox.CanonicalPath(v3Kit)
	require.NoError(t, err)
	v3Name, err := b2.Ensure(t.Context(), workspace, nil, configDir, v3Kit, opts)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(listingFile,
		fmt.Appendf(nil, `[{"name":%q,"workspaces":[%q,%q,%q]},{"name":%q,"workspaces":[%q,%q,%q]}]`,
			v2Name, workspace, canonicalV2Kit+":ro", configDir+":ro",
			v3Name, workspace, canonicalV3Kit+":ro", configDir+":ro"),
		0o600))
	_, err = b2.LoginKitForLaunch(t.Context(), workspace, nil, configDir, gateway, opts)
	require.ErrorContains(t, err, "determining kit format for kit.shortcuts.docker-agent")
}
