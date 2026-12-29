package root

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/programresume"
	"github.com/docker/docker-agent/pkg/session"
)

func TestPreflightInstanceChecksEveryTab(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	agent := filepath.Join(base, "agent.yaml")
	require.NoError(t, os.WriteFile(agent, []byte("agents:\n  root:\n    model: openai/gpt-4o\n"), 0o600))
	agentCanonical, err := filepath.EvalSymlinks(agent)
	require.NoError(t, err)

	firstDir, secondDir := filepath.Join(base, "a"), filepath.Join(base, "b")
	require.NoError(t, os.Mkdir(firstDir, 0o700))
	require.NoError(t, os.Mkdir(secondDir, 0o700))
	firstCanonical, err := filepath.EvalSymlinks(firstDir)
	require.NoError(t, err)
	secondCanonical, err := filepath.EvalSymlinks(secondDir)
	require.NoError(t, err)

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	first := session.New(session.WithID("custom-first"), session.WithWorkingDir(firstDir), session.WithSafetyPolicy(session.SafetyPolicyStrict))
	second := session.New(session.WithID("-1"), session.WithWorkingDir(secondDir), session.WithSafetyPolicy(session.SafetyPolicyAutonomous))
	require.NoError(t, store.AddSession(t.Context(), first))
	require.NoError(t, store.AddSession(t.Context(), second))

	state := programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agent,
		AgentCanonical: agentCanonical,
		ConfigDir:      base,
		DataDir:        base,
		SessionDB:      filepath.Join(base, "sessions.db"),
		Active:         first.ID,
		Tabs: []programresume.Tab{
			{SessionID: first.ID, WorkingDir: firstDir, Canonical: firstCanonical, Safety: "strict"},
			{SessionID: second.ID, WorkingDir: secondDir, Canonical: secondCanonical, Safety: "autonomous"},
		},
	}
	reader := store.(session.ResumeMetadataStore)
	require.NoError(t, preflightInstance(t.Context(), state, reader))

	policy := filepath.Join(secondDir, ".agentsignore")
	require.NoError(t, os.WriteFile(policy, []byte("secret\n"), 0o600))
	require.ErrorContains(t, preflightInstance(t.Context(), state, reader), "cannot verify workspace policy")
	require.NoError(t, os.Remove(policy))

	for _, mutate := range []func(*programresume.Tab){
		func(tab *programresume.Tab) { tab.SessionID = "missing" },
		func(tab *programresume.Tab) { tab.WorkingDir = firstDir },
		func(tab *programresume.Tab) { tab.Canonical = firstCanonical },
		func(tab *programresume.Tab) { tab.Safety = "strict" },
	} {
		bad := state
		bad.Tabs = slices.Clone(state.Tabs)
		mutate(&bad.Tabs[1])
		require.Error(t, preflightInstance(t.Context(), bad, reader))
	}

	// Mutating session permissions without matching PermissionsHash fails closed.
	second.SetPermissions(&session.PermissionsConfig{Deny: []string{"shell"}})
	require.NoError(t, store.UpdateSession(t.Context(), second))
	require.ErrorContains(t, preflightInstance(t.Context(), state, reader), "session permissions")

	// When PermissionsHash matches the stored session permissions, preflight passes.
	bound := state
	bound.Tabs = slices.Clone(state.Tabs)
	bound.Tabs[1].PermissionsHash = sessionPermissionsHash(second.ClonePermissions())
	require.NoError(t, preflightInstance(t.Context(), bound, reader))

	// Removing the second workspace fails the entire instance.
	require.NoError(t, os.Remove(secondDir))
	require.Error(t, preflightInstance(t.Context(), bound, reader))
}

func TestResumeWorkspacePolicyRejectsPresentOrUninspectablePolicies(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	child := filepath.Join(base, "child")
	require.NoError(t, os.Mkdir(child, 0o700))
	require.NoError(t, resumeWorkspacePolicy(child))
	require.ErrorContains(t, resumeWorkspacePolicy("relative"), "absolute")
	file := filepath.Join(base, "not-a-directory")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.ErrorContains(t, resumeWorkspacePolicy(file), "checking workspace policy")

	policy := filepath.Join(base, ".agentsignore")
	require.NoError(t, os.WriteFile(policy, []byte("secret\n"), 0o600))
	require.ErrorContains(t, resumeWorkspacePolicy(child), "cannot verify")
	require.NoError(t, os.Remove(policy))
	require.NoError(t, os.Mkdir(policy, 0o700))
	require.ErrorContains(t, resumeWorkspacePolicy(child), "cannot verify")
	require.NoError(t, os.Remove(policy))

	if err := os.Symlink(filepath.Join(base, "missing"), policy); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.ErrorContains(t, resumeWorkspacePolicy(child), "cannot verify")
}

func TestPreflightInstanceRejectsRetargetedSymlinks(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	agentA := filepath.Join(base, "agent-a.yaml")
	agentB := filepath.Join(base, "agent-b.yaml")
	agentLink := filepath.Join(base, "agent-link.yaml")
	require.NoError(t, os.WriteFile(agentA, []byte("a"), 0o600))
	require.NoError(t, os.WriteFile(agentB, []byte("b"), 0o600))
	if err := os.Symlink(agentA, agentLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	agentCanonical, err := filepath.EvalSymlinks(agentLink)
	require.NoError(t, err)

	a, b, link := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "link")
	require.NoError(t, os.Mkdir(a, 0o700))
	require.NoError(t, os.Mkdir(b, 0o700))
	require.NoError(t, os.Symlink(a, link))
	canonical, err := filepath.EvalSymlinks(link)
	require.NoError(t, err)

	store := session.NewInMemorySessionStore()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sess := session.New(session.WithWorkingDir(link))
	require.NoError(t, store.AddSession(t.Context(), sess))

	state := programresume.Instance{
		Version:        programresume.Version(),
		Agent:          agentLink,
		AgentCanonical: agentCanonical,
		ConfigDir:      base,
		DataDir:        base,
		SessionDB:      filepath.Join(base, "sessions.db"),
		Active:         sess.ID,
		Tabs:           []programresume.Tab{{SessionID: sess.ID, WorkingDir: link, Canonical: canonical}},
	}
	reader := store.(session.ResumeMetadataStore)
	require.NoError(t, preflightInstance(t.Context(), state, reader))

	// Retargeting agent symlink must fail closed.
	require.NoError(t, os.Remove(agentLink))
	require.NoError(t, os.Symlink(agentB, agentLink))
	require.ErrorContains(t, preflightInstance(t.Context(), state, reader), "agent file")
	require.NoError(t, os.Remove(agentLink))
	require.NoError(t, os.Symlink(agentA, agentLink))
	require.NoError(t, preflightInstance(t.Context(), state, reader))

	// Retargeting workspace symlink must fail closed.
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(b, link))
	require.Error(t, preflightInstance(t.Context(), state, reader))
}
