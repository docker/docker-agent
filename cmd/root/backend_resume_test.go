package root

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/session"
)

// localBackendWithStore returns a localBackend whose session store is the
// supplied in-memory one, bypassing the lazy SQLite open so ResumeWorkingDir
// can be tested without touching disk.
func localBackendWithStore(f *runExecFlags, store session.Store) *localBackend {
	b := &localBackend{flags: f}
	b.storeOnce.Do(func() { b.store = store })
	return b
}

func TestResumeWorkingDir(t *testing.T) {
	t.Parallel()

	t.Run("returns the stored working dir of an existing session", func(t *testing.T) {
		dir := t.TempDir()
		store := session.NewInMemorySessionStore()
		require.NoError(t, store.AddSession(t.Context(), session.New(
			session.WithID("card-1"),
			session.WithWorkingDir(dir),
		)))

		b := localBackendWithStore(&runExecFlags{sessionID: "card-1"}, store)

		got, found, err := b.ResumeWorkingDir(t.Context())
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, dir, got)
	})

	t.Run("resolves relative ref to an existing session", func(t *testing.T) {
		dir := t.TempDir()
		store := session.NewInMemorySessionStore()
		require.NoError(t, store.AddSession(t.Context(), session.New(
			session.WithID("card-rel"),
			session.WithWorkingDir(dir),
		)))

		b := localBackendWithStore(&runExecFlags{sessionID: "-1"}, store)

		got, found, err := b.ResumeWorkingDir(t.Context())
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, dir, got)
	})

	t.Run("no --session", func(t *testing.T) {
		b := localBackendWithStore(&runExecFlags{}, session.NewInMemorySessionStore())
		_, found, err := b.ResumeWorkingDir(t.Context())
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("relative ref with empty store", func(t *testing.T) {
		b := localBackendWithStore(&runExecFlags{sessionID: "-1"}, session.NewInMemorySessionStore())
		_, _, err := b.ResumeWorkingDir(t.Context())
		require.ErrorContains(t, err, "out of range")
	})

	t.Run("unknown ID", func(t *testing.T) {
		b := localBackendWithStore(&runExecFlags{sessionID: "missing"}, session.NewInMemorySessionStore())
		_, found, err := b.ResumeWorkingDir(t.Context())
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("session without a stored working dir still reports found", func(t *testing.T) {
		store := session.NewInMemorySessionStore()
		require.NoError(t, store.AddSession(t.Context(), session.New(session.WithID("card-2"))))

		b := localBackendWithStore(&runExecFlags{sessionID: "card-2"}, store)
		got, found, err := b.ResumeWorkingDir(t.Context())
		require.NoError(t, err)
		assert.True(t, found)
		assert.Empty(t, got)
	})

	t.Run("stored dir that no longer exists still reports found", func(t *testing.T) {
		store := session.NewInMemorySessionStore()
		require.NoError(t, store.AddSession(t.Context(), session.New(
			session.WithID("card-3"),
			session.WithWorkingDir("/no/such/directory"),
		)))

		b := localBackendWithStore(&runExecFlags{sessionID: "card-3"}, store)
		got, found, err := b.ResumeWorkingDir(t.Context())
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "/no/such/directory", got)
	})
}

func TestResumeWorktreeError(t *testing.T) {
	t.Parallel()

	existingDir := t.TempDir()
	require.ErrorContains(t, resumeWorktreeError(existingDir), "it continues in "+existingDir)
	require.ErrorContains(t, resumeWorktreeError("/no/such/directory"), "is no longer available")
	require.ErrorContains(t, resumeWorktreeError(""), "run it again without --worktree or --worktree-pr")
}
