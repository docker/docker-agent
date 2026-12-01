package root

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/paths"
)

func TestResumeHooksRejectInvalidConfigurations(t *testing.T) {
	for _, tc := range []struct {
		name, userConfig, dropIn string
		wantError                bool
	}{
		{name: "missing"},
		{name: "unrelated newer settings", userConfig: "settings:\n  future_setting: yes\n"},
		{name: "valid user hook", userConfig: "settings:\n  hooks:\n    stop:\n      - type: command\n        command: echo ok\n"},
		{name: "unknown user event", userConfig: "settings:\n  hooks:\n    pre_tool_uss:\n      - type: command\n        command: echo bad\n", wantError: true},
		{name: "unknown user field", userConfig: "settings:\n  hooks:\n    stop:\n      - type: command\n        commannd: echo bad\n", wantError: true},
		{name: "invalid user hook", userConfig: "settings:\n  hooks:\n    stop:\n      - type: teleport\n        command: echo bad\n", wantError: true},
		{name: "valid drop-in", dropIn: "stop:\n  - type: command\n    command: echo ok\n"},
		{name: "invalid drop-in", dropIn: "stop: [unclosed\n", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			paths.SetConfigDir(dir)
			t.Cleanup(func() { paths.SetConfigDir("") })
			if tc.userConfig != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(tc.userConfig), 0o600))
			}
			if tc.dropIn != "" {
				require.NoError(t, os.Mkdir(filepath.Join(dir, "hooks.d"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "hooks.d", "guard.yaml"), []byte(tc.dropIn), 0o600))
			}
			_, err := resumeHooks()
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestResumeHooksRejectsDanglingConfigSymlink(t *testing.T) {
	dir := t.TempDir()
	paths.SetConfigDir(dir)
	t.Cleanup(func() { paths.SetConfigDir("") })

	link := filepath.Join(dir, "config.yaml")
	if err := os.Symlink(filepath.Join(dir, "missing-target.yaml"), link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	_, err := resumeHooks()
	require.Error(t, err)
}
