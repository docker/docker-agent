package client

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestLimitOutput(t *testing.T) {
	t.Parallel()

	const suffix = "\n\n[Output truncated: exceeded 30,000 character limit]"

	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "below limit",
			input: "hello",
			want:  "hello",
		},
		{
			name:  "exact limit",
			input: strings.Repeat("a", maxOutputSize),
			want:  strings.Repeat("a", maxOutputSize),
		},
		{
			name:  "ascii above limit",
			input: strings.Repeat("a", maxOutputSize+5),
			want:  strings.Repeat("a", maxOutputSize) + suffix,
		},
		{
			name:  "two-byte utf8 straddling limit",
			input: strings.Repeat("a", maxOutputSize-1) + "é" + "z",
			want:  strings.Repeat("a", maxOutputSize-1) + suffix,
		},
		{
			name:  "three-byte utf8 straddling limit",
			input: strings.Repeat("a", maxOutputSize-2) + "中" + "z",
			want:  strings.Repeat("a", maxOutputSize-2) + suffix,
		},
		{
			name:  "four-byte utf8 straddling limit",
			input: strings.Repeat("a", maxOutputSize-3) + "🚀" + "z",
			want:  strings.Repeat("a", maxOutputSize-3) + suffix,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := limitOutput(tc.input)
			assert.True(t, utf8.ValidString(got))
			assert.Equal(t, tc.want, got)
		})
	}
}
