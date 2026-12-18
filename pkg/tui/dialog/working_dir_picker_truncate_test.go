package dialog

import (
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
)

func TestTruncatePathKeepsValidUTF8(t *testing.T) {
	t.Parallel()

	path := "/home/user/项目/文档与资料/长期保存的归档目录"
	cases := []struct {
		maxWidth int
		want     string
	}{
		{10, "…归档目录"},
		{13, "…存的归档目录"},
		{16, "…保存的归档目录"},
		{19, "…长期保存的归档目录"},
		{20, "…/长期保存的归档目录"},
		{22, "…料/长期保存的归档目录"},
		{25, "…资料/长期保存的归档目录"},
		{28, "…档与资料/长期保存的归档目录"},
	}
	for _, tc := range cases {
		got := truncatePath(path, tc.maxWidth)
		assert.True(t, utf8.ValidString(got),
			"maxWidth %d: truncated path must stay valid UTF-8", tc.maxWidth)
		assert.Equal(t, tc.want, got, "maxWidth %d", tc.maxWidth)
	}
}

func TestTruncatePathMeasuresDisplayWidth(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/srv/équipe/données", truncatePath("/srv/équipe/données", 19))
	assert.Equal(t, "…ojects/docker-agent", truncatePath("/home/user/projects/docker-agent", 20))
}

func TestTruncatePathKeepsOneLine(t *testing.T) {
	t.Parallel()

	for _, separator := range []string{"\n", "\r"} {
		path := "/home/user/" + separator + "abcdefghijklmnopqrstuvwxyzAB"
		assert.Equal(t, "…bcdefghijklmnopqrstuvwxyzAB", truncatePath(path, 28))
	}
}

func TestTruncatePathFitsAfterTabExpansion(t *testing.T) {
	t.Parallel()

	tail := strings.Repeat("a", 27)
	got := truncatePath("/\t"+tail, 28)

	assert.LessOrEqual(t, lipgloss.Width(lipgloss.NewStyle().Render(got)), 28)
	assert.True(t, strings.HasSuffix(got, tail))
}
