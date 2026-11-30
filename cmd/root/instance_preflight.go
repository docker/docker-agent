package root

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/docker/docker-agent/pkg/programresume"
	"github.com/docker/docker-agent/pkg/session"
)

func sessionPermissionsHash(p *session.PermissionsConfig) string {
	if p == nil {
		return ""
	}
	return programresume.PermissionsHash(p.Allow, p.Ask, p.Deny)
}

func verifyResumeAgentFile(agentPath, expectedCanonical string) error {
	info, err := os.Stat(agentPath)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("resume agent file %q is unavailable", agentPath)
	}
	canonical, err := filepath.EvalSymlinks(agentPath)
	if err != nil || canonical != expectedCanonical {
		return fmt.Errorf("resume agent file %q changed", agentPath)
	}
	return nil
}

// preflightInstance rejects the entire instance when the agent file or any tab's
// saved identity, workspace, safety, or session permissions no longer match. No
// runtime should start before it succeeds.
func preflightInstance(ctx context.Context, state programresume.Instance, store session.ResumeMetadataStore) error {
	if err := state.Validate(); err != nil {
		return err
	}
	if store == nil {
		return errors.New("instance session metadata unavailable")
	}
	if err := verifyResumeAgentFile(state.Agent, state.AgentCanonical); err != nil {
		return err
	}
	for _, tab := range state.Tabs {
		metadata, err := store.ResumeMetadata(ctx, tab.SessionID)
		if err != nil {
			return fmt.Errorf("instance tab %q: %w", tab.SessionID, err)
		}
		if err := validateResumeTabSession(ctx, metadata, tab); err != nil {
			return fmt.Errorf("instance tab %q: %w", tab.SessionID, err)
		}
	}
	return nil
}

func resolveResumeWorkspace(ctx context.Context, sess *session.Session) (dir, canonical string, err error) {
	dir, err = session.ResolveWorkingDir(ctx, sess, nil)
	if err != nil {
		return "", "", err
	}
	canonical, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return "", "", errors.New("workspace unavailable")
	}
	if err := resumeWorkspacePolicy(dir, canonical); err != nil {
		return "", "", err
	}
	return dir, canonical, nil
}

func validateResumeTabSession(ctx context.Context, sess *session.Session, tab programresume.Tab) error {
	if sess == nil || sess.ID != tab.SessionID || sess.WorkingDir != tab.WorkingDir || string(sess.GetSafetyPolicy()) != tab.Safety {
		return errors.New("session metadata changed")
	}
	if sessionPermissionsHash(sess.ClonePermissions()) != tab.PermissionsHash {
		return errors.New("session permissions changed or cannot be verified")
	}
	_, canonical, err := resolveResumeWorkspace(ctx, sess)
	if err != nil {
		return err
	}
	if canonical != tab.Canonical {
		return errors.New("workspace unavailable or changed")
	}
	return nil
}

// A saved instance does not bind ignore rules. Reject even readable policies
// until their contents and discovery can be bound to the runtime.
func resumeWorkspacePolicy(dirs ...string) error {
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			return errors.New("resume workspace must be absolute")
		}
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("checking workspace policy %s: %w", dir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("checking workspace policy %s: not a directory", dir)
		}
		for {
			candidate := filepath.Join(dir, ".agentsignore")
			_, err := os.Lstat(candidate)
			if err == nil {
				return fmt.Errorf("resume cannot verify workspace policy %s", candidate)
			}
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("checking workspace policy %s: %w", candidate, err)
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return nil
}
