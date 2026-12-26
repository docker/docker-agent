package messages

import (
	"slices"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

var underlineStyle = lipgloss.NewStyle().Underline(true)

// hoveredURL tracks the URL currently under the mouse cursor.
type hoveredURL struct {
	line     int // global rendered line
	startCol int // display column where URL starts
	endCol   int // display column where URL ends (exclusive)
}

// urlSpanCache caches parsed URL spans per rendered line index.
// Cleared when renderedLines changes (renderDirty rebuild).
type urlSpanCache struct {
	spans map[int][]urlSpan
}

func newURLSpanCache() *urlSpanCache {
	return &urlSpanCache{spans: make(map[int][]urlSpan)}
}

// get returns the cached URL spans for the given line, parsing on first access.
func (c *urlSpanCache) get(line int, renderedLine string) []urlSpan {
	if spans, ok := c.spans[line]; ok {
		return spans
	}
	spans := findAllURLSpans(renderedLine)
	c.spans[line] = spans
	return spans
}

// clear resets the cache (called when rendered lines change).
func (c *urlSpanCache) clear() {
	c.spans = make(map[int][]urlSpan)
}

// urlAtPosition extracts a URL from the rendered line at the given display column.
// Returns the URL string if found, or empty string if the click position is not on a URL.
func urlAtPosition(renderedLine string, col int) string {
	if renderedLine == "" {
		return ""
	}
	for _, span := range findAllURLSpans(renderedLine) {
		if col >= span.startCol && col < span.endCol {
			return span.url
		}
	}
	return ""
}

type urlSpan struct {
	url      string
	startCol int // display column where URL starts
	endCol   int // display column where URL ends (exclusive)
}

// extractOSC8Links finds OSC 8 hyperlinks in a rendered line and returns
// their URL + display column positions. The display columns correspond to
// the visible text after stripping ANSI sequences.
func extractOSC8Links(renderedLine string) []urlSpan {
	var spans []urlSpan

	displayCol := 0
	i := 0
	s := renderedLine

	for i < len(s) {
		// Check for OSC 8 opening: \x1b]8;; or \x1b]8;params;
		if i+4 < len(s) && s[i] == '\x1b' && s[i+1] == ']' && s[i+2] == '8' && s[i+3] == ';' {
			j := i + 4
			// Skip params until next ';'
			for j < len(s) && s[j] != ';' && s[j] != '\x07' {
				j++
			}
			if j < len(s) && s[j] == ';' {
				j++ // skip the ';'
				// Extract URL until BEL (\x07) or ST (\x1b\\)
				urlStart := j
				for j < len(s) {
					if s[j] == '\x07' {
						break
					}
					if s[j] == '\x1b' && j+1 < len(s) && s[j+1] == '\\' {
						break
					}
					j++
				}
				url := s[urlStart:j]

				// Skip the terminator
				if j < len(s) && s[j] == '\x07' {
					j++
				} else if j+1 < len(s) && s[j] == '\x1b' && s[j+1] == '\\' {
					j += 2
				}
				i = j

				// Empty URL means this is a reset/close — ignore
				if url == "" {
					continue
				}

				// Read the visible text until we hit the closing OSC 8 reset
				textStartCol := displayCol
				for i < len(s) {
					// Check for closing OSC 8: \x1b]8;;\x07
					if i+4 < len(s) && s[i] == '\x1b' && s[i+1] == ']' && s[i+2] == '8' && s[i+3] == ';' {
						k := i + 4
						for k < len(s) && s[k] != ';' && s[k] != '\x07' {
							k++
						}
						if k < len(s) && s[k] == ';' {
							k++
						}
						// Skip until terminator
						for k < len(s) {
							if s[k] == '\x07' {
								k++
								break
							}
							if s[k] == '\x1b' && k+1 < len(s) && s[k+1] == '\\' {
								k += 2
								break
							}
							k++
						}
						i = k
						break
					}
					// Skip CSI sequences (\x1b[...)
					if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
						i += 2
						for i < len(s) && (s[i] < '@' || s[i] > '~') {
							i++
						}
						if i < len(s) {
							i++
						}
						continue
					}
					// Visible character
					r, size := utf8.DecodeRuneInString(s[i:])
					displayCol += runewidth.RuneWidth(r)
					i += size
				}

				if url != "" && displayCol > textStartCol {
					spans = append(spans, urlSpan{
						url:      url,
						startCol: textStartCol,
						endCol:   displayCol,
					})
				}
				continue
			}
			// Malformed OSC, skip
			i = j
			continue
		}

		// Skip CSI sequences
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < '@' || s[i] > '~') {
				i++
			}
			if i < len(s) {
				i++
			}
			continue
		}

		// Skip other OSC sequences (non-hyperlink)
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == ']' {
			i += 2
			for i < len(s) {
				if s[i] == '\x07' {
					i++
					break
				}
				if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
			continue
		}

		// Visible character — advance display column
		r, size := utf8.DecodeRuneInString(s[i:])
		displayCol += runewidth.RuneWidth(r)
		i += size
	}

	return spans
}

// findAllURLSpans finds all clickable URLs in a rendered line by combining:
// 1. OSC 8 hyperlinks (from invisible sequences in the rendered line)
// 2. Visible URLs (from plain text detection)
// OSC 8 links take priority when they overlap with visible URL spans.
func findAllURLSpans(renderedLine string) []urlSpan {
	osc8Spans := extractOSC8Links(renderedLine)
	plainLine := ansi.Strip(renderedLine)
	visibleSpans := findURLSpans(plainLine)

	if len(osc8Spans) == 0 {
		return visibleSpans
	}
	if len(visibleSpans) == 0 {
		return osc8Spans
	}

	// Merge: OSC 8 spans take priority. Remove visible spans that overlap.
	merged := make([]urlSpan, 0, len(osc8Spans)+len(visibleSpans))
	merged = append(merged, osc8Spans...)
	for _, vs := range visibleSpans {
		overlaps := false
		for _, os := range osc8Spans {
			if vs.startCol < os.endCol && vs.endCol > os.startCol {
				overlaps = true
				break
			}
		}
		if !overlaps {
			merged = append(merged, vs)
		}
	}
	return merged
}

// findURLSpans finds all URLs in plain text and returns their display column ranges.
func findURLSpans(text string) []urlSpan {
	var spans []urlSpan
	runes := []rune(text)
	n := len(runes)

	for i := 0; i < n; {
		// Look for http:// or https:// without re-encoding the suffix at every position.
		var prefixLen int
		switch {
		case hasRunePrefix(runes[i:], "https://"):
			prefixLen = len("https://")
		case hasRunePrefix(runes[i:], "http://"):
			prefixLen = len("http://")
		default:
			i++
			continue
		}

		// Must not be preceded by a word character (avoid matching mid-word)
		if i > 0 && isURLWordChar(runes[i-1]) {
			i++
			continue
		}

		urlStart := i
		j := i + prefixLen
		// Extend to cover the URL body
		for j < n && isURLChar(runes[j]) {
			j++
		}
		// Strip common trailing punctuation that's unlikely part of the URL
		for j > urlStart+prefixLen && isTrailingPunct(runes[j-1]) {
			j--
		}
		// Balance parentheses: strip trailing ')' only if unmatched
		url := string(runes[urlStart:j])
		url = balanceParens(url)
		j = urlStart + len([]rune(url))

		startCol := runeSliceWidth(runes[:urlStart])
		endCol := startCol + runeSliceWidth(runes[urlStart:j])

		spans = append(spans, urlSpan{
			url:      url,
			startCol: startCol,
			endCol:   endCol,
		})
		i = j
	}
	return spans
}

// hasRunePrefix reports whether runes begins with the ASCII prefix, comparing
// runes directly instead of re-encoding the slice to a string at every position.
func hasRunePrefix(runes []rune, prefix string) bool {
	if len(runes) < len(prefix) {
		return false
	}
	for k := range len(prefix) {
		if runes[k] != rune(prefix[k]) {
			return false
		}
	}
	return true
}

func runeSliceWidth(runes []rune) int {
	w := 0
	for _, r := range runes {
		w += runewidth.RuneWidth(r)
	}
	return w
}

func isURLChar(r rune) bool {
	if r <= ' ' || r == '"' || r == '<' || r == '>' || r == '{' || r == '}' || r == '|' || r == '\\' || r == '^' || r == '`' {
		return false
	}
	return true
}

func isURLWordChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isTrailingPunct(r rune) bool {
	return r == '.' || r == ',' || r == ';' || r == ':' || r == '!' || r == '?'
}

// balanceParens strips a trailing ')' if there are more closing than opening parens.
// This handles the common case of URLs wrapped in parentheses like (https://example.com).
func balanceParens(url string) string {
	if !strings.HasSuffix(url, ")") {
		return url
	}
	open := strings.Count(url, "(")
	if strings.Count(url, ")") > open {
		return url[:len(url)-1]
	}
	return url
}

// urlHoverState owns the per-line URL span cache and the currently hovered URL.
type urlHoverState struct {
	spans   *urlSpanCache
	hovered *hoveredURL
}

func newURLHoverState() urlHoverState {
	return urlHoverState{spans: newURLSpanCache()}
}

func (u *urlHoverState) active() bool {
	return u.hovered != nil
}

func (u *urlHoverState) clearCache() {
	u.spans.clear()
}

func (u *urlHoverState) clearHover() bool {
	if u.hovered == nil {
		return false
	}
	u.hovered = nil
	return true
}

func (u *urlHoverState) reset() {
	u.hovered = nil
	u.spans.clear()
}

func (u *urlHoverState) urlAt(line int, rendered string, col int) string {
	for _, span := range u.spans.get(line, rendered) {
		if col >= span.startCol && col < span.endCol {
			return span.url
		}
	}
	return ""
}

func (u *urlHoverState) updateHover(line int, rendered string, col int) bool {
	for _, span := range u.spans.get(line, rendered) {
		if col >= span.startCol && col < span.endCol {
			newHover := &hoveredURL{line: line, startCol: span.startCol, endCol: span.endCol}
			if u.hovered == nil || *u.hovered != *newHover {
				u.hovered = newHover
				return true
			}
			return false
		}
	}
	return u.clearHover()
}

func (u *urlHoverState) applyUnderline(lines []string, viewportStartLine int) []string {
	if u.hovered == nil {
		return lines
	}

	viewIdx := u.hovered.line - viewportStartLine
	if viewIdx < 0 || viewIdx >= len(lines) {
		return lines
	}

	result := slices.Clip(slices.Clone(lines))
	result[viewIdx] = styleLineSegment(lines[viewIdx], u.hovered.startCol, u.hovered.endCol, underlineStyle)
	return result
}

// urlAt returns the URL at the given global line and display column, or empty string.
func (m *model) urlAt(line, col int) string {
	m.updateScrollState()
	if line < 0 || line >= m.render.totalHeight {
		return ""
	}
	return m.urls.urlAt(line, m.renderedLine(line), col)
}

// updateHoveredURL updates the hovered URL state based on mouse position.
func (m *model) updateHoveredURL(line, col int) {
	m.updateScrollState()

	var changed bool
	if line >= 0 && line < m.render.totalHeight {
		changed = m.urls.updateHover(line, m.renderedLine(line), col)
	} else {
		changed = m.urls.clearHover()
	}
	if changed {
		m.invalidateView()
	}
}

// applyURLUnderline underlines the hovered URL in the visible lines.
func (m *model) applyURLUnderline(lines []string, viewportStartLine int) []string {
	return m.urls.applyUnderline(lines, viewportStartLine)
}
