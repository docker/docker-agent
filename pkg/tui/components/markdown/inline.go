package markdown

import (
	"strings"
	"unicode"

	xansi "github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/components/latex"
)

// writeHyperlinkStart writes the OSC 8 opening sequence for a clickable hyperlink.
// Styling embedded in the displayed URL is not part of the target.
func writeHyperlinkStart(b *strings.Builder, url string) {
	b.WriteString(xansi.SetHyperlink(stripEscapes(url, false)))
}

// writeHyperlinkEnd writes the OSC 8 closing sequence to end a hyperlink.
func writeHyperlinkEnd(b *strings.Builder) {
	b.WriteString(xansi.ResetHyperlink())
}

// findURLEnd returns the length of a URL starting at the given position.
// It stops at whitespace, or certain trailing punctuation that is unlikely
// part of the URL (e.g., trailing period, comma, parenthesis if unmatched).
// Embedded escape sequences are part of the displayed URL.
func findURLEnd(s string) int {
	i := 0
	parenDepth := 0
	for i < len(s) {
		c := s[i]
		if c == '\x1b' {
			i, _ = scanAnsiSequence(s, i)
			continue
		}
		if c <= ' ' {
			break
		}
		if c == '(' {
			parenDepth++
		} else if c == ')' {
			if parenDepth > 0 {
				parenDepth--
			} else {
				break
			}
		}
		i++
	}
	for i > 0 {
		// Trailing styling must not shield punctuation from trimming.
		v := trimTrailingSGR(s[:i])
		if v == "" || !strings.ContainsRune(".,;:!?", rune(v[len(v)-1])) {
			break
		}
		i = len(v) - 1
	}
	return i
}

func findClosingBracket(text string) int {
	depth := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\x1b':
			end, _ := scanAnsiSequence(text, i)
			i = end - 1
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// findClosingParen finds the ')' that closes a Markdown link destination,
// tracking balanced nested parentheses (e.g. ./report(2026).md:42) and
// skipping backslash escapes and ANSI sequences.
func findClosingParen(text string) int {
	depth := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\x1b':
			end, _ := scanAnsiSequence(text, i)
			i = end - 1
		case '\\':
			if i+1 < len(text) {
				i++
			}
		case '\n', '\r':
			return -1
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

// indexOutsideEscapes finds the first byte of chars outside ANSI escape
// sequences.
func indexOutsideEscapes(text, chars string) int {
	if strings.IndexByte(text, '\x1b') < 0 {
		return strings.IndexAny(text, chars)
	}
	for i := 0; i < len(text); {
		if text[i] == '\x1b' {
			i, _ = scanAnsiSequence(text, i)
			continue
		}
		if strings.IndexByte(chars, text[i]) >= 0 {
			return i
		}
		i++
	}
	return -1
}

// endsWithWord reports whether the last visible byte of s is a word byte.
func endsWithWord(s string) bool {
	s = trimTrailingSGR(s)
	return s != "" && isWord(s[len(s)-1])
}

// startsWithWord reports whether the first visible byte of s is a word byte.
func startsWithWord(s string) bool {
	i := 0
	for i < len(s) && s[i] == '\x1b' {
		i, _ = scanAnsiSequence(s, i)
	}
	return i < len(s) && isWord(s[i])
}

func isWord(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// inlineMarkdownChars contains all characters that trigger inline markdown processing.
const inlineMarkdownChars = "\\`*_~[$"

// urlStopMarkdownChars is the subset of inline markdown markers that should
// terminate auto-linked URL detection. Excludes _ and \\ because they appear
// frequently in valid URLs (e.g. https://example.com/Thing_(foo)).
const urlStopMarkdownChars = "`*~["

// findFirstURL returns the index of the first "https://" or "http://" in s, or -1.
//
// Fast path: bail out with a single IndexByte scan when 'h' isn't present at
// all. Both URL prefixes start with 'h', so the absence of 'h' guarantees no
// URL — and IndexByte is much cheaper than a substring search on prose that
// dominates real input (status lines, prompts, code without URLs, etc.).
func findFirstURL(s string) int {
	if strings.IndexByte(s, 'h') < 0 {
		return -1
	}
	if idx := strings.Index(s, "https://"); idx != -1 {
		if httpIdx := strings.Index(s, "http://"); httpIdx != -1 && httpIdx < idx {
			return httpIdx
		}
		return idx
	}
	if idx := strings.Index(s, "http://"); idx != -1 {
		return idx
	}
	return -1
}

// hasInlineMarkdown checks if text contains any markdown formatting characters.
// This allows a fast path to skip processing plain text.
// Uses strings.ContainsAny which is highly optimized in the Go standard library.
func hasInlineMarkdown(text string) bool {
	return strings.ContainsAny(text, inlineMarkdownChars)
}

func isInlineMarker(b byte) bool {
	switch b {
	case '\\', '`', '*', '_', '~', '[', '$':
		return true
	}
	return false
}

func renderInlineLatex(source string) (string, int, bool) {
	var opening, closing string
	switch {
	case strings.HasPrefix(source, `\(`):
		opening, closing = `\(`, `\)`
	case strings.HasPrefix(source, `\[`):
		opening, closing = `\[`, `\]`
	case strings.HasPrefix(source, "$$"):
		opening, closing = "$$", "$$"
	case strings.HasPrefix(source, "$") && (len(source) == 1 || !unicode.IsSpace(rune(source[1]))):
		opening, closing = "$", "$"
	default:
		return "", 0, false
	}

	end := findUnescapedDelimiter(source, closing, len(opening))
	if end < 0 {
		pending := source[len(opening):]
		if looksLikePendingMath(pending) && !containsMarkdownFormatting(pending) {
			return source, len(source), true
		}
		return "", 0, false
	}
	inner := source[len(opening):end]
	if inner == "" || strings.ContainsRune(inner, '\n') {
		return "", 0, false
	}
	if opening == "$" {
		after := source[end+1:]
		if unicode.IsSpace(rune(inner[len(inner)-1])) || (after != "" && after[0] >= '0' && after[0] <= '9') || strings.ContainsRune(inner, '`') {
			return "", 0, false
		}
		if shellVariableMath(inner, after) {
			return "", 0, false
		}
	}

	rawLength := end + len(closing)
	rendered, ok := latex.Render(inner, false)
	if !ok {
		return source[:rawLength], rawLength, true
	}
	return rendered, rawLength, true
}

func findUnescapedDelimiter(source, delimiter string, start int) int {
	for offset := start; offset <= len(source)-len(delimiter); {
		relative := strings.Index(source[offset:], delimiter)
		if relative < 0 {
			return -1
		}
		index := offset + relative
		backslashes := 0
		for i := index - 1; i >= 0 && source[i] == '\\'; i-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return index
		}
		offset = index + len(delimiter)
	}
	return -1
}

func containsMarkdownFormatting(source string) bool {
	return strings.Contains(source, "**") || strings.Contains(source, "__") ||
		strings.Contains(source, "~~") || strings.ContainsRune(source, '`')
}

func looksLikePendingMath(source string) bool {
	return strings.ContainsAny(source, "_^=+*/<>()[|±≤≥≠≈∈→⇒∞∫∑√-") || strings.ContainsRune(source, '\\')
}

func shellVariableMath(inner, after string) bool {
	if inner == "" || (inner[0] < 'A' || inner[0] > 'Z') && inner[0] != '_' {
		return false
	}
	for _, r := range inner {
		if !unicode.IsUpper(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return after != "" && (unicode.IsLetter(rune(after[0])) || after[0] == '_')
}
