package markdown

import (
	"strings"
	"unicode"

	"github.com/docker/docker-agent/pkg/tui/components/latex"
)

type parserOptions struct {
	hideCopyIcon bool
	workingDir   string
	showLinkURLs bool
}

// parser holds the state for parsing markdown.
type parser struct {
	input      string
	width      int
	styles     *cachedStyles
	out        strings.Builder
	lines      []string
	lineIdx    int
	inline     inlineRenderer
	codeBlocks codeBlockRenderer
}

func (p *parser) reset(input string, width int, opts parserOptions) {
	p.input = input
	p.width = width
	p.styles = getGlobalStyles()
	// Reuse lines slice capacity to avoid allocation
	p.lines = p.lines[:0]
	for line := range strings.SplitSeq(input, "\n") {
		p.lines = append(p.lines, line)
	}
	p.lineIdx = 0
	p.inline.Reset(p.styles, opts.workingDir, opts.showLinkURLs)
	p.codeBlocks.Reset(p.styles, opts.hideCopyIcon)
	p.out.Reset()
	p.out.Grow(len(input) * 2) // Pre-allocate for styled output
}

func (p *parser) parse() string {
	for p.lineIdx < len(p.lines) {
		line := p.lines[p.lineIdx]

		switch {
		case p.tryCodeBlock(line):
			// handled inside
		case p.tryLatexBlock(line):
			// handled inside
		case p.tryHeading(line):
			// handled inside
		case p.tryHorizontalRule(line):
			// handled inside
		case p.tryBlockquote(line):
			// handled inside
		case p.tryTable(line):
			// handled inside
		case p.tryList(line):
			// handled inside
		case p.tryFootnoteDefinition(line):
			// handled inside
		default:
			// Regular paragraph
			p.renderParagraph()
		}
	}

	return strings.TrimRight(p.out.String(), "\n")
}

// tryCodeBlock checks for fenced code blocks (``` or ~~~)
func (p *parser) tryCodeBlock(line string) bool {
	fence, lang := openingFence(line)
	if fence == "" {
		return false
	}
	indent := indentationWidth(line[:len(line)-len(strings.TrimLeft(line, " \t"))])
	p.lineIdx++

	// Build code directly into a builder to avoid slice + Join allocation
	var code strings.Builder
	first := true
	for p.lineIdx < len(p.lines) {
		codeLine := p.lines[p.lineIdx]
		if closingFence(codeLine, fence, indent) {
			p.lineIdx++
			break
		}
		if !first {
			code.WriteByte('\n')
		}
		code.WriteString(codeLine)
		first = false
		p.lineIdx++
	}

	p.codeBlocks.Render(&p.out, code.String(), lang, p.width)
	return true
}

// tryLatexBlock renders display math delimited by $$ or \[ at the start of a line.
func (p *parser) tryLatexBlock(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	var opening, closing string
	switch {
	case strings.HasPrefix(trimmed, "$$"):
		opening, closing = "$$", "$$"
	case strings.HasPrefix(trimmed, `\[`):
		opening, closing = `\[`, `\]`
	default:
		return false
	}

	startLine := p.lineIdx
	first := strings.TrimSpace(strings.TrimPrefix(trimmed, opening))
	var source strings.Builder
	closed := false
	for {
		if end := strings.Index(first, closing); end >= 0 {
			source.WriteString(first[:end])
			closed = true
			p.lineIdx++
			break
		}
		if source.Len() > 0 {
			source.WriteByte('\n')
		}
		source.WriteString(first)
		p.lineIdx++
		if p.lineIdx >= len(p.lines) {
			break
		}
		first = p.lines[p.lineIdx]
	}

	if closed {
		if rendered, ok := latex.Render(strings.TrimSpace(source.String()), true); ok {
			for renderedLine := range strings.SplitSeq(rendered, "\n") {
				p.styles.ansiText.renderTo(&p.out, renderedLine)
				p.out.WriteByte('\n')
			}
			p.out.WriteByte('\n')
			return true
		}
	}

	for i := startLine; i < p.lineIdx; i++ {
		p.styles.ansiText.renderTo(&p.out, p.lines[i])
		p.out.WriteByte('\n')
	}
	p.out.WriteByte('\n')
	return true
}

// headingLevel returns the ATX heading level (1-6) for line, or 0 if line is
// not a valid ATX heading. A valid heading has 1-6 '#' characters followed by
// a space, tab, or end of line.
func headingLevel(line string) int {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return 0
	}
	if level == len(line) {
		return level
	}
	if c := line[level]; c == ' ' || c == '\t' {
		return level
	}
	return 0
}

// tryHeading checks for ATX-style headings (# through ######)
func (p *parser) tryHeading(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	level := headingLevel(trimmed)
	if level == 0 {
		return false
	}

	content := strings.TrimSpace(trimmed[level:])
	// Remove trailing #s
	content = strings.TrimRight(content, "# \t")

	ansiStyle := p.styles.ansiHeadings[level-1]
	prefix := p.styles.headingPrefixes[level-1]
	styledPrefix := p.styles.styledHeadingPrefixes[level-1]
	styledContinuationIndent := p.styles.styledHeadingContIndent[level-1]

	// Headings are bold by default. If the entire heading is wrapped in emphasis,
	// strip the wrapper and only apply italics when requested.
	headingItalic := false
	switch {
	case strings.HasPrefix(content, "***") && strings.HasSuffix(content, "***") && len(content) > 6:
		content = content[3 : len(content)-3]
		headingItalic = true
	case strings.HasPrefix(content, "**") && strings.HasSuffix(content, "**") && len(content) > 4:
		content = content[2 : len(content)-2]
	case strings.HasPrefix(content, "__") && strings.HasSuffix(content, "__") && len(content) > 4:
		content = content[2 : len(content)-2]
	case strings.HasPrefix(content, "*") && strings.HasSuffix(content, "*") && len(content) > 2:
		content = content[1 : len(content)-1]
		headingItalic = true
	case strings.HasPrefix(content, "_") && strings.HasSuffix(content, "_") && len(content) > 2:
		content = content[1 : len(content)-1]
		headingItalic = true
	}
	if headingItalic {
		ansiStyle = ansiStyle.withItalic()
	}

	// Use heading-aware inline rendering so styled elements restore to heading style
	rendered := p.inline.RenderWithStyle(content, ansiStyle)
	// Calculate available width for content (accounting for prefix)
	// Note: prefix is always ASCII (e.g., "## "), so len() == visual width
	prefixWidth := len(prefix)
	contentWidth := p.width - prefixWidth
	if contentWidth < 10 {
		contentWidth = p.width
	}

	// Wrap the rendered content and style each line
	wrapped := p.wrapText(rendered, contentWidth)
	first := true
	for l := range strings.SplitSeq(wrapped, "\n") {
		if first {
			p.out.WriteString(styledPrefix)
			first = false
		} else {
			p.out.WriteString(styledContinuationIndent)
		}
		p.out.WriteString(l)
		p.out.WriteByte('\n')
	}
	p.out.WriteByte('\n')
	p.lineIdx++
	return true
}

// tryHorizontalRule checks for horizontal rules (---, ***, ___)
func (p *parser) tryHorizontalRule(line string) bool {
	if !isHorizontalRule(line) {
		return false
	}
	p.out.WriteString(p.styles.styledHR)
	p.lineIdx++
	return true
}

// tryBlockquote checks for blockquotes (>)
func (p *parser) tryBlockquote(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, ">") {
		return false
	}

	var quoteLines []string
	for p.lineIdx < len(p.lines) {
		l := strings.TrimLeft(p.lines[p.lineIdx], " \t")
		content, found := strings.CutPrefix(l, ">")
		if !found {
			break
		}
		// Remove the optional space.
		content = strings.TrimPrefix(content, " ")
		quoteLines = append(quoteLines, content)
		p.lineIdx++
	}

	// Render blockquote content with indent
	indent := spaces(p.styles.blockquoteIndent)
	availableWidth := p.width - p.styles.blockquoteIndent
	p.renderBlockquoteContent(quoteLines, indent, availableWidth)
	p.out.WriteString("\n")
	return true
}

// renderBlockquoteContent renders the content of a blockquote, handling fenced code blocks and nested blockquotes
func (p *parser) renderBlockquoteContent(lines []string, indent string, availableWidth int) {
	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		// Check for nested blockquote (line starts with >)
		if strings.HasPrefix(trimmed, ">") {
			// Collect all consecutive nested blockquote lines
			var nestedLines []string
			for i < len(lines) {
				l := strings.TrimLeftFunc(lines[i], unicode.IsSpace)
				content, found := strings.CutPrefix(l, ">")
				if !found {
					break
				}
				// Remove the optional space.
				content = strings.TrimPrefix(content, " ")
				nestedLines = append(nestedLines, content)
				i++
			}

			// Render the nested blockquote with additional indentation
			nestedIndent := indent + spaces(p.styles.blockquoteIndent)
			nestedWidth := max(availableWidth-p.styles.blockquoteIndent,
				// Minimum content width
				10)
			p.renderBlockquoteContent(nestedLines, nestedIndent, nestedWidth)
			continue
		}

		// Check for fenced code block start
		if fence, lang := openingFence(trimmed); fence != "" {
			fenceIndent := indentationWidth(line[:len(line)-len(strings.TrimLeft(line, " \t"))])
			i++

			// Collect code lines until fence end
			var codeLines []string
			for i < len(lines) {
				codeLine := lines[i]
				if closingFence(codeLine, fence, fenceIndent) {
					i++
					break
				}
				codeLines = append(codeLines, codeLine)
				i++
			}

			// Render the code block within blockquote context
			code := strings.Join(codeLines, "\n")
			p.renderBlockquoteCodeBlock(code, lang, indent, availableWidth)
			continue
		}

		// Regular line - render with blockquote-aware inline styling
		rendered := p.inline.RenderWithStyle(line, p.styles.ansiBlockquote)
		wrapped := p.wrapText(rendered, availableWidth)
		for wl := range strings.SplitSeq(wrapped, "\n") {
			p.out.WriteString(indent)
			p.styles.ansiBlockquote.renderTo(&p.out, wl)
			p.out.WriteByte('\n')
		}
		i++
	}
}

// renderBlockquoteCodeBlock renders a fenced code block within a blockquote
func (p *parser) renderBlockquoteCodeBlock(code, lang, indent string, availableWidth int) {
	// Add spacing before code block
	p.out.WriteString("\n")

	if code == "" {
		return
	}

	p.codeBlocks.RenderWithIndent(&p.out, code, lang, indent, availableWidth)
}

// tryTable checks for markdown tables
func (p *parser) tryTable(line string) bool {
	if !strings.Contains(line, "|") {
		return false
	}

	tr := tableRenderer{
		styles: p.styles,
		width:  p.width,
		inline: &p.inline,
	}
	consumed, ok := tr.Render(&p.out, p.lines[p.lineIdx:])
	if !ok {
		return false
	}
	p.lineIdx += consumed
	return true
}

// tryList checks for unordered lists (-, *, +) or ordered lists (1., 2., etc.)
func (p *parser) tryList(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if _, ok := parseListItem(trimmed); !ok {
		return false
	}

	// Track the current list item's bullet width for continuation content (code blocks)
	var currentBulletWidth, currentSourceWidth int

	for p.lineIdx < len(p.lines) {
		l := p.lines[p.lineIdx]
		ltrimmed := strings.TrimLeft(l, " \t")
		lindent := len(l) - len(ltrimmed)

		item, isListItem := parseListItem(ltrimmed)

		// Check for fenced code block within list context
		if !isListItem && (strings.HasPrefix(ltrimmed, "```") || strings.HasPrefix(ltrimmed, "~~~")) {
			// This is a code block - check if it's indented (part of list)
			if lindent > 0 || currentBulletWidth > 0 {
				// Render the code block with list indentation
				p.renderListCodeBlock(lindent, currentBulletWidth, currentSourceWidth)
				continue
			}
			// Not indented, break out of list
			break
		}

		// Check for blockquote within list context
		if !isListItem && strings.HasPrefix(ltrimmed, ">") {
			// This is a blockquote - check if it's indented (part of list)
			if lindent > 0 || currentBulletWidth > 0 {
				// Render the blockquote with list indentation
				p.renderListBlockquote(currentBulletWidth)
				continue
			}
			// Not indented, break out of list
			break
		}

		// Empty line handling
		if !isListItem && strings.TrimSpace(l) == "" {
			if p.lineIdx+1 < len(p.lines) {
				nextLine := p.lines[p.lineIdx+1]
				nextTrimmed := strings.TrimLeft(nextLine, " \t")
				nextIndent := len(nextLine) - len(nextTrimmed)
				// Continue if next line is a list item OR indented content (like code block)
				if !isListStart(nextTrimmed) && nextIndent == 0 {
					break
				}
			} else {
				break
			}
			p.lineIdx++
			continue
		}

		if !isListItem {
			break
		}

		level := lindent / p.styles.listIndent
		bulletIndent := spaces(level * p.styles.listIndent)

		var bullet string
		switch {
		case item.task && item.checked:
			bullet = p.styles.styleTaskTicked
		case item.task:
			bullet = p.styles.styleTaskUntick
		default:
			// Use consistent bullet for both ordered and unordered lists
			bullet = "- "
		}

		// Calculate the width available for content (after bullet and indentation)
		// bulletIndent is always ASCII spaces, bullet may contain unicode for task items
		bulletWidth := len(bulletIndent) + textWidth(bullet)
		contentWidth := max(p.width-bulletWidth, 10) // Minimum content width of 10

		// Store current list item's bullet width for code blocks
		currentBulletWidth = bulletWidth
		currentSourceWidth = listSourceWidth(l)

		rendered := p.inline.Render(item.content)
		wrapped := p.wrapText(rendered, contentWidth)

		// Pre-compute continuation indent
		continuationIndent := spaces(bulletWidth)
		first := true
		for l := range strings.SplitSeq(wrapped, "\n") {
			if first {
				// Write first line with bullet
				p.out.WriteString(bulletIndent)
				p.out.WriteString(bullet)
				p.out.WriteString(l)
				p.out.WriteByte('\n')
				first = false
			} else {
				// Write continuation lines with proper indentation
				p.out.WriteString(continuationIndent)
				p.out.WriteString(l)
				p.out.WriteByte('\n')
			}
		}

		p.lineIdx++
	}

	p.out.WriteString("\n")
	return true
}

// tryFootnoteDefinition checks for footnote definitions [^id]: content
func (p *parser) tryFootnoteDefinition(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "[^") {
		return false
	}

	// Find the closing ]
	closeBracket := strings.Index(trimmed, "]")
	if closeBracket == -1 || closeBracket < 3 {
		return false
	}

	// Must be followed by :
	if len(trimmed) <= closeBracket+1 || trimmed[closeBracket+1] != ':' {
		return false
	}

	// Extract footnote ID and content
	footnoteID := trimmed[1:closeBracket] // includes the ^
	content := strings.TrimSpace(trimmed[closeBracket+2:])

	p.lineIdx++

	// Collect continuation lines (indented)
	var contentLines []string
	if content != "" {
		contentLines = append(contentLines, content)
	}
	for p.lineIdx < len(p.lines) {
		nextLine := p.lines[p.lineIdx]
		// Check if it's a continuation (indented or empty)
		if strings.TrimSpace(nextLine) == "" {
			// Empty line might continue the footnote
			if p.lineIdx+1 < len(p.lines) {
				followingLine := p.lines[p.lineIdx+1]
				if followingLine != "" && (followingLine[0] == ' ' || followingLine[0] == '\t') {
					contentLines = append(contentLines, "")
					p.lineIdx++
					continue
				}
			}
			break
		}
		if nextLine[0] != ' ' && nextLine[0] != '\t' {
			break
		}
		contentLines = append(contentLines, strings.TrimSpace(nextLine))
		p.lineIdx++
	}

	// Render the footnote definition
	// Format: [^id]: styled as footnote marker, then content
	fullContent := strings.Join(contentLines, " ")
	renderedContent := p.inline.Render(fullContent)
	wrapped := p.wrapText(renderedContent, p.width-len(footnoteID)-3) // account for "[^id]: "

	marker := p.styles.ansiFootnote.render("[" + footnoteID + "]:")
	indent := spaces(len(footnoteID) + 3)
	first := true
	for l := range strings.SplitSeq(wrapped, "\n") {
		if first {
			p.out.WriteString(marker)
			p.out.WriteByte(' ')
			p.out.WriteString(l)
			p.out.WriteByte('\n')
			first = false
		} else {
			p.out.WriteString(indent)
			p.out.WriteString(l)
			p.out.WriteByte('\n')
		}
	}
	p.out.WriteByte('\n')
	return true
}

// renderListCodeBlock renders a fenced code block within a list context
func (p *parser) renderListCodeBlock(codeIndent, bulletWidth, sourceWidth int) {
	// Add spacing before code block
	p.out.WriteString("\n")

	line := p.lines[p.lineIdx]
	ltrimmed := strings.TrimLeft(line, " \t")
	codeIndent = indentationWidth(line[:codeIndent])

	fence, lang := openingFence(ltrimmed)
	p.lineIdx++

	// Collect code lines
	var codeLines []string
	for p.lineIdx < len(p.lines) {
		codeLine := p.lines[p.lineIdx]
		containerWidth := min(sourceWidth, codeIndent)
		if closingFence(removeIndentation(codeLine, containerWidth), fence, codeIndent-containerWidth) {
			p.lineIdx++
			break
		}
		codeLines = append(codeLines, removeIndentation(codeLine, codeIndent))
		p.lineIdx++
	}

	code := strings.Join(codeLines, "\n")
	if code == "" {
		return
	}

	indent := spaces(bulletWidth)
	availableWidth := p.width - bulletWidth
	p.codeBlocks.RenderWithIndent(&p.out, code, lang, indent, availableWidth)
}

// renderListBlockquote renders a blockquote within a list context
func (p *parser) renderListBlockquote(bulletWidth int) {
	// Collect all blockquote lines
	var quoteLines []string
	for p.lineIdx < len(p.lines) {
		line := p.lines[p.lineIdx]
		ltrimmed := strings.TrimLeft(line, " \t")

		content, found := strings.CutPrefix(ltrimmed, ">")
		if !found {
			break
		}

		// Remove the optional space.
		content = strings.TrimPrefix(content, " ")
		quoteLines = append(quoteLines, content)
		p.lineIdx++
	}

	if len(quoteLines) == 0 {
		return
	}

	// Calculate the indentation for the blockquote (align with list content)
	indent := spaces(bulletWidth)

	// Calculate available width for blockquote content
	availableWidth := max(p.width-bulletWidth-p.styles.blockquoteIndent, 10)

	// Use renderBlockquoteContent for full support including nested code blocks
	fullIndent := indent + spaces(p.styles.blockquoteIndent)
	p.renderBlockquoteContent(quoteLines, fullIndent, availableWidth)
}

// renderParagraph collects consecutive non-empty lines and renders them as a paragraph.
// The first line is always consumed: parse() has already verified it isn't a block,
// so without that guarantee an approximate isBlockStart check could loop forever on
// inputs like "####### foo" or "#nospace".
func (p *parser) renderParagraph() {
	var paraLines []string
	for p.lineIdx < len(p.lines) {
		line := p.lines[p.lineIdx]
		if strings.TrimSpace(line) == "" {
			p.lineIdx++
			break
		}
		if len(paraLines) > 0 && isBlockStart(line) {
			break
		}
		paraLines = append(paraLines, line)
		p.lineIdx++
	}

	if len(paraLines) == 0 {
		return
	}

	text := strings.Join(paraLines, " ")
	rendered := p.inline.Render(text)
	wrapped := p.wrapText(rendered, p.width)
	p.out.WriteString(wrapped + "\n\n")
}

// isBlockStart reports whether line could begin a new block element when
// encountered inside a paragraph. It mirrors the prefix tests in parse() so a
// paragraph terminates correctly at the start of the next block.
func isBlockStart(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if fence, _ := openingFence(line); fence != "" {
		return true
	}
	switch {
	case headingLevel(trimmed) > 0:
		return true
	case strings.HasPrefix(trimmed, "$$") || strings.HasPrefix(trimmed, `\[`):
		return true
	case strings.HasPrefix(trimmed, ">"):
		return true
	case isListStart(trimmed):
		return true
	case isHorizontalRule(trimmed):
		return true
	}
	return false
}

func isHorizontalRule(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < 3 {
		return false
	}
	char := trimmed[0]
	if char != '-' && char != '*' && char != '_' {
		return false
	}
	count := 0
	for _, c := range trimmed {
		if c == rune(char) {
			count++
		} else if !unicode.IsSpace(c) {
			return false
		}
	}
	return count >= 3
}

func (p *parser) wrapText(text string, width int) string {
	return wrapText(text, width)
}
