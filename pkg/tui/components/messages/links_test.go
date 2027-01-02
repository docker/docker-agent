package messages

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func TestMessages_WorkingDirAndShowLinkURLsToggle(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))

	m := NewScrollableView(
		animation.NewRuntime(),
		80,
		10,
		&service.SessionState{},
		WithWorkingDir(dir),
	).(*model)
	t.Cleanup(m.ar.Stop)

	m.AppendToLastMessage("root", "See [main](main.go:10) and [docs](https://example.com)")

	before := m.View()
	assert.Contains(t, before, "\x1b]8;;file://")
	assert.Contains(t, before, "\x1b]8;;https://example.com\x07")
	assert.NotContains(t, ansi.Strip(before), "(https://example.com)")

	m.SetShowLinkURLs(true)
	after := m.View()
	stripped := ansi.Strip(after)
	assert.Contains(t, stripped, "main (main.go:10)")
	assert.Contains(t, stripped, "docs (https://example.com)")

	m.SetShowLinkURLs(false)
	reverted := ansi.Strip(m.View())
	assert.NotContains(t, reverted, "(main.go:10)")
	assert.NotContains(t, reverted, "(https://example.com)")
}

func TestMessages_ShowLinkURLsWrappedClickTarget(t *testing.T) {
	t.Parallel()

	const fullURL = "https://example.com/very/long/path/that/wraps/across/rows"

	m := NewScrollableView(
		animation.NewRuntime(),
		36,
		10,
		&service.SessionState{},
		WithShowLinkURLs(true),
	).(*model)
	t.Cleanup(m.ar.Stop)

	m.AppendToLastMessage("root", "[Docs]("+fullURL+")")
	view := m.View()
	lines := strings.Split(view, "\n")

	var matchedRows []int
	for idx, line := range lines {
		plain := ansi.Strip(line)
		col := -1
		switch {
		case strings.Contains(plain, "https://"):
			col = strings.Index(plain, "https://")
		case strings.Contains(plain, "across/rows"):
			col = strings.Index(plain, "across/rows")
		}
		if col < 0 {
			continue
		}
		matchedRows = append(matchedRows, idx)
		assert.Equal(t, fullURL, urlAtPosition(line, col), "clicking wrapped URL row %d must resolve to full URL", idx)
	}
	require.GreaterOrEqual(t, len(matchedRows), 2, "expected displayed URL to wrap across at least two rows:\n%s", ansi.Strip(view))
}
