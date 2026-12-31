package markdown

import (
	"strings"
	"unicode"
)

type listItem struct {
	content string
	ordered bool
	task    bool
	checked bool
}

// parseListItem attempts to parse a list item from a trimmed line.
// Returns the parsed item and true if successful, or zero value and false otherwise.
func parseListItem(line string) (listItem, bool) {
	if len(line) < 2 {
		return listItem{}, false
	}

	// Check unordered list (-, *, +)
	if (line[0] == '-' || line[0] == '*' || line[0] == '+') && line[1] == ' ' {
		content := line[2:]
		item := listItem{content: content}
		if strings.HasPrefix(content, "[ ] ") {
			item.task = true
			item.content = content[4:]
		} else if strings.HasPrefix(content, "[x] ") || strings.HasPrefix(content, "[X] ") {
			item.task = true
			item.checked = true
			item.content = content[4:]
		}
		return item, true
	}

	// Check ordered list (1., 2., etc.)
	dotIdx := strings.Index(line, ".")
	if dotIdx > 0 && dotIdx < 10 && len(line) > dotIdx+1 && line[dotIdx+1] == ' ' {
		for i := range dotIdx {
			if !unicode.IsDigit(rune(line[i])) {
				return listItem{}, false
			}
		}
		return listItem{content: line[dotIdx+2:], ordered: true}, true
	}

	return listItem{}, false
}

// listSourceWidth counts the source columns through the marker's whitespace.
// The caller has already recognized the line as a list item.
func listSourceWidth(line string) int {
	trimmed := strings.TrimLeft(line, " \t")
	markerEnd := 1
	if trimmed[0] != '-' && trimmed[0] != '*' && trimmed[0] != '+' {
		markerEnd = strings.IndexByte(trimmed, '.') + 1
	}
	afterMarker := trimmed[markerEnd:]
	whitespace := len(afterMarker) - len(strings.TrimLeft(afterMarker, " \t"))
	return indentationWidth(line[:len(line)-len(trimmed)+markerEnd+whitespace])
}

// isListStart checks if a line starts a list item
func isListStart(line string) bool {
	_, ok := parseListItem(line)
	return ok
}

func indentationWidth(indent string) int {
	column := 0
	for _, ch := range indent {
		if ch == '\t' {
			column += 4 - column%4
		} else {
			column++
		}
	}
	return column
}

// A tab crossing the indentation boundary leaves spaces in the code.
func removeIndentation(line string, width int) string {
	if width <= 0 {
		return line
	}
	column := 0
	for i := 0; i < len(line) && column < width; i++ {
		switch line[i] {
		case ' ':
			column++
		case '\t':
			column += 4 - column%4
		default:
			return line[i:]
		}
		if column >= width {
			return strings.Repeat(" ", column-width) + line[i+1:]
		}
	}
	return ""
}
