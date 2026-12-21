package markdowntransform

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

func setProcessGroup(*exec.Cmd) {}

// processGroupKiller returns a func killing cmd's remaining descendants:
// they share a job object that terminates its processes when closed.
func processGroupKiller(cmd *exec.Cmd) func() {
	job, err := killOnCloseJob(uint32(cmd.Process.Pid)) //nolint:gosec // Pid fits in uint32 on Windows
	if err != nil {
		return func() {}
	}
	return func() { _ = windows.CloseHandle(job) }
}

func killOnCloseJob(pid uint32) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), //nolint:gosec // Windows API requires unsafe.Pointer
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	defer windows.CloseHandle(process) //nolint:errcheck // best-effort cleanup
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}
