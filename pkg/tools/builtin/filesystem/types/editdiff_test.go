package types

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aymanbagabas/go-udiff"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEditFileMeta(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, before, after string
		added, removed      int
	}{
		{"middle deletion", "a\nb\nc\n", "a\nc\n", 0, 1},
		{"whole deletion", "a\nb\n", "", 0, 2},
		{"insertion", "a\nc\n", "a\nb\nc\n", 1, 0},
		{"replacement", "a\nb\nc\n", "a\nx\nc\n", 1, 1},
		{"no trailing newline", "a\nb", "a\n", 0, 1},
		{"unicode and CRLF", "α\r\nβ\r\nγ\r\n", "α\r\nγ\r\n", 0, 1},
		{"no op", "a\n", "a\n", 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			meta, err := NewEditFileMeta("file.txt", tt.before, tt.after)
			require.NoError(t, err)
			var before, after strings.Builder
			added, removed := 0, 0
			for _, hunk := range meta.Hunks {
				for _, line := range hunk.Lines {
					switch line.Kind {
					case udiff.Equal:
						before.WriteString(line.Content)
						after.WriteString(line.Content)
					case udiff.Delete:
						before.WriteString(line.Content)
						removed++
					case udiff.Insert:
						after.WriteString(line.Content)
						added++
					}
				}
			}
			if tt.before != tt.after {
				assert.Equal(t, tt.before, before.String())
				assert.Equal(t, tt.after, after.String())
			}
			assert.Equal(t, tt.added, added)
			assert.Equal(t, tt.removed, removed)
			encoded, err := json.Marshal(meta)
			require.NoError(t, err)
			var value any
			require.NoError(t, json.Unmarshal(encoded, &value))
			decoded, ok := DecodeEditFileMeta(value)
			require.True(t, ok)
			assert.Equal(t, meta, decoded)
		})
	}
}

func TestApplyEdits(t *testing.T) {
	t.Parallel()
	after, err := ApplyEdits("first\nsecond\nthird\n", []Edit{
		{OldText: "second\n", NewText: "intermediate\n"},
		{OldText: "intermediate\n"},
	})
	require.NoError(t, err)
	assert.Equal(t, "first\nthird\n", after)
	after, err = ApplyEdits("same\nsame\n", []Edit{{OldText: "same\nsame\n", NewText: "same\n"}})
	require.NoError(t, err)
	assert.Equal(t, "same\n", after)
	_, err = ApplyEdits("same\nsame\n", []Edit{{OldText: "same\n"}})
	require.EqualError(t, err, "Edit 1 failed: old text matches more than once; include more surrounding context so it matches exactly once")
	_, err = ApplyEdits("header\nsame\nsame\nfooter\n", []Edit{{OldText: "\nsame\n", NewText: "\nother\n"}})
	require.EqualError(t, err, "Edit 1 failed: old text matches more than once; include more surrounding context so it matches exactly once")
	_, err = ApplyEdits("original", []Edit{{NewText: "injected"}})
	require.EqualError(t, err, "Edit 1 failed: oldText must not be empty")
	_, err = ApplyEdits("original", []Edit{{OldText: "original", NewText: "updated"}, {OldText: "absent"}})
	require.EqualError(t, err, "Edit 2 failed: old text not found")
}

func TestDecodeEditFileMetaRejectsMissingMetadata(t *testing.T) {
	t.Parallel()
	for _, value := range []any{nil, map[string]any{}, "invalid", make(chan int)} {
		_, ok := DecodeEditFileMeta(value)
		assert.False(t, ok)
	}
}

func TestCountMatchesUpTo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		s, substr string
		limit     int
		want      int
	}{
		{"abc", "x", 2, 0},
		{"abc", "b", 2, 1},
		{"a\nsame\nsame\nb", "\nsame\n", 2, 2},
		{"aaaa", "aa", 2, 2},
		{"aaaa", "aa", 10, 3},
		{"aaaa", "a", 1, 1},
	} {
		assert.Equal(t, tc.want, CountMatchesUpTo(tc.s, tc.substr, tc.limit), "%q in %q, limit %d", tc.substr, tc.s, tc.limit)
	}
}

// denselyOverlapping returns a file of repeated short lines and an oldText
// taken from it, so oldText matches at every line start.
func denselyOverlapping() (string, string) {
	content := strings.Repeat("abc\n", 4<<20) // 16 MiB
	return content, content[:32<<10]          // 32 KiB
}

// TestApplyEditsDenselyOverlappingIsRejectedQuickly guards the early stop: the
// ambiguous edit must be rejected after two matches, not after millions of
// overlapping comparisons.
func TestApplyEditsDenselyOverlappingIsRejectedQuickly(t *testing.T) {
	t.Parallel()
	content, oldText := denselyOverlapping()
	start := time.Now()
	_, err := ApplyEdits(content, []Edit{{OldText: oldText, NewText: "x"}})
	require.EqualError(t, err, "Edit 1 failed: old text matches more than once; include more surrounding context so it matches exactly once")
	assert.Less(t, time.Since(start), 5*time.Second)
}

func BenchmarkApplyEditsDenselyOverlapping(b *testing.B) {
	content, oldText := denselyOverlapping()
	edits := []Edit{{OldText: oldText, NewText: "x"}}
	b.ResetTimer()
	for b.Loop() {
		if _, err := ApplyEdits(content, edits); err == nil {
			b.Fatal("expected an ambiguous-match error")
		}
	}
}
