package markdown

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type resolvedLink struct {
	uri       string
	clickable bool
}

// resolveLinkTarget classifies a Markdown link target for OSC 8 emission.
// Allowed URI schemes are kept as-is, existing local paths (relative to
// workingDir or absolute, with optional :line / :line:col / #fragment suffixes)
// become file:// URIs, and unresolvable targets or unsupported schemes degrade
// to plain text.
func resolveLinkTarget(target, workingDir string) resolvedLink {
	clean := strings.TrimSpace(stripEscapes(target, false))
	if clean == "" || strings.HasPrefix(clean, "#") {
		return resolvedLink{}
	}

	if hasAllowedLinkScheme(clean) {
		return resolvedLink{uri: clean, clickable: true}
	}

	if hasUnsupportedScheme(clean) {
		return resolvedLink{}
	}

	if uri, ok := resolveLocalFileURI(clean, workingDir); ok {
		return resolvedLink{uri: uri, clickable: true}
	}

	return resolvedLink{}
}

func hasAllowedLinkScheme(s string) bool {
	return hasPrefixFold(s, "http://") ||
		hasPrefixFold(s, "https://") ||
		hasPrefixFold(s, "mailto:") ||
		hasPrefixFold(s, "file://")
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// hasUnsupportedScheme reports whether s starts with an RFC 3986 scheme other
// than the allowed schemes, excluding Windows drive paths (C:\..., C:/...) and
// filenames carrying :line / :line:col suffixes (loop.go:42).
func hasUnsupportedScheme(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	if isWindowsDrivePath(s) {
		return false
	}
	scheme := s[:colon]
	if !isRFC3986Scheme(scheme) {
		return false
	}
	if isLineColSuffix(s[colon+1:]) {
		return false
	}
	return true
}

func isRFC3986Scheme(s string) bool {
	if s == "" || !isASCIIAlpha(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlpha(c) && !isASCIIDigit(c) && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isWindowsDrivePath(s string) bool {
	return len(s) >= 3 && isASCIIAlpha(s[0]) && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// isLineColSuffix reports whether s (after a ':') looks like a line or
// line:col or range suffix, e.g. "42", "42:10", "42-50", "42:10-50:2",
// optionally followed by a "#fragment".
func isLineColSuffix(s string) bool {
	if hash := strings.IndexByte(s, '#'); hash >= 0 {
		s = s[:hash]
	}
	if s == "" {
		return false
	}
	start, end, hasRange := strings.Cut(s, "-")
	if !isLineColPart(start) {
		return false
	}
	if hasRange && !isLineColPart(end) {
		return false
	}
	return true
}

// isLineColPart matches "<digits>" or "<digits>:<digits>".
func isLineColPart(s string) bool {
	if s == "" {
		return false
	}
	line, col, hasCol := strings.Cut(s, ":")
	if !isAllDigits(line) {
		return false
	}
	if hasCol && !isAllDigits(col) {
		return false
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

// stripLineCol removes a trailing :line, :line:col, or :line-line suffix from
// path without touching a Windows drive letter prefix.
func stripLineCol(path string) string {
	// Walk back at most two colon-separated numeric segments (:line:col or :line).
	for range 2 {
		colon := strings.LastIndexByte(path, ':')
		if colon <= 0 {
			break
		}
		if colon == 1 && isASCIIAlpha(path[0]) && (len(path) == 2 || path[2] == '/' || path[2] == '\\') {
			break
		}
		suffix := path[colon+1:]
		if !isLineColSuffix(suffix) {
			break
		}
		path = path[:colon]
	}
	return path
}

func resolveLocalFileURI(target, workingDir string) (string, bool) {
	// Check the full path first so filenames containing '#' or ':' resolve to
	// themselves rather than a prefix file.
	if uri, ok := statLocalFile(target, workingDir); ok {
		return uri, true
	}
	if stripped := stripLineCol(target); stripped != target {
		if uri, ok := statLocalFile(stripped, workingDir); ok {
			return uri, true
		}
	}
	// Fall back to stripping a recognized #L... line fragment at the final '#'
	// (e.g. ./notes#draft.md#L42 -> ./notes#draft.md).
	if idx := strings.LastIndexByte(target, '#'); idx > 0 && isLineFragment(target[idx+1:]) {
		if uri, ok := statLocalFile(stripLineCol(target[:idx]), workingDir); ok {
			return uri, true
		}
	}
	return "", false
}

// isLineFragment matches GitHub/editor-style line fragments:
// L<digits>[C<digits>][-L<digits>[C<digits>]] (case-insensitive).
func isLineFragment(frag string) bool {
	if frag == "" {
		return false
	}
	start, end, hasRange := strings.Cut(frag, "-")
	if !isLineFragmentPart(start) {
		return false
	}
	if hasRange && !isLineFragmentPart(end) {
		return false
	}
	return true
}

func isLineFragmentPart(part string) bool {
	if len(part) < 2 || (part[0] != 'L' && part[0] != 'l') {
		return false
	}
	rest := part[1:]
	if cIdx := strings.IndexAny(rest, "Cc"); cIdx >= 0 {
		return isAllDigits(rest[:cIdx]) && isAllDigits(rest[cIdx+1:])
	}
	return isAllDigits(rest)
}

func statLocalFile(candidate, workingDir string) (string, bool) {
	if uri, ok := tryStatPath(candidate, workingDir); ok {
		return uri, true
	}
	if strings.Contains(candidate, "%") {
		if unescaped, err := url.PathUnescape(candidate); err == nil && unescaped != candidate {
			if uri, ok := tryStatPath(unescaped, workingDir); ok {
				return uri, true
			}
		}
	}
	return "", false
}

// Win32 GetDriveTypeW return values.
const (
	driveRemovable uint32 = 2
	driveFixed     uint32 = 3
	driveRemote    uint32 = 4
	driveCDROM     uint32 = 5
	driveRAMDisk   uint32 = 6
)

func isLocalDriveType(driveType uint32) bool {
	switch driveType {
	case driveFixed, driveRemovable, driveCDROM, driveRAMDisk:
		return true
	default:
		return false
	}
}

// isLocalWindowsDrivePath checks that path is on a Windows drive letter whose
// root reports a local drive type, rejecting UNC and remote/mapped drives.
func isLocalWindowsDrivePath(path string, getDriveType func(root string) uint32) bool {
	if isUNCPath(path) || !isWindowsDrivePath(path) {
		return false
	}
	return isLocalDriveType(getDriveType(path[:2] + `\`))
}

type dirHandle interface {
	Lstat(name string) (os.FileInfo, error)
	OpenDir(name string) (dirHandle, error)
	Close() error
}

type osRootHandle struct {
	root *os.Root
}

func openOSRootHandle(dir string) (dirHandle, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return osRootHandle{root: r}, nil
}

func (h osRootHandle) Lstat(name string) (os.FileInfo, error) {
	return h.root.Lstat(name)
}

func (h osRootHandle) OpenDir(name string) (dirHandle, error) {
	sub, err := h.root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return osRootHandle{root: sub}, nil
}

func (h osRootHandle) Close() error {
	return h.root.Close()
}

var (
	isLocalPath     = defaultIsLocalPath
	localFileExists = defaultLocalFileExists
	openRootHandle  = openOSRootHandle
	statFile        = os.Stat
)

// isUNCPath reports whether path starts with a Windows UNC / network share
// prefix (\\server\share, //server/share, or mixed leading slashes).
func isUNCPath(path string) bool {
	return len(path) >= 2 && (path[0] == '\\' || path[0] == '/') && (path[1] == '\\' || path[1] == '/')
}

// splitRootAndParts splits a cleaned absolute path into its root prefix
// (e.g. "C:\" or "/") and its remaining path components.
func splitRootAndParts(path string) (root string, parts []string, ok bool) {
	if isWindowsDrivePath(path) {
		root = path[:2] + `\`
		rest := path[3:]
		if rest == "" {
			return root, nil, true
		}
		parts = strings.FieldsFunc(rest, func(r rune) bool { return r == '\\' || r == '/' })
		return root, parts, true
	}
	if strings.HasPrefix(path, "/") {
		rest := strings.TrimLeft(path, "/")
		if rest == "" {
			return "/", nil, true
		}
		parts = strings.Split(rest, "/")
		return "/", parts, true
	}
	return "", nil, false
}

// walkLocalPathNoFollow verifies that every component of path from the root
// down to the leaf exists and is not a symlink or reparse point. Each step
// operates relative to an open parent directory handle (os.Root) so an earlier
// parent cannot be re-resolved by pathname or swapped to a remote symlink.
func walkLocalPathNoFollow(path string, openRoot func(string) (dirHandle, error), isReparse func(os.FileInfo) bool) bool {
	rootPath, parts, ok := splitRootAndParts(path)
	if !ok {
		return false
	}
	cur, err := openRoot(rootPath)
	if err != nil {
		return false
	}
	defer func() {
		if cur != nil {
			_ = cur.Close()
		}
	}()

	if len(parts) == 0 {
		fi, err := cur.Lstat(".")
		return err == nil && !isReparse(fi)
	}

	for i, part := range parts {
		fi, err := cur.Lstat(part)
		if err != nil || isReparse(fi) {
			return false
		}
		if i == len(parts)-1 {
			return true
		}
		if !fi.IsDir() {
			return false
		}
		next, err := cur.OpenDir(part)
		if err != nil {
			return false
		}
		_ = cur.Close()
		cur = next
	}
	return false
}

func tryStatPath(candidate, workingDir string) (string, bool) {
	if candidate == "" || isUNCPath(candidate) {
		return "", false
	}
	var resolved string
	switch {
	case filepath.IsAbs(candidate):
		resolved = filepath.Clean(candidate)
	case workingDir != "":
		if isUNCPath(workingDir) {
			return "", false
		}
		resolved = filepath.Clean(filepath.Join(workingDir, candidate))
	default:
		return "", false
	}
	if isUNCPath(resolved) {
		return "", false
	}
	if !filepath.IsAbs(resolved) {
		abs, err := filepath.Abs(resolved)
		if err != nil {
			return "", false
		}
		resolved = abs
	}
	if !isLocalPath(resolved) {
		return "", false
	}
	if !localFileExists(resolved) {
		return "", false
	}
	return filePathToURI(resolved), true
}

// filePathToURI converts an absolute filesystem path (POSIX, Windows drive,
// or Windows UNC) into a properly percent-encoded file:// URI.
func filePathToURI(absPath string) string {
	// Windows UNC path: \\server\share\path or //server/share/path
	if strings.HasPrefix(absPath, `\\`) || strings.HasPrefix(absPath, "//") {
		slashed := strings.ReplaceAll(absPath, `\`, "/")
		trimmed := strings.TrimPrefix(slashed, "//")
		host, rest, hasRest := strings.Cut(trimmed, "/")
		if !hasRest {
			return "file://" + host
		}
		return "file://" + host + "/" + escapePathSegments(rest)
	}

	// Windows drive path: C:\path or C:/path
	if len(absPath) >= 2 && isASCIIAlpha(absPath[0]) && absPath[1] == ':' {
		slashed := strings.ReplaceAll(absPath, `\`, "/")
		drive := slashed[:2]
		rest := strings.TrimPrefix(slashed[2:], "/")
		if rest == "" {
			return "file:///" + drive + "/"
		}
		return "file:///" + drive + "/" + escapePathSegments(rest)
	}

	// POSIX path: /a/b/c
	slashed := filepath.ToSlash(absPath)
	trimmed := strings.TrimPrefix(slashed, "/")
	if trimmed == "" {
		return "file:///"
	}
	return "file:///" + escapePathSegments(trimmed)
}

func escapePathSegments(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
