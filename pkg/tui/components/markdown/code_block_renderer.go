package markdown

import (
	"strings"
	"unicode/utf8"

	runewidth "github.com/mattn/go-runewidth"

	"github.com/docker/docker-agent/pkg/tui/components/mermaid"
)

type codeBlockRenderer struct {
	styles       *cachedStyles
	hideCopyIcon bool
	blocks       []CodeBlock
}

func (r *codeBlockRenderer) Reset(styles *cachedStyles, hideCopyIcon bool) {
	r.styles = styles
	r.hideCopyIcon = hideCopyIcon
	r.blocks = r.blocks[:0]
}

func (r *codeBlockRenderer) Blocks() []CodeBlock {
	return r.blocks
}

// Render renders a fenced code block with syntax highlighting.
func (r *codeBlockRenderer) Render(out *strings.Builder, code, lang string, width int) {
	if code == "" {
		out.WriteString("\n")
		return
	}
	r.RenderWithIndent(out, code, lang, "", width)
}

// RenderWithIndent renders a fenced code block with indentation and width constraints.
func (r *codeBlockRenderer) RenderWithIndent(out *strings.Builder, code, lang, indent string, availableWidth int) {
	if strings.EqualFold(strings.TrimSpace(lang), "mermaid") {
		if diagram, ok := mermaid.Render(code, availableWidth); ok {
			for line := range strings.SplitSeq(diagram, "\n") {
				out.WriteString(indent)
				r.styles.ansiText.renderTo(out, line)
				out.WriteByte('\n')
			}
			out.WriteByte('\n')
			return
		}
	}

	tokens := syntaxHighlight(code, lang, r.styles)

	paddingLeft := 2
	paddingRight := 2
	const minWidthForPadding = 24

	if availableWidth < minWidthForPadding {
		paddingLeft = 0
		paddingRight = 0
	}

	contentWidth := max(availableWidth-paddingLeft-paddingRight, 1)

	paddingLeftStr := spaces(paddingLeft)
	fullWidthPad := spaces(availableWidth)
	bgStyle := r.styles.ansiCodeBg

	// Styling embedded in the code, replayed on each wrapped part.
	var sgr sgrState

	// Render empty line at the top with a copy affordance pushed to the right
	// edge. Record the rendered line index so click handlers can map a click
	// back to this block's raw content. When the copy icon is hidden the row
	// stays as plain top padding and no block is recorded: CodeBlock entries
	// exist solely to hit-test clicks on the icon.
	topLine := strings.Count(out.String(), "\n")
	out.WriteString(indent)
	iconWidth := runewidth.StringWidth(CodeBlockCopyIcon)
	leftFill := max(availableWidth-paddingRight-iconWidth, 0)
	if !r.hideCopyIcon && availableWidth >= iconWidth+paddingRight {
		bgStyle.renderTo(out, spaces(leftFill))
		r.styles.ansiCodeBlockCopyIcon.renderTo(out, CodeBlockCopyIcon)
		if paddingRight > 0 {
			bgStyle.renderTo(out, spaces(paddingRight))
		}
		r.blocks = append(r.blocks, CodeBlock{Content: code, Line: topLine})
	} else {
		bgStyle.renderTo(out, fullWidthPad)
	}
	out.WriteByte('\n')

	var lineBuilder strings.Builder
	lineBuilder.Grow(contentWidth + 32)
	lineWidth := 0

	flushLine := func() {
		out.WriteString(indent)
		bgStyle.renderTo(out, paddingLeftStr)
		out.WriteString(lineBuilder.String())
		padWidth := contentWidth - lineWidth + paddingRight
		if padWidth > 0 {
			bgStyle.renderTo(out, spaces(padWidth))
		}
		out.WriteByte('\n')
		lineBuilder.Reset()
		lineWidth = 0
	}

	// writeSegmentWrapped prefers breaking at whitespace for code readability,
	// falling back to character-level breaking only when no whitespace exists.
	writeSegmentWrapped := func(segment string, style ansiStyle) {
		for segment != "" {
			remaining := contentWidth - lineWidth
			if remaining <= 0 {
				flushLine()
				remaining = contentWidth
			}

			lastSpacePos := -1
			lastSpaceBytePos := -1
			lastSpaceWidth := 0
			pos := 0
			width := 0
			exceeded := false

			for pos < len(segment) {
				if segment[pos] == '\x1b' {
					pos, _ = scanAnsiSequence(segment, pos)
					continue
				}
				rn, size := utf8.DecodeRuneInString(segment[pos:])
				rw := runewidth.RuneWidth(rn)

				if width+rw > remaining {
					exceeded = true
					break
				}

				if rn == ' ' || rn == '\t' {
					lastSpacePos = pos
					lastSpaceBytePos = pos + size
					lastSpaceWidth = width + rw
				}

				width += rw
				pos += size
			}

			if !exceeded {
				sgr.renderStyled(&lineBuilder, style, segment)
				lineWidth += width
				return
			}

			switch {
			case lastSpacePos >= 0:
				part := segment[:lastSpacePos+1]
				sgr.renderStyled(&lineBuilder, style, part)
				lineWidth += lastSpaceWidth
				segment = segment[lastSpaceBytePos:]
				flushLine()
			case lineWidth > 0:
				flushLine()
			case width > 0:
				sgr.renderStyled(&lineBuilder, style, segment[:pos])
				lineWidth += width
				segment = segment[pos:]
				flushLine()
			default:
				// Nothing visible fits: write the next rune with the zero-width
				// bytes around it, so no row holds only escapes.
				rn, size := utf8.DecodeRuneInString(segment[pos:])
				end := pos + size
				for end < len(segment) && segment[end] == '\x1b' {
					end, _ = scanAnsiSequence(segment, end)
				}
				sgr.renderStyled(&lineBuilder, style, segment[:end])
				lineWidth += runewidth.RuneWidth(rn)
				segment = segment[end:]
				flushLine()
			}
		}
	}

	for _, tok := range tokens {
		text := tok.text

		start := 0
		for i := range len(text) {
			if text[i] == '\n' {
				if i > start {
					segment := text[start:i]
					segment = expandTabs(segment, lineWidth)
					writeCodeSegmentsWithAutoLinks(segment, tok.style, &lineBuilder, writeSegmentWrapped)
				}
				flushLine()
				start = i + 1
			}
		}
		if start < len(text) {
			segment := text[start:]
			segment = expandTabs(segment, lineWidth)
			writeCodeSegmentsWithAutoLinks(segment, tok.style, &lineBuilder, writeSegmentWrapped)
		}
	}

	if lineBuilder.Len() > 0 {
		flushLine()
	}

	out.WriteString(indent)
	bgStyle.renderTo(out, fullWidthPad)
	out.WriteByte('\n')

	out.WriteByte('\n')
}
