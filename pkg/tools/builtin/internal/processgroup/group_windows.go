package processgroup

import (
	"os"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type Group struct {
	jobHandle windows.Handle
	once      sync.Once
}

func SysProcAttr() *syscall.SysProcAttr {
	return nil
}

func attach(proc *os.Process) (*Group, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}

	if err := setLimits(job, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(proc.Pid)) //nolint:gosec // proc.Pid fits in uint32 on Windows
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	defer func() { _ = windows.CloseHandle(handle) }()
	if err := windows.AssignProcessToJobObject(job, handle); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	return &Group{jobHandle: job}, nil
}

func setLimits(job windows.Handle, flags uint32) error {
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: flags,
		},
	}
	_, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), //nolint:gosec // Windows API requires unsafe.Pointer
		uint32(unsafe.Sizeof(info)),
	)
	return err
}

// Release lets detached descendants survive a normal shell exit.
func (pg *Group) Release() {
	pg.once.Do(func() {
		_ = setLimits(pg.jobHandle, 0)
		_ = windows.CloseHandle(pg.jobHandle)
	})
}

// Close terminates remaining members and reports whether it closed a retained job.
func (pg *Group) Close() bool {
	closed := false
	if pg != nil {
		pg.once.Do(func() {
			closed = windows.CloseHandle(pg.jobHandle) == nil
		})
	}
	return closed
}

func Terminate(proc *os.Process, pg *Group, _ bool) error {
	pg.Close()
	return proc.Kill()
}
