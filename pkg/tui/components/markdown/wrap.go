package markdown

import (
	"strings"
	"unicode/utf8"

	runewidth "github.com/mattn/go-runewidth"
)

// longestWordWidth returns the visual width of the longest word in text.
// Words are separated by whitespace. Used to determine minimum column width.
func longestWordWidth(s string) int {
	maxWidth := 0
	wordStart := -1

	for i, r := range s {
		if r == ' ' || r == '\t' || r == '\n' {
			if wordStart >= 0 {
				w := textWidth(s[wordStart:i])
				if w > maxWidth {
					maxWidth = w
				}
				wordStart = -1
			}
		} else if wordStart < 0 {
			wordStart = i
		}
	}
	// Handle last word
	if wordStart >= 0 {
		w := textWidth(s[wordStart:])
		if w > maxWidth {
			maxWidth = w
		}
	}
	return maxWidth
}

// textWidth calculates the visual width of plain text (no ANSI codes).
// Optimized for ASCII-only strings which are common.
func textWidth(s string) int {
	if strings.IndexByte(s, '\x1b') >= 0 {
		return ansiStringWidth(s)
	}
	// Fast path for ASCII-only strings
	isASCII := true
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			isASCII = false
			break
		}
	}
	if isASCII {
		return len(s)
	}
	// Slow path for unicode
	width := 0
	for _, r := range s {
		width += runewidth.RuneWidth(r)
	}
	return width
}

// spacesBuffer is a pre-allocated buffer of spaces for padding needs.
// Slicing this is much faster than strings.Repeat for small amounts.
const spacesBuffer = "                                                                                                                                "

// spaces returns a string of n spaces, using the pre-allocated buffer when possible.
func spaces(n int) string {
	if n <= 0 {
		return ""
	}
	if n <= len(spacesBuffer) {
		return spacesBuffer[:n]
	}
	return strings.Repeat(" ", n)
}

// writeSpaces writes n spaces to the builder without allocations.
func writeSpaces(b *strings.Builder, n int) {
	if n <= 0 {
		return
	}
	if n <= len(spacesBuffer) {
		b.WriteString(spacesBuffer[:n])
		return
	}
	for n > 0 {
		chunk := min(n, len(spacesBuffer))
		b.WriteString(spacesBuffer[:chunk])
		n -= chunk
	}
}

// expandTabs replaces tabs with spaces based on current position
func expandTabs(s string, currentWidth int) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var result strings.Builder
	width := currentWidth
	for i := 0; i < len(s); {
		switch s[i] {
		case '\x1b':
			end, _ := scanAnsiSequence(s, i)
			result.WriteString(s[i:end])
			i = end
		case '\t':
			n := 4 - (width % 4)
			result.WriteString(spaces(n))
			width += n
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			result.WriteString(s[i : i+size])
			width += runewidth.RuneWidth(r)
			i += size
		}
	}
	return result.String()
}

// ansiStringWidth calculates display width while skipping ANSI escape sequences.
func ansiStringWidth(s string) int {
	width := 0
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			end, _ := scanAnsiSequence(s, i)
			i = end
			continue
		}
		if s[i] < utf8.RuneSelf {
			start := i
			for i < len(s) && s[i] < utf8.RuneSelf && s[i] != '\x1b' {
				i++
			}
			width += i - start
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		width += runewidth.RuneWidth(r)
		i += size
	}
	return width
}

// scanAnsiSequence parses an ANSI escape sequence that starts at s[i] (which
// must be '\x1b'). It returns the byte index just past the end of the sequence
// and a kind byte:
//
//	'[' — a CSI sequence (\x1b[…<final byte in 0x40..0x7E>).
//	']' — an OSC sequence (\x1b]…<BEL or ESC\>).
//	0   — a bare \x1b not recognised as either; end = i+1.
//
// On malformed input (no terminator) the function advances to the end of s
// rather than looping or panicking.
func scanAnsiSequence(s string, i int) (end int, kind byte) {
	n := len(s)
	if i+1 >= n {
		return i + 1, 0
	}
	switch s[i+1] {
	case '[':
		end = i + 2
		for end < n && (s[end] < '@' || s[end] > '~') {
			end++
		}
		if end < n {
			end++
		}
		return end, '['
	case ']':
		end = i + 2
		for end < n {
			if s[end] == 0x07 {
				return end + 1, ']'
			}
			if s[end] == 0x1b && end+1 < n && s[end+1] == '\\' {
				return end + 2, ']'
			}
			end++
		}
		return end, ']'
	}
	return i + 1, 0
}

// classifyOSC8 inspects a complete OSC sequence and reports whether it is an
// OSC 8 hyperlink open (with a non-empty URI) or close (empty URI). Any other
// OSC sequence returns (false, false).
func classifyOSC8(seq string) (isOpen, isClose bool) {
	// Minimum well-formed OSC 8: "\x1b]8;;\x07" (close, 6 bytes).
	if len(seq) < 6 || seq[0] != 0x1b || seq[1] != ']' || seq[2] != '8' || seq[3] != ';' {
		return false, false
	}
	// Locate the ';' separating params from the URI (after the leading "8;").
	semi := strings.IndexByte(seq[4:], ';')
	if semi < 0 {
		return false, false
	}
	uriStart := 4 + semi + 1
	var termLen int
	switch {
	case strings.HasSuffix(seq, "\x07"):
		termLen = 1
	case strings.HasSuffix(seq, "\x1b\\"):
		termLen = 2
	default:
		return false, false
	}
	if uriStart+termLen > len(seq) {
		return false, false
	}
	if len(seq)-uriStart-termLen == 0 {
		return false, true
	}
	return true, false
}

// osc8Close is the canonical OSC 8 close sequence (empty URI, BEL terminated).
const osc8Close = "\x1b]8;;\x07"

// finalizeOutput rewrites the rendered markdown to make it terminal-ready:
//
//   - OSC 8 hyperlinks that crossed a line break are closed before each '\n'
//     and re-opened on the next line so every line is independently clickable.
//   - Each line is padded with trailing spaces up to width so background fills
//     reach the right edge.
//
// Both transformations are streamed in a single pass over the input — width is
// tracked as we copy bytes and ANSI escape sequences (CSI and OSC) are
// recognised so they are not counted toward visible width.
func finalizeOutput(s string, width int) string {
	if s == "" {
		return s
	}
	needPad := width > 0
	needLink := strings.Contains(s, "\x1b]8;")
	if !needPad && !needLink {
		return s
	}

	var buf strings.Builder
	buf.Grow(len(s) + 64)

	var activeOpen string // most recent OSC 8 open sequence; "" when not inside a link
	lineWidth := 0

	flushNewline := func() {
		if activeOpen != "" {
			buf.WriteString(osc8Close)
		}
		if needPad && lineWidth < width {
			writeSpaces(&buf, width-lineWidth)
		}
		buf.WriteByte('\n')
		if activeOpen != "" {
			buf.WriteString(activeOpen)
		}
		lineWidth = 0
	}

	n := len(s)
	for i := 0; i < n; {
		c := s[i]

		if c == '\n' {
			flushNewline()
			i++
			continue
		}

		if c == '\x1b' {
			end, kind := scanAnsiSequence(s, i)
			if kind == 0 {
				// Lone ESC byte: copy through without advancing line width.
				buf.WriteByte(c)
				i = end
				continue
			}
			seq := s[i:end]
			buf.WriteString(seq)
			if kind == ']' {
				if isOpen, isClose := classifyOSC8(seq); isOpen {
					activeOpen = seq
				} else if isClose {
					activeOpen = ""
				}
			}
			i = end
			continue
		}

		// ASCII fast path: copy a run of plain bytes and count their width.
		if c < utf8.RuneSelf {
			start := i
			for i < n {
				b := s[i]
				if b == '\x1b' || b == '\n' || b >= utf8.RuneSelf {
					break
				}
				i++
			}
			buf.WriteString(s[start:i])
			lineWidth += i - start
			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		buf.WriteString(s[i : i+size])
		lineWidth += runewidth.RuneWidth(r)
		i += size
	}

	// Trailing line (no terminating newline): pad to width if needed.
	if needPad && lineWidth < width {
		writeSpaces(&buf, width-lineWidth)
	}

	return buf.String()
}

// wrapText wraps text to the given width, respecting ANSI escape sequences.
// It tracks active CSI styles and re-applies them on continuation lines so a
// styled segment that crosses a wrap is rendered correctly on both lines.
func wrapText(text string, width int) string {
	if width <= 0 || text == "" {
		return text
	}

	// Fast path: if the text fits in one line, return as-is.
	if ansiStringWidth(text) <= width {
		return text
	}

	// Fast path: no spaces — just break the long word.
	if !strings.ContainsAny(text, " \t") {
		broken := breakWord(text, width)
		if len(broken) == 1 {
			return broken[0]
		}
		var out strings.Builder
		var style sgrState
		for j, part := range broken {
			if j > 0 {
				style.writeLineBreak(&out)
			}
			out.WriteString(part)
			style.applyCodes(part)
		}
		return out.String()
	}

	var out strings.Builder
	out.Grow(len(text) + len(text)/40)

	var style sgrState
	lineWidth := 0

	n := len(text)
	i := 0
	for i < n {
		// Skip any whitespace between words.
		for i < n && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}

		// Collect the next word — plain bytes plus any embedded ANSI sequences.
		wordStart := i
		wordWidth := 0
		styleOnly := true
		for i < n && text[i] != ' ' && text[i] != '\t' {
			c := text[i]
			if c == '\x1b' {
				// Escape sequences, and a lone ESC, take no width.
				i, _ = scanAnsiSequence(text, i)
				continue
			}
			styleOnly = false
			if c < utf8.RuneSelf {
				wordWidth++
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(text[i:])
			wordWidth += runewidth.RuneWidth(r)
			i += size
		}
		word := text[wordStart:i]

		// Style-only runs take no columns: never wrap or separate for one;
		// the next visible word places the space.
		if styleOnly {
			out.WriteString(word)
			style.applyCodes(word)
			continue
		}

		// Layout decision: do we need to wrap before this word? A wrap here
		// replays the styles active before the word; its own codes are folded
		// in as it is written.
		haveLine := lineWidth > 0
		needsWrap := haveLine && lineWidth+1+wordWidth > width
		if wordWidth > width && haveLine {
			needsWrap = true
		}
		if needsWrap {
			style.writeLineBreak(&out)
			lineWidth = 0
		} else if haveLine {
			out.WriteByte(' ')
			lineWidth++
		}

		if wordWidth > width {
			// Long word: break it into pieces, separated by line breaks that close
			// and restore the currently-active styles.
			broken := breakWord(word, width)
			for j, part := range broken {
				if j > 0 {
					style.writeLineBreak(&out)
				}
				out.WriteString(part)
				style.applyCodes(part)
			}
			// Always end a broken-word run with a line break so the following
			// word starts on a fresh line.
			style.writeLineBreak(&out)
			lineWidth = 0
		} else {
			out.WriteString(word)
			style.applyCodes(word)
			lineWidth += wordWidth
		}
	}

	return out.String()
}

func breakWord(word string, maxWidth int) []string {
	if maxWidth <= 0 {
		return []string{word}
	}

	var parts []string
	var current strings.Builder
	currentWidth := 0

	for i := 0; i < len(word); {
		if word[i] == '\x1b' {
			end, _ := scanAnsiSequence(word, i)
			current.WriteString(word[i:end])
			i = end
			continue
		}

		r, size := utf8.DecodeRuneInString(word[i:])
		rw := runewidth.RuneWidth(r)

		if currentWidth+rw > maxWidth && currentWidth > 0 {
			parts = append(parts, current.String())
			current.Reset()
			currentWidth = 0
		}

		current.WriteRune(r)
		currentWidth += rw
		i += size
	}

	if current.Len() > 0 {
		parts = append(parts, current.String())
	}

	return parts
}
