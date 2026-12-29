package session_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/session/sqlitestore"
)

func TestResumeMetadataStores(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		open func(*testing.T) session.Store
	}{
		{"memory", func(*testing.T) session.Store { return session.NewInMemorySessionStore() }},
		{"sqlite", func(t *testing.T) session.Store {
			t.Helper()
			store, err := sqlitestore.New(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
			require.NoError(t, err)
			return store
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := tc.open(t)
			defer store.Close()
			reader, ok := store.(session.ResumeMetadataStore)
			require.True(t, ok)

			_, err := reader.ResumeMetadata(t.Context(), "missing")
			require.ErrorIs(t, err, session.ErrNotFound)

			// Exercise arbitrary non-UUID session IDs alongside message payloads.
			sess := session.New(
				session.WithID("-1"),
				session.WithWorkingDir(t.TempDir()),
				session.WithSafetyPolicy(session.SafetyPolicyAutonomous),
				session.WithPermissions(&session.PermissionsConfig{Deny: []string{"shell"}, Ask: []string{"write_file"}}),
			)
			sess.AddMessage(session.UserMessage("do not load conversation body"))
			require.NoError(t, store.AddSession(t.Context(), sess))

			metadata, err := reader.ResumeMetadata(t.Context(), sess.ID)
			require.NoError(t, err)
			assert.Equal(t, sess.ID, metadata.ID)
			assert.Equal(t, sess.WorkingDir, metadata.WorkingDir)
			assert.Equal(t, sess.GetSafetyPolicy(), metadata.GetSafetyPolicy())
			assert.Equal(t, sess.ClonePermissions(), metadata.ClonePermissions())
			assert.Empty(t, metadata.Messages)
		})
	}
}
