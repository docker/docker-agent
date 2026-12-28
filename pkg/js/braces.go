package js

import "strings"

// ExpressionText returns the body of each ${...} expression in text, one per
// line. Past an expression the scanner may delimit unlike the engine (regex
// literal, comment, template literal, escape) or cannot close, it returns
// the rest of text, so the result holds all the engine may evaluate.
func ExpressionText(text string) string {
	var b strings.Builder
	for i := 0; ; {
		idx := strings.Index(text[i:], "${")
		if idx < 0 {
			return b.String()
		}
		start := i + idx + 2
		end := findClosingBrace(text, start)
		if end < 0 || unsureEnd(text[start:end]) {
			b.WriteString(text[start:])
			return b.String()
		}
		b.WriteString(text[start:end])
		b.WriteByte('\n')
		i = end + 1
	}
}

func unsureEnd(expr string) bool {
	return strings.ContainsAny(expr, "/`\\") || strings.Contains(expr, "<!--") || strings.Contains(expr, "-->")
}

// findClosingBrace returns the index of the closing '}' for a ${...} expression
// starting at pos (which points to the first character after "${").
// It handles nested braces, template literals, and quoted strings.
// Returns -1 if no matching brace is found.
func findClosingBrace(text string, pos int) int {
	depth := 1
	var quote byte
	for i := pos; i < len(text) && depth > 0; i++ {
		ch := text[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(text) {
				i++ // skip escaped char
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}
