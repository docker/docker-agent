package types

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aymanbagabas/go-udiff"
)

// MaxEditFileMetaBytes leaves room for the event envelope and textual output in SSE frames.
const MaxEditFileMetaBytes = 256 * 1024

// EditFileMeta records the file change at execution time, independently of later edits.
type EditFileMeta struct {
	Path      string        `json:"path"`
	Hunks     []*udiff.Hunk `json:"hunks"`
	Added     int           `json:"added"`
	Removed   int           `json:"removed"`
	Truncated bool          `json:"truncated,omitempty"`
}

// ApplyEdits applies edits in order, just as edit_file does when writing a file.
func ApplyEdits(content string, edits []Edit) (string, error) {
	for i, edit := range edits {
		if edit.OldText == "" {
			return "", fmt.Errorf("Edit %d failed: oldText must not be empty", i+1)
		}
		oldText, newText := edit.OldText, edit.NewText
		n := CountMatchesUpTo(content, oldText, 2)
		if n == 0 {
			// Models usually send LF-only text even when the file uses CRLF
			// (e.g. a Windows checkout with core.autocrlf). Retry with the
			// file's line endings so the edit applies and CRLF is preserved.
			if crlfOld, crlfNew, ok := toCRLF(content, oldText, newText); ok {
				n = CountMatchesUpTo(content, crlfOld, 2)
				oldText, newText = crlfOld, crlfNew
			}
		}
		switch {
		case n == 0:
			return "", fmt.Errorf("Edit %d failed: old text not found", i+1)
		case n > 1:
			// Replace would silently pick the first match, which may not be the one the model meant.
			return "", fmt.Errorf("Edit %d failed: old text matches more than once; include more surrounding context so it matches exactly once", i+1)
		}
		content = strings.Replace(content, oldText, newText, 1)
	}
	return content, nil
}

// CountMatchesUpTo counts the start offsets at which substr occurs in s,
// including overlapping ones, and stops once it reaches limit. strings.Count
// skips overlaps, so "\nsame\n" would count once in "a\nsame\nsame\nb" even
// though it matches at two places. Callers only need to tell zero, one and
// "more than one" apart, so stopping early keeps a rejected edit cheap on
// large files full of repeated text.
// substr must not be empty; callers reject an empty oldText first.
func CountMatchesUpTo(s, substr string, limit int) int {
	n := 0
	for n < limit {
		i := strings.Index(s, substr)
		if i < 0 {
			break
		}
		n++
		s = s[i+1:]
	}
	return n
}

// toCRLF converts LF-only oldText and newText to CRLF when the file uses
// CRLF line endings. It reports false when the conversion doesn't apply:
// the file has no CRLF, or oldText has no newline or already contains CR.
func toCRLF(content, oldText, newText string) (string, string, bool) {
	if !strings.Contains(content, "\r\n") || !strings.Contains(oldText, "\n") || strings.Contains(oldText, "\r") {
		return "", "", false
	}
	lfToCRLF := func(s string) string {
		return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
	}
	return lfToCRLF(oldText), lfToCRLF(newText), true
}

func NewEditFileMeta(path, before, after string) (EditFileMeta, error) {
	edits := udiff.Lines(before, after)
	diff, err := udiff.ToUnifiedDiff(path, path, before, edits, 3)
	if err != nil {
		return EditFileMeta{}, fmt.Errorf("computing edit diff: %w", err)
	}
	meta := EditFileMeta{Path: path, Hunks: diff.Hunks}
	for _, hunk := range diff.Hunks {
		for _, line := range hunk.Lines {
			switch line.Kind {
			case udiff.Insert:
				meta.Added++
			case udiff.Delete:
				meta.Removed++
			}
		}
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return EditFileMeta{}, fmt.Errorf("encoding edit diff: %w", err)
	}
	if len(encoded) <= MaxEditFileMetaBytes {
		return meta, nil
	}

	// Remove context first so a huge unchanged line cannot crowd out a small edit.
	meta.Truncated = true
	diff, err = udiff.ToUnifiedDiff(path, path, before, edits, 0)
	if err != nil {
		return EditFileMeta{}, fmt.Errorf("computing compact edit diff: %w", err)
	}
	meta.Hunks = nil
	encoded, err = json.Marshal(meta)
	if err != nil || len(encoded) > MaxEditFileMetaBytes {
		return EditFileMeta{}, errors.New("edit diff header exceeds metadata limit")
	}
	budget := MaxEditFileMetaBytes - len(encoded) - 2
	for _, hunk := range diff.Hunks {
		encoded, err := json.Marshal(hunk)
		if err != nil {
			return EditFileMeta{}, fmt.Errorf("encoding edit hunk: %w", err)
		}
		if len(encoded)+1 > budget {
			continue
		}
		meta.Hunks = append(meta.Hunks, hunk)
		budget -= len(encoded) + 1
	}
	return meta, nil
}

// DecodeEditFileMeta accepts both in-process metadata and JSON-decoded session/API results.
func DecodeEditFileMeta(value any) (EditFileMeta, bool) {
	if meta, ok := value.(EditFileMeta); ok {
		return meta, true
	}
	if value == nil {
		return EditFileMeta{}, false
	}
	data, err := json.Marshal(value)
	if err != nil {
		return EditFileMeta{}, false
	}
	var meta EditFileMeta
	if json.Unmarshal(data, &meta) != nil || meta.Path == "" {
		return EditFileMeta{}, false
	}
	return meta, true
}
