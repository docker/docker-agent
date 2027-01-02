//go:build !windows

package markdown

func defaultIsLocalPath(path string) bool {
	return !isUNCPath(path) && !isWindowsDrivePath(path)
}

func defaultLocalFileExists(path string) bool {
	_, err := statFile(path)
	return err == nil
}
