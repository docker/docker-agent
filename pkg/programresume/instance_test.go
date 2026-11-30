package programresume

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testPackageDir = func() string {
	wd, _ := os.Getwd()
	return wd
}()

func testInstance(t *testing.T) Instance {
	t.Helper()
	dir := t.TempDir()
	agent := filepath.Join(dir, "agent.yaml")
	return Instance{
		Version:        Version(),
		Agent:          agent,
		AgentCanonical: agent,
		ConfigDir:      dir,
		DataDir:        dir,
		SessionDB:      filepath.Join(dir, "sessions.db"),
		Tabs: []Tab{
			{SessionID: "first", WorkingDir: dir, Canonical: dir},
			{SessionID: "-1", WorkingDir: dir, Canonical: dir, Safety: "strict", PermissionsHash: PermissionsHash([]string{"read_file"}, nil, []string{"shell"})},
		},
		Active: "-1",
	}
}

func testInstanceDataDir(t *testing.T) string {
	t.Helper()
	if !instanceStoreSupported {
		t.Skip("private instance storage is not supported on this build/platform")
	}
	if runtime.GOOS == "linux" && testPackageDir != "" {
		// Linux /tmp is typically 1777 (world-writable); host the temp dir under
		// the package checkout directory so ancestors are 0755/0700 without touching $HOME.
		t.Setenv("TMPDIR", testPackageDir)
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

func TestInstanceStoreUnsupportedPlatformFailsClosed(t *testing.T) {
	if instanceStoreSupported {
		t.Skip("instance storage is supported on this build/platform")
	}
	store, err := OpenInstanceStore(t.TempDir())
	require.Error(t, err)
	assert.Nil(t, store)
}

func TestInstanceStoreRoundTripAndReplacement(t *testing.T) {
	dir := testInstanceDataDir(t)
	store, err := OpenInstanceStore(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	id, err := NewInstanceID()
	require.NoError(t, err)
	require.True(t, ValidInstanceID(id))

	first := testInstance(t)
	require.NoError(t, store.Save(id, first))
	actual, err := store.Load(id)
	require.NoError(t, err)
	assert.Equal(t, first, actual)

	first.Active = "first"
	first.Tabs = first.Tabs[:1]
	require.NoError(t, store.Save(id, first))
	actual, err = store.Load(id)
	require.NoError(t, err)
	assert.Equal(t, first, actual)

	require.NoError(t, store.Delete(id))
	_, err = store.Load(id)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestInstanceStoreOpenExistingDoesNotCreateDir(t *testing.T) {
	dir := testInstanceDataDir(t)
	store, err := OpenExistingInstanceStore(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Nil(t, store)
	_, statErr := os.Stat(filepath.Join(dir, instanceDirName))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestInstanceStoreRejectsInvalidState(t *testing.T) {
	store, err := OpenInstanceStore(testInstanceDataDir(t))
	require.NoError(t, err)
	defer store.Close()

	id, err := NewInstanceID()
	require.NoError(t, err)
	state := testInstance(t)
	for _, bad := range []string{"", "../escape", id + "/../x", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "not-a-hex-id"} {
		require.Error(t, store.Save(bad, state))
		_, err := store.Load(bad)
		require.Error(t, err)
		require.Error(t, store.Delete(bad))
	}
	for _, mutate := range []func(*Instance){
		func(s *Instance) { s.Version++ },
		func(s *Instance) { s.Agent = "relative" },
		func(s *Instance) { s.AgentCanonical = "relative" },
		func(s *Instance) { s.ConfigDir = "relative" },
		func(s *Instance) { s.DataDir = "relative" },
		func(s *Instance) { s.SessionDB = "relative" },
		func(s *Instance) { s.Tabs[0].Safety = "unsafe" },
		func(s *Instance) { s.Tabs[0].PermissionsHash = "not-sha256" },
		func(s *Instance) { s.Tabs[0].SessionID = "bad\nid" },
		func(s *Instance) { s.Tabs = nil },
		func(s *Instance) { s.Active = "missing" },
		func(s *Instance) { s.Tabs[1].SessionID = s.Tabs[0].SessionID },
		func(s *Instance) { s.Tabs[0].Canonical = "relative" },
	} {
		bad := testInstance(t)
		mutate(&bad)
		assert.Error(t, store.Save(id, bad))
	}
}

func TestInstanceStoreRejectsTamperedFiles(t *testing.T) {
	dir := testInstanceDataDir(t)
	store, err := OpenInstanceStore(dir)
	require.NoError(t, err)
	defer store.Close()

	id, err := NewInstanceID()
	require.NoError(t, err)
	name := filepath.Join(dir, instanceDirName, id+".json")
	for _, contents := range []string{"{", `{"version":999}`, `{"version":1,"unknown":true}`, `{} {}`} {
		require.NoError(t, os.WriteFile(name, []byte(contents), 0o600))
		_, err := store.Load(id)
		require.Error(t, err)
	}

	require.NoError(t, os.Remove(name))
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err = store.Load(id)
	assert.Error(t, err)
}

func TestInstanceStoreRejectsSymlinkDirectory(t *testing.T) {
	dir, target := testInstanceDataDir(t), t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, instanceDirName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := OpenInstanceStore(dir)
	assert.Error(t, err)
}

func TestPermissionsHashDeterministic(t *testing.T) {
	assert.Empty(t, PermissionsHash(nil, nil, nil))
	assert.Empty(t, PermissionsHash([]string{}, nil, []string{}))
	h1 := PermissionsHash([]string{"read_file"}, nil, []string{"shell"})
	h2 := PermissionsHash([]string{"read_file"}, []string{}, []string{"shell"})
	h3 := PermissionsHash([]string{"read_file"}, nil, []string{"write_file"})
	assert.Len(t, h1, 64)
	assert.Equal(t, h1, h2)
	assert.NotEqual(t, h1, h3)
}

func TestInstanceStorePrunesStaleFilesAndKeepsCurrent(t *testing.T) {
	dir := testInstanceDataDir(t)
	store, err := OpenInstanceStore(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	staleID, err := NewInstanceID()
	require.NoError(t, err)
	freshID, err := NewInstanceID()
	require.NoError(t, err)
	keepID, err := NewInstanceID()
	require.NoError(t, err)

	state := testInstance(t)
	require.NoError(t, store.Save(staleID, state))
	require.NoError(t, store.Save(freshID, state))
	require.NoError(t, store.Save(keepID, state))

	subDir := filepath.Join(dir, instanceDirName)
	staleTmp := filepath.Join(subDir, ".stale.tmp")
	notes := filepath.Join(subDir, "notes.txt")
	require.NoError(t, os.WriteFile(staleTmp, []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(notes, []byte("keep"), 0o600))

	now := time.Now()
	old := now.Add(-StaleInstanceMaxAge - time.Hour)
	for _, p := range []string{
		filepath.Join(subDir, staleID+".json"),
		filepath.Join(subDir, keepID+".json"),
		staleTmp,
		notes,
	} {
		require.NoError(t, os.Chtimes(p, old, old))
	}

	store.Prune(now, StaleInstanceMaxAge, keepID)

	_, err = store.Load(staleID)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(staleTmp)
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = store.Load(freshID)
	require.NoError(t, err)
	_, err = store.Load(keepID)
	require.NoError(t, err)
	assert.FileExists(t, notes)
}
