package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/docker/docker-agent/pkg/atomicfile"
	"github.com/docker/docker-agent/pkg/paths"
)

const (
	loginKitV2File = "spec.yaml"
	loginKitV3File = "gateway.yaml"

	// sbx switched the default "docker-agent" workload from an embedded v2 spec
	// to the published v3 kit in v0.51.0-rc1.
	sbxV3DefaultMinor = 51
)

// LoginKit selects the login mixin format compatible with the default or
// explicit sandbox workload and materialises the kit on disk.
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

func (b *Backend) useV3LoginKit(ctx context.Context, opts Options) (bool, error) {
	if opts.Workload != "" {
		return true, nil
	}

	versionOut, err := b.versionOutput(ctx)
	if err != nil {
		return false, err
	}

	ver := parseSBXVersion(versionOut)
	if ver.ok && !ver.devSuffix {
		return ver.major > 0 || ver.minor >= sbxV3DefaultMinor, nil
	}

	// Probe the installed sbx binary offline for development/dirty builds
	// (e.g. v0.50.0-1408-g....m or v0.55.1-0-g...) and unstamped builds
	// (v0.0.0+unknown) whose reported version may not reflect whether
	// docker-agent is still an embedded v2 subcommand or an extracted v3 kit.
	v3, ok, probeErr := b.probeDefaultWorkloadV3(ctx)
	if ok {
		return v3, nil
	}
	if ctx.Err() != nil {
		return false, fmt.Errorf("probing default sbx workload format: %w", ctx.Err())
	}

	versionDesc := firstNonEmptyLine(versionOut)
	if versionDesc == "" {
		versionDesc = "empty sbx version output"
	}
	if probeErr != nil {
		return false, fmt.Errorf(
			"cannot determine whether the default sbx docker-agent workload uses kit v2 or v3 (%s; `sbx help create docker-agent` failed: %w): install a tagged sbx release or pass --sandbox-kit to specify a v3 workload",
			versionDesc, probeErr,
		)
	}
	return false, fmt.Errorf(
		"cannot determine whether the default sbx docker-agent workload uses kit v2 or v3 (%s; `sbx help create docker-agent` output was inconclusive): install a tagged sbx release or pass --sandbox-kit to specify a v3 workload",
		versionDesc,
	)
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
	major     int
	minor     int
	patch     int
	devSuffix bool
	ok        bool
}

// gitDescribePostTag matches untagged dev/nightly suffixes like
// "-1408-g86a77a6efc", "-1408-g86a77a6efc.m", or "-rc1-12-g6b595df4e3".
var gitDescribePostTag = regexp.MustCompile(`-\d+-g[0-9a-fA-F]+(?:$|[-+.])`)

func firstNonEmptyLine(s string) string {
	for candidate := range strings.SplitSeq(s, "\n") {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// parseSBXVersion extracts major.minor.patch from `sbx version` output.
// Pre-release suffixes (e.g. v0.51.0-rc1, v0.56.0-3201-g...) keep their
// numeric core so v0.51.0-rc1 compares at minor 51. Unstamped dev builds
// (v0.0.0+unknown) and unparseable output return ok=false.
func parseSBXVersion(output string) sbxVersion {
	line := firstNonEmptyLine(output)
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

	tok := fields[0]
	if strings.HasPrefix(tok, "v") || strings.HasPrefix(tok, "V") {
		tok = tok[1:]
	}
	// sbx's build script appends ".m" for dirty working trees.
	dirty := false
	if stripped, ok := strings.CutSuffix(tok, ".m"); ok {
		tok = stripped
		dirty = true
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
		major:     nums[0],
		minor:     nums[1],
		patch:     nums[2],
		devSuffix: dirty || gitDescribePostTag.MatchString(suffix) || strings.Contains(strings.ToLower(suffix), "dirty"),
		ok:        true,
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
func (b *Backend) probeDefaultWorkloadV3(ctx context.Context) (v3, ok bool, err error) {
	cmd := b.command(ctx, nil, "help", "create", "docker-agent")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	v3, ok = parseDefaultWorkloadHelpV3(stdout.String(), stderr.String(), runErr)
	if ok {
		return v3, true, nil
	}
	if runErr != nil {
		if msg := firstNonEmptyLine(stderr.String()); msg != "" {
			return false, false, fmt.Errorf("%w: %s", runErr, msg)
		}
		return false, false, runErr
	}
	return false, false, nil
}

func parseDefaultWorkloadHelpV3(stdout, stderr string, runErr error) (v3, ok bool) {
	combined := strings.ToLower(stdout + "\n" + stderr)
	for line := range strings.SplitSeq(combined, "\n") {
		if strings.Contains(line, "unknown help topic") && hasHelpTopicToken(line, "docker-agent") {
			return true, true
		}
	}
	if runErr == nil && hasEmbeddedCreateDockerAgentUsage(stdout) {
		return false, true
	}
	return false, false
}

func hasHelpTopicToken(line, token string) bool {
	for part := range strings.FieldsFuncSeq(line, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
	}) {
		if part == token {
			return true
		}
	}
	return false
}

func hasEmbeddedCreateDockerAgentUsage(stdout string) bool {
	inUsage := false
	for raw := range strings.SplitSeq(stdout, "\n") {
		line := strings.TrimRight(raw, "\r")
		if len(line) >= len("Usage:") && strings.EqualFold(line[:len("Usage:")], "Usage:") {
			inUsage = true
			if isCreateDockerAgentUsageLine(line[len("Usage:"):]) {
				return true
			}
			continue
		}
		if !inUsage {
			continue
		}
		if strings.TrimSpace(line) == "" || (line[0] != ' ' && line[0] != '\t') {
			inUsage = false
			continue
		}
		if isCreateDockerAgentUsageLine(line) {
			return true
		}
	}
	return false
}

func isCreateDockerAgentUsageLine(line string) bool {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "create" && fields[i+1] == "docker-agent" {
			return true
		}
	}
	return false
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
