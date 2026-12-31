package mcp

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/path"
)

// Read by the MCP Gateway to decide which host paths a server may bind-mount.
const (
	gatewayBindAllowedPathsEnv  = "MCP_GATEWAY_DOCKER_BIND_ALLOWED_PATHS"
	gatewayBindWritablePathsEnv = "MCP_GATEWAY_DOCKER_BIND_ALLOW_WRITABLE_PATHS"
)

// resolveHostPathConfig returns config with the values at keys (the config
// entries the catalog mounts as host paths) expanded and made absolute
// against cwd. Maps along those keys are copied, never mutated, because the
// same config may back several toolsets.
func resolveHostPathConfig(config any, keys []string, cwd string) (any, error) {
	for _, key := range keys {
		resolved, err := resolveConfigKey(config, strings.Split(key, "."), cwd)
		if err != nil {
			return nil, fmt.Errorf("config.%s: %w", key, err)
		}
		config = resolved
	}
	return config, nil
}

func resolveConfigKey(node any, key []string, cwd string) (any, error) {
	m, ok := node.(map[string]any)
	if !ok {
		return node, nil
	}
	value, ok := m[key[0]]
	if !ok {
		return node, nil
	}

	var err error
	if len(key) > 1 {
		value, err = resolveConfigKey(value, key[1:], cwd)
	} else {
		value, err = resolveMountSources(value, cwd)
	}
	if err != nil {
		return nil, err
	}

	out := maps.Clone(m)
	out[key[0]] = value
	return out, nil
}

func resolveMountSources(value any, cwd string) (any, error) {
	switch v := value.(type) {
	case string:
		return resolveMountSource(v, cwd)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				out[i] = item
				continue
			}
			resolved, err := resolveMountSource(s, cwd)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = resolved
		}
		return out, nil
	default:
		return value, nil
	}
}

// resolveMountSource leaves bare names such as "data" alone: Docker reads
// them as named volumes, so a relative directory must be written "./data".
func resolveMountSource(p, cwd string) (string, error) {
	if isNamedVolume(p) {
		return p, nil
	}
	expanded, err := expandHostPath(p)
	if err != nil {
		return "", err
	}
	return absHostPath(expanded, cwd)
}

// isNamedVolume mirrors the gateway's rule: [A-Za-z0-9][A-Za-z0-9_.-]*.
func isNamedVolume(p string) bool {
	for i, r := range p {
		alnum := r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r))
		if !alnum && (i == 0 || (r != '_' && r != '.' && r != '-')) {
			return false
		}
	}
	return p != ""
}

// gatewayBindEnv returns the bind-mount allowlist variables for a gateway
// process: entries from allowed are appended to whatever the parent
// environment (read through getenv) already allows.
func gatewayBindEnv(allowed []latest.MCPAllowedPath, cwd string, getenv func(string) string) ([]string, error) {
	var readOnly, writable []string
	for i, entry := range allowed {
		expanded, err := expandHostPath(entry.Path)
		if err != nil {
			return nil, fmt.Errorf("allowed_paths[%d]: %w", i, err)
		}
		resolved, err := absHostPath(expanded, cwd)
		if err != nil {
			return nil, fmt.Errorf("allowed_paths[%d]: %w", i, err)
		}
		if !isSingleGrant(resolved) {
			return nil, fmt.Errorf("allowed_paths[%d]: path %q cannot be passed to the MCP Gateway as one path: it contains a list separator (%q) or quote, or starts or ends with whitespace",
				i, resolved, os.PathListSeparator)
		}
		if entry.IsReadOnly() {
			readOnly = appendUnique(readOnly, resolved)
		} else {
			writable = appendUnique(writable, resolved)
		}
	}

	var env []string
	if len(readOnly) > 0 {
		entry, err := pathListEnv(gatewayBindAllowedPathsEnv, getenv(gatewayBindAllowedPathsEnv), readOnly)
		if err != nil {
			return nil, err
		}
		env = append(env, entry)
	}
	if len(writable) > 0 {
		entry, err := pathListEnv(gatewayBindWritablePathsEnv, getenv(gatewayBindWritablePathsEnv), writable)
		if err != nil {
			return nil, err
		}
		env = append(env, entry)
	}
	return env, nil
}

// isSingleGrant reports whether the gateway, which splits the variable with
// filepath.SplitList and trims each entry, reads p back as that one path.
func isSingleGrant(p string) bool {
	return slices.Equal(filepath.SplitList(p), []string{p}) && strings.TrimSpace(p) == p
}

// pathListEnv keeps inherited byte for byte: splitting and rejoining it would
// drop the quotes that protect separators on Windows.
func pathListEnv(name, inherited string, paths []string) (string, error) {
	const sep = string(os.PathListSeparator)

	want := filepath.SplitList(inherited)
	value := inherited
	for _, p := range paths {
		if slices.Contains(want, p) {
			continue
		}
		want = append(want, p)
		if value != "" {
			value += sep
		}
		value += p
	}
	// An unbalanced quote in inherited would swallow the entries after it.
	if !slices.Equal(filepath.SplitList(value), want) {
		return "", fmt.Errorf("cannot add allowed_paths to %s: its current value %q is not a valid path list", name, inherited)
	}
	return name + "=" + value, nil
}

func appendUnique(list []string, p string) []string {
	if slices.Contains(list, p) {
		return list
	}
	return append(list, p)
}

// expandHostPath expands only ${env.VAR} and a leading ~: "$" is valid in
// directory names, so shell-style $VAR and ${VAR} stay literal. It rejects
// values that expand to nothing (typically an unset variable), which would
// otherwise silently resolve to the working directory.
func expandHostPath(p string) (string, error) {
	expanded := path.ExpandEnvRefs(p)
	if strings.TrimSpace(expanded) == "" {
		return "", fmt.Errorf("path %q expands to an empty string", p)
	}
	return path.ExpandHomeDir(expanded)
}

// absHostPath falls back to the process directory when cwd is empty, like
// working_dir does.
func absHostPath(p, cwd string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return filepath.Abs(p)
}
