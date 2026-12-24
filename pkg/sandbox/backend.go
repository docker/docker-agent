package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
)

const sbx = "sbx"

// Backend invokes the standalone sbx CLI in local or cloud mode.
type Backend struct {
	cloud bool

	versionMu      sync.Mutex
	versionChecked bool
	versionOut     string
}

func NewBackend(cloud bool) *Backend {
	return &Backend{cloud: cloud}
}

// AllowHosts adds a sandbox-scoped network allow rule for each entry
// in hosts. Hosts may carry an optional ":port" suffix (e.g.
// "api.example.com:443"). Returns a non-fatal error: callers usually
// log and continue, since a partial failure (e.g. a host already
// allowed by an earlier rule) shouldn't keep the sandbox from
// running.
//
// Empty entries are silently skipped. Entries that contain a comma
// are rejected because the hosts are joined with commas when
// forwarding the rule to the policy engine; allowing them
// through unescaped would let a single value smuggle several
// distinct rules into the engine. Entries that contain a literal
// space are rejected for the same defence-in-depth reason — callers
// should pass already-split hostnames.
func (b *Backend) AllowHosts(ctx context.Context, name string, hosts []string) error {
	if name == "" {
		return nil
	}

	cleaned := make([]string, 0, len(hosts))
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if strings.ContainsAny(h, ", \t") {
			return fmt.Errorf("refusing to allowlist host %q: contains comma or whitespace", h)
		}
		cleaned = append(cleaned, h)
	}
	if len(cleaned) == 0 {
		return nil
	}

	cmd := b.command(ctx, nil, "policy", "allow", "network", "--sandbox", name, strings.Join(cleaned, ","))

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w (output: %s)", strings.Join(cmd.Args, " "), err, strings.TrimSpace(string(out)))
	}
	slog.DebugContext(ctx, "Allowed sandbox network access",
		"sandbox", name, "hosts", cleaned, "output", strings.TrimSpace(string(out)))
	return nil
}

func (b *Backend) command(ctx context.Context, env []string, args ...string) *exec.Cmd {
	if b.cloud {
		args = append([]string{"--cloud"}, args...)
	}
	cmd := exec.CommandContext(ctx, sbx, args...)
	cmd.Env = append(os.Environ(), env...)
	// Docker Agent can itself be running as a Docker CLI plugin.
	cmd.Env = append(cmd.Env, "DOCKER_CLI_PLUGIN_ORIGINAL_CLI_COMMAND=")
	return cmd
}

func (b *Backend) setVersionOutput(out string) {
	b.versionMu.Lock()
	defer b.versionMu.Unlock()
	b.versionOut = out
	b.versionChecked = true
}

func (b *Backend) versionOutput(ctx context.Context) (string, error) {
	b.versionMu.Lock()
	if b.versionChecked {
		out := b.versionOut
		b.versionMu.Unlock()
		return out, nil
	}
	b.versionMu.Unlock()

	cmd := b.command(ctx, nil, "version")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("querying sbx version: %w", ctx.Err())
		}
		errMsg := firstNonEmptyLine(stderr.String())
		slog.DebugContext(ctx, "Failed to query sbx version", "error", err, "stderr", errMsg)
		if errMsg != "" {
			return "", fmt.Errorf("querying sbx version: %w (%s)", err, errMsg)
		}
		return "", fmt.Errorf("querying sbx version: %w", err)
	}
	versionOut := stdout.String()
	b.setVersionOutput(versionOut)
	return versionOut, nil
}
