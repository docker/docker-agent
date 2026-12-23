package editor

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// validateFilePath checks that a path is safe: no path traversal, no symlinks.
func validateFilePath(path string) (os.FileInfo, error) {
	if strings.Contains(path, "..") {
		return nil, os.ErrPermission
	}

	clean := filepath.Clean(path)

	info, err := os.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, os.ErrPermission
	}
	return info, nil
}

// Supported file extensions for drag-and-drop attachments
var supportedFileExtensions = []string{
	// Images
	".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg",
	// PDFs
	".pdf",
	// Text files (future)
	// ".txt", ".md", ".json", ".yaml", ".yml", ".toml",
}

// ParsePastedFiles attempts to parse pasted content as file paths.
// It handles different terminal formats:
// - Unix: space-separated with backslash escaping
// - Windows: quoted and/or whitespace-separated paths, backslashes literal
// - Windows Terminal (incl. WSL): quote-wrapped paths
// - Single file: just the path
//
// Returns nil if the content doesn't look like file paths.
func ParsePastedFiles(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}

	// NOTE: Rio terminal on Windows adds NULL chars for some reason.
	s = strings.ReplaceAll(s, "\x00", "")

	// Recognize local file:// URI lists (e.g. Linux file managers pasting text/uri-list)
	if uriPaths := parseURIList(s, false); len(uriPaths) > 0 {
		return uriPaths
	}

	// Try simple stat first - if all lines are valid files, use them
	if attemptStatAll(s) {
		return strings.Split(s, "\n")
	}

	// Backslashes are path separators on Windows, so the Unix parser's
	// escape handling would destroy C:\-style paths. Not every Windows
	// terminal quote-wraps dropped paths the way Windows Terminal does,
	// so the native parser accepts quoted and bare paths alike.
	if runtime.GOOS == "windows" {
		return windowsParsePastedFiles(s)
	}

	// Detect Windows Terminal format (quote-wrapped), e.g. WSL sessions
	// where Windows Terminal pastes quoted Windows paths.
	if os.Getenv("WT_SESSION") != "" {
		return windowsTerminalParsePastedFiles(s)
	}

	// Default to Unix format (space-separated with backslash escaping)
	return unixParsePastedFiles(s)
}

// attemptStatAll tries to stat each line as a file path.
// Returns true if ALL lines exist as regular files (not directories or symlinks).
func attemptStatAll(s string) bool {
	lines := strings.Split(s, "\n")
	if len(lines) == 0 {
		return false
	}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		info, err := validateFilePath(line)
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

// windowsParsePastedFiles parses paths pasted by any Windows terminal.
// Backslashes are path separators, never escape characters. Paths may be
// quote-wrapped (Windows Terminal style, required for paths containing
// spaces) or bare, separated by whitespace:
//
//	"C:\path\my file.png" C:\path\other.jpg
func windowsParsePastedFiles(s string) []string {
	var (
		paths    []string
		current  strings.Builder
		inQuotes = false
	)

	flush := func() {
		if current.Len() > 0 {
			paths = append(paths, current.String())
			current.Reset()
		}
	}

	// Double quotes delimit paths; they cannot occur in Windows file names.
	for i := range len(s) {
		ch := s[i]

		switch {
		case ch == '"':
			if inQuotes {
				flush()
			}
			inQuotes = !inQuotes
		case inQuotes:
			current.WriteByte(ch)
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			flush()
		default:
			current.WriteByte(ch)
		}
	}

	// An unclosed quote means malformed input, not a file list.
	if inQuotes {
		return nil
	}
	flush()

	return paths
}

// windowsTerminalParsePastedFiles parses Windows Terminal format.
// Windows Terminal wraps file paths in quotes: "C:\path\to\file.png"
func windowsTerminalParsePastedFiles(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}

	var (
		paths    []string
		current  strings.Builder
		inQuotes = false
	)

	for i := range len(s) {
		ch := s[i]

		switch {
		case ch == '"':
			if inQuotes {
				// End of quoted section
				if current.Len() > 0 {
					paths = append(paths, current.String())
					current.Reset()
				}
				inQuotes = false
			} else {
				// Start of quoted section
				inQuotes = true
			}
		case inQuotes:
			current.WriteByte(ch)
		case ch != ' ' && ch != '\n' && ch != '\r':
			// Text outside quotes is not allowed
			return nil
		}
	}

	// Add any remaining content if quotes were properly closed
	if current.Len() > 0 && !inQuotes {
		paths = append(paths, current.String())
	}

	// If quotes were not closed, return nil (malformed input)
	if inQuotes {
		return nil
	}

	return paths
}

// unixParsePastedFiles parses Unix terminal format.
// Unix terminals use space-separated paths with backslash escaping.
// Example: /path/to/file1.png /path/to/my\ file\ with\ spaces.jpg
func unixParsePastedFiles(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}

	var (
		paths   []string
		current strings.Builder
		escaped = false
	)

	for i := range len(s) {
		ch := s[i]

		switch {
		case escaped:
			// After a backslash, add the character as-is (including space)
			current.WriteByte(ch)
			escaped = false
		case ch == '\\':
			if i == len(s)-1 {
				// Trailing backslash is malformed input; strip it
				break
			}
			escaped = true
		case ch == ' ' || ch == '\n' || ch == '\r':
			// Space/newline separates paths (unless escaped)
			if current.Len() > 0 {
				paths = append(paths, current.String())
				current.Reset()
			}
		default:
			current.WriteByte(ch)
		}
	}

	// Handle trailing backslash if present
	if escaped {
		current.WriteByte('\\')
	}

	// Add the last path if any
	if current.Len() > 0 {
		paths = append(paths, current.String())
	}

	return paths
}

// IsSupportedFileType checks if a file has a supported extension.
func IsSupportedFileType(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return slices.Contains(supportedFileExtensions, ext)
}

// Finder copies file URLs, but terminals may paste only their basenames.
func looksLikeBareSupportedFilenames(s string) bool {
	lines := nonEmptyTrimmedLines(s)
	if len(lines) == 0 {
		return false
	}
	for _, line := range lines {
		if strings.ContainsAny(line, `/\`) || !IsSupportedFileType(line) {
			return false
		}
	}
	return true
}

// File-only clipboards have no text. Otherwise every basename must match.
func matchClipboardFiles(pasted string, paths []string) bool {
	lines := nonEmptyTrimmedLines(pasted)
	if len(paths) == 0 || (pasted != "" && len(lines) != len(paths)) {
		return false
	}
	for i, p := range paths {
		if !IsSupportedFileType(p) || (pasted != "" && !sameClipboardName(filepath.Base(p), lines[i])) {
			return false
		}
	}
	return true
}

func sameClipboardName(a, b string) bool {
	// AppKit can decompose accents that the terminal pastes in composed form.
	if runtime.GOOS == "darwin" {
		return norm.NFC.String(a) == norm.NFC.String(b)
	}
	return a == b
}

func nonEmptyTrimmedLines(s string) []string {
	var lines []string
	for line := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// A terminal paste must consist entirely of local URLs. Only a typed
// text/uri-list clipboard may contain comments or non-file entries.
func parseURIList(s string, typed bool) []string {
	var paths []string
	for _, line := range nonEmptyTrimmedLines(s) {
		if path, ok := parseFileURI(line); ok {
			paths = append(paths, path)
		} else if !typed {
			return nil
		}
	}
	return paths
}
