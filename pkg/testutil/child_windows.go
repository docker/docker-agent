package testutil

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// StartWindowsChild leaves a bounded PowerShell child in the shell's job.
const StartWindowsChild = `$child = Start-Process -FilePath (Get-Process -Id $PID).Path -WorkingDirectory $PWD.Path -NoNewWindow -PassThru -ArgumentList '-NoProfile -NonInteractive -Command for ($i=0; $i -lt 600 -and !(Test-Path child.stop); $i++) { Start-Sleep -Milliseconds 100 }'
Set-Content -Path child.pid -Value $child.Id -Encoding ascii`

// LiveWindowsChild holds the process handle across shutdown so PID reuse
// cannot change which process the test waits for.
func LiveWindowsChild(t *testing.T, dir string) windows.Handle {
	t.Helper()
	pidText, err := os.ReadFile(filepath.Join(dir, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(string(pidText)), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer func() { _ = windows.CloseHandle(handle) }()
		if err := os.WriteFile(filepath.Join(dir, "child.stop"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		state, err := windows.WaitForSingleObject(handle, 5000)
		if err != nil {
			t.Fatal(err)
		}
		if state != windows.WAIT_OBJECT_0 {
			t.Fatal("child did not exit after cleanup")
		}
	})
	state, err := windows.WaitForSingleObject(handle, 200)
	if err != nil {
		t.Fatal(err)
	}
	if state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatal("child exited with its owning shell")
	}
	return handle
}
