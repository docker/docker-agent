package sandbox

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml"

	"github.com/docker/docker-agent/pkg/atomicfile"
	"github.com/docker/docker-agent/pkg/paths"
)

const (
	loginKitV2File = "spec.yaml"
	loginKitV3File = "gateway.yaml"

	// sbx switched the default "docker-agent" workload from an embedded v2 spec
	// to the published v3 kit in v0.51.0-rc1; kit.shortcuts.<agent> shipped in
	// v0.50.0.
	sbxV3DefaultMinor   = 51
	sbxKitShortcutMinor = 50

	maxKitProbeBytes = 1 << 20
)

// remoteShortcutInspectError marks a failure to inspect a remote
// kit.shortcuts.docker-agent reference (e.g. temporary registry or git outage).
type remoteShortcutInspectError struct {
	err error
}

func (e *remoteShortcutInspectError) Error() string { return e.err.Error() }
func (e *remoteShortcutInspectError) Unwrap() error { return e.err }

// LoginKit selects the login mixin format compatible with the sandbox workload
// that sbx will launch and materialises the kit on disk.
func (b *Backend) LoginKit(ctx context.Context, gateway string, opts Options) (string, error) {
	if dockerGatewayHostname(gateway) == "" {
		return "", nil
	}
	v3, err := b.useV3LoginKit(ctx, opts)
	if err != nil {
		return "", err
	}
	return LoginKit(gateway, v3)
}

// LaunchLoginKit describes the gateway login kit selected for a local sandbox
// launch. When ReuseOnly is true, remote shortcut inspection failed and the
// kit was matched solely against an existing sandbox; EnsureForLaunch must
// only reuse that sandbox and never invoke sbx create with an unverified format.
type LaunchLoginKit struct {
	dir        string
	reuseName  string
	inspectErr error
}

// Dir returns the host directory of the selected login kit, or "" when no
// gateway login kit is used.
func (k LaunchLoginKit) Dir() string {
	return k.dir
}

// ReuseOnly reports whether this login kit may only reuse an existing sandbox.
func (k LaunchLoginKit) ReuseOnly() bool {
	return k.inspectErr != nil
}

// LoginKitForLaunch selects and materialises the gateway login kit for a local
// launch. When a remote kit.shortcuts.docker-agent reference cannot be
// inspected (such as during a temporary registry or Git outage), it returns a
// reuse-only LaunchLoginKit if an unambiguous existing sandbox already matches
// this launch fingerprint and mount set; otherwise it returns the inspection
// error rather than guessing a format for a new create.
func (b *Backend) LoginKitForLaunch(ctx context.Context, wd string, extras []string, configDir, gateway string, opts Options) (LaunchLoginKit, error) {
	dir, err := b.LoginKit(ctx, gateway, opts)
	if err == nil {
		return LaunchLoginKit{dir: dir}, nil
	}
	if _, ok := errors.AsType[*remoteShortcutInspectError](err); ok {
		if existingDir, existingName, ok := b.reusableLoginKit(ctx, wd, extras, configDir, gateway, opts); ok {
			slog.DebugContext(ctx, "Reusing existing gateway sandbox while remote shortcut inspection is unavailable",
				"sandbox", existingName, "loginKit", existingDir, "error", err)
			return LaunchLoginKit{
				dir:        existingDir,
				reuseName:  existingName,
				inspectErr: err,
			}, nil
		}
	}
	return LaunchLoginKit{}, err
}

func (b *Backend) reusableLoginKit(ctx context.Context, wd string, extras []string, configDir, gateway string, opts Options) (dir, name string, ok bool) {
	host := dockerGatewayHostname(gateway)
	if host == "" {
		return "", "", false
	}
	wd, err := CanonicalPath(wd)
	if err != nil {
		return "", "", false
	}
	configDir, err = CanonicalPath(configDir)
	if err != nil {
		return "", "", false
	}
	all, err := b.list(ctx)
	if err != nil {
		return "", "", false
	}

	baseDir := filepath.Join(loginKitParent(), host)
	candidates := []struct {
		dir      string
		specFile string
	}{
		{dir: baseDir, specFile: loginKitV2File},
		{dir: baseDir + "-v3", specFile: loginKitV3File},
	}

	var matchedDir, matchedName string
	for _, cand := range candidates {
		info, err := os.Lstat(filepath.Join(cand.dir, cand.specFile))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		candExtras := append(slices.Clone(extras), cand.dir, configDir)
		cleaned, err := cleanExtras(candExtras, wd)
		if err != nil {
			continue
		}
		candName, err := launchName(wd, cleaned, cand.dir, opts)
		if err != nil {
			continue
		}
		wanted := make([]string, 0, 1+len(cleaned))
		wanted = append(wanted, wd)
		for _, extra := range cleaned {
			wanted = append(wanted, extra+":ro")
		}
		for _, existing := range all {
			if existing.Name == candName && sameWorkspaces(existing.Workspaces, wanted) {
				if matchedDir != "" {
					return "", "", false
				}
				matchedDir = cand.dir
				matchedName = candName
				break
			}
		}
	}
	return matchedDir, matchedName, matchedDir != ""
}

func (b *Backend) useV3LoginKit(ctx context.Context, opts Options) (bool, error) {
	if opts.Workload != "" {
		return true, nil
	}

	ver := parseSBXVersion(b.versionOutput(ctx))
	// kit.shortcuts.<agent> shipped in v0.50.0, and untagged nightly builds
	// anchored on an older stable tag can still carry it.
	if !b.cloud && (!ver.ok || ver.postTag || ver.major > 0 || ver.minor >= sbxKitShortcutMinor) {
		if ref := b.dockerAgentKitShortcut(ctx); ref != "" {
			return b.detectShortcutKitV3(ctx, ref, opts.KitArgs)
		}
	}

	// Probe the installed sbx binary directly so nightlies (e.g.
	// v0.50.0-1408-g...) and unstamped dev builds (v0.0.0+unknown) match their
	// actual default docker-agent workload instead of guessing from the version.
	if v3, ok := b.probeDefaultWorkloadV3(ctx); ok {
		return v3, nil
	}

	if !ver.ok {
		return true, nil
	}
	return ver.major > 0 || ver.minor >= sbxV3DefaultMinor, nil
}

// LoginKit materialises a tiny sbx mixin kit declaring the reserved
// sbx-login credential service: the sandbox proxy injects the user's
// fresh Docker login JWT into HTTPS requests to the gateway host, and
// exports DOCKER_TOKEN inside the sandbox as a proxy-managed sentinel
// so docker-agent's sign-in preflight passes. The real token never
// enters the sandbox — the proxy only ever injects it into HTTPS
// requests to docker.com / *.docker.com hosts.
//
// The kit lives in a deterministic per-host directory under the cache
// dir; callers mount it read-only so its presence doubles as a reuse
// marker (see [Backend.Ensure]).
//
// Returns "" when gateway is empty or is not an HTTPS docker.com URL —
// any other gateway authenticates by its own means.
func LoginKit(gateway string, v3 bool) (string, error) {
	host := dockerGatewayHostname(gateway)
	if host == "" {
		return "", nil
	}

	dir := filepath.Join(loginKitParent(), host)
	if v3 {
		dir += "-v3"
	}
	// Only the host-side sandbox CLI reads the kit (at create time, as
	// the same user); nothing inside the sandbox needs it, so keep it
	// owner-only.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating login kit directory: %w", err)
	}

	spec := fmt.Sprintf(`schemaVersion: "2"
kind: mixin
name: docker-agent-gateway-auth
description: Authenticate Docker AI gateway requests with the user's Docker login

credentials:
  - service: sbx-login
    apiKey:
      name: DOCKER_TOKEN
      proxyManaged: true
      inject:
        - domain: %s
          header: Authorization
          format: "Bearer %%s"
`, host)

	filename := loginKitV2File
	if v3 {
		filename = loginKitV3File
		spec = fmt.Sprintf(`# syntax=docker/sandbox-kit:3
schemaVersion: "3"
kind: mixin
displayName: Docker Agent gateway authentication
capabilities:
  - type: com.docker.sandbox/network-policy@1
    config:
      runtime:
        allow: [%s]
  - type: com.docker.sandbox/credential@1
    config:
      service: sbx-login
      phase: runtime
      apiKey:
        name: DOCKER_TOKEN
        proxyManaged: true
        inject:
          - domain: %s
            header: Authorization
            format: "Bearer %%s"
`, host, host)
	}

	// Atomic write: concurrent runs for the same gateway share this
	// path and `create` must never read a partial spec.
	if err := atomicfile.Write(filepath.Join(dir, filename), bytes.NewReader([]byte(spec)), 0o600); err != nil {
		return "", fmt.Errorf("writing login kit spec: %w", err)
	}
	return dir, nil
}

func loginKitSpecPath(dir string) (string, error) {
	v3Path := filepath.Join(dir, loginKitV3File)
	v2Path := filepath.Join(dir, loginKitV2File)

	_, v3Err := os.Lstat(v3Path)
	if v3Err != nil && !errors.Is(v3Err, os.ErrNotExist) {
		return "", v3Err
	}
	_, v2Err := os.Lstat(v2Path)
	if v2Err != nil && !errors.Is(v2Err, os.ErrNotExist) {
		return "", v2Err
	}

	v3Exists := v3Err == nil
	v2Exists := v2Err == nil
	switch {
	case v3Exists && v2Exists:
		return "", fmt.Errorf("ambiguous login kit %q: contains both %s and %s", dir, loginKitV2File, loginKitV3File)
	case v3Exists:
		return v3Path, nil
	case v2Exists:
		return v2Path, nil
	default:
		return "", fmt.Errorf("login kit %q missing descriptor: %w", dir, os.ErrNotExist)
	}
}

type sbxVersion struct {
	major   int
	minor   int
	patch   int
	postTag bool
	ok      bool
}

var (
	// gitDescribePostTag matches untagged dev/nightly suffixes like
	// "-1408-g86a77a6efc" or "-rc1-12-g6b595df4e3".
	gitDescribePostTag = regexp.MustCompile(`-\d+-g[0-9a-fA-F]+`)

	// unconsumedKitArgPattern matches arguments rejected by sbx's
	// checkKitArgsConsumed during single-kit `sbx kit inspect`.
	unconsumedKitArgPattern = regexp.MustCompile(`--kit-arg\s+([^\s:]+):\s+(?:no kit declares this argument|no kit named |kit "[^"]*" declares no argument )`)
)

// parseSBXVersion extracts major.minor.patch from `sbx version` output.
// Pre-release suffixes (e.g. v0.51.0-rc1, v0.56.0-3201-g...) keep their
// numeric core so v0.51.0-rc1 compares at minor 51. Unstamped dev builds
// (v0.0.0+unknown) and unparseable output return ok=false.
func parseSBXVersion(output string) sbxVersion {
	var line string
	for candidate := range strings.SplitSeq(output, "\n") {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			line = trimmed
			break
		}
	}
	if line == "" {
		return sbxVersion{}
	}

	fields := strings.Fields(line)
	if len(fields) > 0 && strings.EqualFold(fields[0], sbx) {
		fields = fields[1:]
	}
	if len(fields) > 0 && strings.EqualFold(fields[0], "version") {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return sbxVersion{}
	}

	rawTok := fields[0]
	tok := rawTok
	if strings.HasPrefix(tok, "v") || strings.HasPrefix(tok, "V") {
		tok = tok[1:]
	}
	var suffix string
	if i := strings.IndexAny(tok, "-+"); i >= 0 {
		suffix = tok[i:]
		tok = tok[:i]
	}

	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return sbxVersion{}
	}
	var nums [3]int
	for i, part := range parts {
		n, valid := parseDigits(part)
		if !valid {
			return sbxVersion{}
		}
		nums[i] = n
	}
	if nums[0] == 0 && nums[1] == 0 && nums[2] == 0 {
		return sbxVersion{}
	}
	return sbxVersion{
		major:   nums[0],
		minor:   nums[1],
		patch:   nums[2],
		postTag: gitDescribePostTag.MatchString(suffix),
		ok:      true,
	}
}

func parseDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// probeDefaultWorkloadV3 asks sbx whether `docker-agent` is still registered as
// an embedded `create` subcommand (v2) or has been extracted to a published v3
// kit. Runs offline without touching sandboxd.
func (b *Backend) probeDefaultWorkloadV3(ctx context.Context) (v3, ok bool) {
	cmd := b.command(ctx, nil, "help", "create", "docker-agent")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil {
		if strings.Contains(stdout.String(), "create docker-agent") {
			return false, true
		}
		return false, false
	}
	combined := strings.ToLower(stdout.String() + "\n" + stderr.String())
	if strings.Contains(combined, "unknown help topic") {
		return true, true
	}
	return false, false
}

func (b *Backend) dockerAgentKitShortcut(ctx context.Context) string {
	out, err := b.command(ctx, nil, "settings", "get", "kit.shortcuts.docker-agent", "--format", "json").Output()
	if err != nil {
		slog.DebugContext(ctx, "Failed to query sbx kit.shortcuts.docker-agent", "error", err)
		return ""
	}
	var setting struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(out, &setting); err != nil {
		slog.DebugContext(ctx, "Failed to decode sbx kit.shortcuts.docker-agent setting", "error", err)
		return ""
	}
	return strings.TrimSpace(setting.Value)
}

func (b *Backend) detectShortcutKitV3(ctx context.Context, ref string, kitArgs []string) (bool, error) {
	if !strings.HasPrefix(ref, "git+https://") &&
		!strings.HasPrefix(ref, "git+ssh://") &&
		!strings.HasPrefix(ref, "oci://") {
		if info, err := os.Stat(ref); err == nil {
			if info.IsDir() {
				return detectDirKitV3(ref)
			}
			// sbx treats any existing non-directory local path as a ZIP archive
			// regardless of filename extension; reject non-regular files (e.g.
			// FIFOs or devices) before opening.
			if !info.Mode().IsRegular() {
				return false, fmt.Errorf("kit.shortcuts.docker-agent %q is not a regular file or directory", ref)
			}
			return detectZipKitV3(ref)
		} else if looksLikeLocalKitPath(ref) {
			return false, fmt.Errorf("reading kit.shortcuts.docker-agent %q: %w", ref, err)
		}
	}

	return b.inspectRemoteKitV3(ctx, ref, kitArgs)
}

func looksLikeLocalKitPath(ref string) bool {
	if filepath.IsAbs(ref) || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "./") || strings.HasPrefix(ref, "../") || strings.HasPrefix(ref, "~") || strings.HasSuffix(strings.ToLower(ref), ".zip") {
		return true
	}
	// Windows drive-letter paths (e.g. C:\kit or C:/kit) when running cross-platform checks.
	return len(ref) >= 3 &&
		((ref[0] >= 'a' && ref[0] <= 'z') || (ref[0] >= 'A' && ref[0] <= 'Z')) &&
		ref[1] == ':' && (ref[2] == '\\' || ref[2] == '/')
}

func (b *Backend) inspectRemoteKitV3(ctx context.Context, ref string, kitArgs []string) (bool, error) {
	runInspect := func(args []string) (stdout, stderr string, err error) {
		cliArgs := []string{"kit", "inspect", "--format", "json"}
		for _, a := range args {
			cliArgs = append(cliArgs, "--kit-arg", a)
		}
		cliArgs = append(cliArgs, "--", ref)
		cmd := b.command(ctx, nil, cliArgs...)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err = cmd.Run()
		return outBuf.String(), errBuf.String(), err
	}

	stdout, stderr, err := runInspect(kitArgs)
	if err != nil && len(kitArgs) > 0 {
		// When inspecting the base shortcut alone, sbx rejects --kit-arg values
		// intended only for companion --kit mixins. Drop the unconsumed keys
		// sbx reported and retry once with the remaining arguments.
		if unconsumed := extractUnconsumedKitArgKeys(stderr + "\n" + stdout); len(unconsumed) > 0 {
			filtered := make([]string, 0, len(kitArgs))
			for _, a := range kitArgs {
				key, _, _ := strings.Cut(a, "=")
				// Match sbx's kit.ParseArg key normalization without rewriting
				// the raw argument forwarded to create.
				if !unconsumed[strings.TrimSpace(key)] {
					filtered = append(filtered, a)
				}
			}
			if len(filtered) < len(kitArgs) {
				stdout, stderr, err = runInspect(filtered)
			}
		}
	}
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = strings.TrimSpace(stdout)
		}
		if msg != "" {
			return false, &remoteShortcutInspectError{
				err: fmt.Errorf("determining kit format for kit.shortcuts.docker-agent %q: %w (%s)", ref, err, msg),
			}
		}
		return false, &remoteShortcutInspectError{
			err: fmt.Errorf("determining kit format for kit.shortcuts.docker-agent %q: %w", ref, err),
		}
	}

	var inspected struct {
		SchemaVersion string `json:"schemaVersion"`
	}
	if err := json.Unmarshal([]byte(stdout), &inspected); err != nil {
		return false, &remoteShortcutInspectError{
			err: fmt.Errorf("decoding sbx kit inspect output for kit.shortcuts.docker-agent %q: %w", ref, err),
		}
	}
	switch strings.TrimSpace(inspected.SchemaVersion) {
	case "3":
		return true, nil
	case "1", "2":
		return false, nil
	default:
		return false, &remoteShortcutInspectError{
			err: fmt.Errorf("unsupported schemaVersion %q for kit.shortcuts.docker-agent %q", inspected.SchemaVersion, ref),
		}
	}
}

func extractUnconsumedKitArgKeys(output string) map[string]bool {
	matches := unconsumedKitArgPattern.FindAllStringSubmatch(output, -1)
	if len(matches) == 0 {
		return nil
	}
	keys := make(map[string]bool, len(matches))
	for _, m := range matches {
		if len(m) > 1 && m[1] != "" {
			keys[m[1]] = true
		}
	}
	return keys
}

// checkOpenableEntry rejects FIFOs, devices, and sockets (including symlinks
// targeting them) before any open(2) call can block or read a device.
// Unstatable/dangling symlinks are ignored here just as sbx's
// refuseUnopenableEntry ignores them, so an unrelated dangling root link never
// blocks a valid legacy kit.
func checkOpenableEntry(entryPath string) (exists, isRegular bool, err error) {
	linfo, err := os.Lstat(entryPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, nil
		}
		return false, false, err
	}
	info := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		info, err = os.Stat(entryPath)
		if err != nil {
			return false, false, nil
		}
	}
	if info.IsDir() {
		return true, false, nil
	}
	if !info.Mode().IsRegular() {
		return true, false, fmt.Errorf("%q is not a regular file", entryPath)
	}
	return true, true, nil
}

func detectDirKitV3(dir string) (bool, error) {
	// Guard candidate root descriptors against non-regular files (such as
	// FIFOs or symlinks to FIFOs) before opening any of them.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("reading kit directory %q: %w", dir, err)
	}
	for _, name := range []string{"spec.yml", "spec.yaml"} {
		if _, _, err := checkOpenableEntry(filepath.Join(dir, name)); err != nil {
			return false, fmt.Errorf("inspecting kit directory %q: %w", dir, err)
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".dockerfile") {
			continue
		}
		if _, _, err := checkOpenableEntry(filepath.Join(dir, name)); err != nil {
			return false, fmt.Errorf("inspecting kit directory %q: %w", dir, err)
		}
	}

	if exists, isReg, err := checkOpenableEntry(filepath.Join(dir, "spec.yml")); err != nil {
		return false, fmt.Errorf("inspecting kit directory %q: %w", dir, err)
	} else if exists && isReg {
		return false, nil
	}

	specPath := filepath.Join(dir, "spec.yaml")
	if exists, isReg, err := checkOpenableEntry(specPath); err != nil {
		return false, fmt.Errorf("inspecting kit directory %q: %w", dir, err)
	} else if exists && isReg && !isV3DescriptorYAMLFile(specPath) {
		return false, nil
	}

	v3Count := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".dockerfile") {
			continue
		}
		p := filepath.Join(dir, name)
		exists, isReg, err := checkOpenableEntry(p)
		if err != nil {
			return false, fmt.Errorf("inspecting kit directory %q: %w", dir, err)
		}
		if !exists || !isReg {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".yaml") && isV3DescriptorYAMLFile(p):
			v3Count++
		case strings.HasSuffix(name, ".dockerfile") && isV3CommentDockerfile(p):
			v3Count++
		}
	}
	if v3Count == 1 {
		return true, nil
	}
	if v3Count > 1 {
		return false, fmt.Errorf("kit directory %q contains multiple v3 descriptors", dir)
	}
	return false, fmt.Errorf("kit directory %q has no recognizable kit descriptor", dir)
}

func detectZipKitV3(zipPath string) (bool, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return false, fmt.Errorf("reading kit archive %q: %w", zipPath, err)
	}
	defer zr.Close()

	v3Count := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := strings.TrimPrefix(path.Clean(strings.ReplaceAll(f.Name, "\\", "/")), "./")
		if strings.Contains(name, "/") {
			continue
		}
		switch {
		case name == "spec.yml":
			return false, nil
		case name == "spec.yaml":
			data, ok := readZipFileBounded(f)
			if !ok || !isV3DescriptorYAML(data) {
				return false, nil
			}
			v3Count++
		case strings.HasSuffix(name, ".yaml"):
			if data, ok := readZipFileBounded(f); ok && isV3DescriptorYAML(data) {
				v3Count++
			}
		case strings.HasSuffix(name, ".dockerfile"):
			if data, ok := readZipFileBounded(f); ok && isV3CommentDescriptor(data) {
				v3Count++
			}
		}
	}
	if v3Count == 1 {
		return true, nil
	}
	if v3Count > 1 {
		return false, fmt.Errorf("kit archive %q contains multiple v3 descriptors", zipPath)
	}
	return false, fmt.Errorf("kit archive %q has no recognizable kit descriptor", zipPath)
}

func readZipFileBounded(f *zip.File) ([]byte, bool) {
	rc, err := f.Open()
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxKitProbeBytes+1))
	if err != nil || len(data) > maxKitProbeBytes {
		return nil, false
	}
	return data, true
}

func readFileBounded(p string) ([]byte, bool) {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxKitProbeBytes+1))
	if err != nil || len(data) > maxKitProbeBytes {
		return nil, false
	}
	return data, true
}

func isV3DescriptorYAMLFile(p string) bool {
	data, ok := readFileBounded(p)
	return ok && isV3DescriptorYAML(data)
}

func isV3DescriptorYAML(data []byte) bool {
	var probe struct {
		SchemaVersion string `yaml:"schemaVersion"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return false
	}
	return probe.SchemaVersion == "3"
}

func isV3CommentDockerfile(p string) bool {
	data, ok := readFileBounded(p)
	return ok && isV3CommentDescriptor(data)
}

func isV3CommentDescriptor(data []byte) bool {
	lines := strings.Split(string(data), "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t\r") == "# kit:" {
			start = i
			break
		}
	}
	if start == -1 {
		return false
	}
	var block strings.Builder
	for i := start + 1; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		rest, ok := strings.CutPrefix(line, "#")
		if !ok {
			break
		}
		text := strings.TrimPrefix(rest, " ")
		if text == "" {
			block.WriteByte('\n')
			continue
		}
		indented, ok := strings.CutPrefix(text, "  ")
		if !ok {
			break
		}
		block.WriteString(indented)
		block.WriteByte('\n')
	}
	return isV3DescriptorYAML([]byte(block.String()))
}

// loginKitParent is the directory holding all generated login kits,
// one sub-directory per gateway host.
func loginKitParent() string {
	return filepath.Join(paths.GetCacheDir(), "sandbox-login-kit")
}

// hostnamePattern matches a conventional DNS hostname: dot-separated
// labels of letters, digits and inner hyphens. url.Parse is far more
// permissive (it accepts YAML indicator characters like "!", "&" or
// "*"), and the hostname is interpolated into the kit YAML and used
// as a directory name, so anything unconventional is rejected.
var hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// dockerGatewayHostname returns the hostname of gateway when it is an
// HTTPS URL on docker.com or a subdomain, and "" otherwise.
func dockerGatewayHostname(gateway string) string {
	if gateway == "" {
		return ""
	}
	u, err := url.Parse(gateway)
	if err != nil || u.Scheme != "https" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !hostnamePattern.MatchString(host) {
		return ""
	}
	if host == "docker.com" || strings.HasSuffix(host, ".docker.com") {
		return host
	}
	return ""
}
