package ansiline

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// PlainFrame strips ANSI escapes and trailing horizontal padding from each line.
func PlainFrame(content string) string {
	lines := strings.Split(ansi.Strip(content), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.Join(lines, "\n")
}
