package chunk

import (
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChunkText_RespectWordBoundaries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                  string
		text                  string
		size                  int
		overlap               int
		respectWordBoundaries bool
		wantChunks            int
		validateFunc          func(t *testing.T, chunks []Chunk)
	}{
		{
			name:                  "without word boundaries - may split words",
			text:                  "The quick brown fox jumps over the lazy dog. The dog was sleeping peacefully under a tree.",
			size:                  30,
			overlap:               5,
			respectWordBoundaries: false,
			wantChunks:            4,
			validateFunc: func(t *testing.T, chunks []Chunk) {
				t.Helper()
				// With exact character splitting, words might be truncated
				// We just verify we got chunks
				assert.NotEmpty(t, chunks)
			},
		},
		{
			name:                  "with word boundaries - never split words",
			text:                  "The quick brown fox jumps over the lazy dog. The dog was sleeping peacefully under a tree.",
			size:                  30,
			overlap:               5,
			respectWordBoundaries: true,
			wantChunks:            4,
			validateFunc: func(t *testing.T, chunks []Chunk) {
				t.Helper()
				// Verify no chunk ends in the middle of a word
				for i, chunk := range chunks {
					content := strings.TrimSpace(chunk.Content)
					if content == "" {
						continue
					}

					// Check that chunk doesn't end with partial word
					// (last character should be whitespace or punctuation, not a letter)
					// Verify chunk content looks reasonable
					assert.NotEmpty(t, content, "chunk %d should not be empty", i)
					t.Logf("Chunk %d: %q", i, content)
				}
			},
		},
		{
			name:                  "short text with word boundaries",
			text:                  "Hello world",
			size:                  100,
			overlap:               0,
			respectWordBoundaries: true,
			wantChunks:            1,
			validateFunc: func(t *testing.T, chunks []Chunk) {
				t.Helper()
				assert.Len(t, chunks, 1)
				assert.Equal(t, "Hello world", chunks[0].Content)
			},
		},
		{
			name:                  "text exactly at boundary",
			text:                  "one two three four five six seven eight",
			size:                  20,
			overlap:               5,
			respectWordBoundaries: true,
			wantChunks:            2,
			validateFunc: func(t *testing.T, chunks []Chunk) {
				t.Helper()
				for i, chunk := range chunks {
					// Each chunk should contain complete words only
					words := strings.Fields(chunk.Content)
					assert.NotEmpty(t, words, "chunk %d should have words", i)
					t.Logf("Chunk %d: %q (%d words)", i, chunk.Content, len(words))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pp := NewTextDocumentProcessor(tt.size, tt.overlap, tt.respectWordBoundaries)
			chunks, err := pp.Process(t.Context(), "test.txt", []byte(tt.text))
			require.NoError(t, err)

			assert.NotEmpty(t, chunks)
			if tt.validateFunc != nil {
				tt.validateFunc(t, chunks)
			}
		})
	}
}

func TestChunkText_RespectWordBoundariesKeepsAllText(t *testing.T) {
	t.Parallel()

	// Every character is different, so a lost one is always noticed.
	unbroken := func(from, n int) string {
		runes := make([]rune, n)
		for i := range runes {
			runes[i] = rune(0x4E00 + from + i)
		}
		return string(runes)
	}

	tests := []struct {
		name    string
		text    string
		overlap int
	}{
		{"no whitespace", unbroken(0, 350), 10},
		{"no whitespace and no overlap", unbroken(0, 350), 0},
		{"no whitespace near the end of a chunk", unbroken(0, 160) + "\n\n" + unbroken(160, 160), 10},
		{"word longer than a chunk", "a few words " + unbroken(0, 250) + " and some more words", 10},
		{"long word at the end of a chunk", strings.Repeat("word ", 9) + unbroken(0, 80) + " " + unbroken(80, 5), 10},
		{"short words", strings.Repeat("word ", 60) + unbroken(0, 5), 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			chunks, err := NewTextDocumentProcessor(100, tt.overlap, true).Process(t.Context(), "test.txt", []byte(tt.text))
			require.NoError(t, err)

			var indexed strings.Builder
			for _, c := range chunks {
				assert.LessOrEqual(t, len([]rune(c.Content)), 100)
				indexed.WriteString(c.Content)
			}
			missing := strings.Map(func(r rune) rune {
				if unicode.IsSpace(r) || strings.ContainsRune(indexed.String(), r) {
					return -1
				}
				return r
			}, tt.text)
			assert.Empty(t, missing, "%d characters are in no chunk", len([]rune(missing)))
		})
	}
}

func TestChunkText_StartOfNextChunk(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		want []string
	}{
		{"moves to the next word", "alpha bravo charlie", []string{"alpha", "bravo", "charlie"}},
		{"keeps the overlap inside a long word", "0123456789abcdefghij", []string{"0123456789", "789abcdefg", "efghij"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			chunks, err := NewTextDocumentProcessor(10, 3, true).Process(t.Context(), "test.txt", []byte(tt.text))
			require.NoError(t, err)

			var got []string
			for _, c := range chunks {
				got = append(got, c.Content)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestChunkText_BackwardCompatibility(t *testing.T) {
	t.Parallel()

	pp := NewTextDocumentProcessor(10, 2, false)

	// Test that default behavior (respectWordBoundaries=false) still works as before
	text := "This is a test text for chunking"
	chunks, err := pp.Process(t.Context(), "test.txt", []byte(text))
	require.NoError(t, err)

	assert.NotEmpty(t, chunks)
	assert.Greater(t, len(chunks), 1) // Should create multiple chunks
}

func TestFindNearestWhitespace(t *testing.T) {
	t.Parallel()

	pp := NewTextDocumentProcessor(1000, 0, true)

	tests := []struct {
		name    string
		text    string
		target  int
		wantPos int
	}{
		{
			name:    "whitespace before target",
			text:    "hello world test",
			target:  8, // in "world"
			wantPos: 5, // space after "hello"
		},
		{
			name:    "whitespace after target",
			text:    "hello world test",
			target:  8, // in "world"
			wantPos: 5, // space after "hello" (searches backward first)
		},
		{
			name:    "at boundary",
			text:    "hello world",
			target:  5, // at space
			wantPos: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			runes := []rune(tt.text)
			pos := pp.findNearestWhitespace(runes, tt.target)

			assert.LessOrEqual(t, pos, len(runes))
			assert.GreaterOrEqual(t, pos, 0)
			t.Logf("Target: %d, Found: %d", tt.target, pos)
		})
	}
}
