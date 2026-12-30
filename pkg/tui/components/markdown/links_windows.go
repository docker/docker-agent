//go:build windows

package markdown

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func defaultIsLocalPath(path string) bool {
	return isLocalWindowsDrivePath(path, windowsGetDriveType)
}

func windowsGetDriveType(root string) uint32 {
	ptr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0
	}
	return windows.GetDriveType(ptr)
}

func defaultLocalFileExists(path string) bool {
	return walkLocalPathNoFollow(path, openRootHandle, isWindowsReparsePoint)
}

func isWindowsReparsePoint(fi os.FileInfo) bool {
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return true
	}
	if data, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok && data != nil {
		return data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	}
	return false
}
