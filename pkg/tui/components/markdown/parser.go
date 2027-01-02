package markdown

import (
	"strings"
	"unicode"
	"unicode/utf8"

	runewidth "github.com/mattn/go-runewidth"

	"github.com/docker/docker-agent/pkg/tui/components/latex"
	"github.com/docker/docker-agent/pkg/tui/components/mermaid"
)

// parser holds the state for parsing markdown.
type parser struct {
	input        string
	width        int
	styles       *cachedStyles
	out          strings.Builder
	lines        []string
	lineIdx      int
	codeBlocks   []CodeBlock
	hideCopyIcon bool
	workingDir   string
	showLinkURLs bool

	// inlineSGR is the input's own styling while rendering inline text.
	inlineSGR sgrState
}

func (p *parser) reset(input string, width int) {
	p.input = input
	p.width = width
	p.styles = getGlobalStyles()
	// Reuse lines slice capacity to avoid allocation
	p.lines = p.lines[:0]
	for line := range strings.SplitSeq(input, "\n") {
		p.lines = append(p.lines, line)
	}
	p.lineIdx = 0
	p.codeBlocks = p.codeBlocks[:0]
	p.hideCopyIcon = false
	p.workingDir = ""
	p.showLinkURLs = false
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

	p.renderCodeBlock(code.String(), lang)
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
	rendered := p.renderInlineWithStyle(content, ansiStyle)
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
		rendered := p.renderInlineWithStyle(line, p.styles.ansiBlockquote)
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

	p.renderCodeBlockWithIndent(code, lang, indent, availableWidth)
}

// tryTable checks for markdown tables
func (p *parser) tryTable(line string) bool {
	// Tables start with | or have | in them
	if !strings.Contains(line, "|") {
		return false
	}

	// Count table lines first to avoid slice growth
	startIdx := p.lineIdx
	numLines := 0
	for i := p.lineIdx; i < len(p.lines); i++ {
		if !strings.Contains(p.lines[i], "|") {
			break
		}
		numLines++
	}

	if numLines < 2 {
		// Need at least header and separator
		return false
	}

	// Check if second line is a separator (contains only -, |, :, and spaces)
	separator := p.lines[p.lineIdx+1]
	for _, c := range separator {
		if c != '-' && c != '|' && c != ':' && c != ' ' && c != '\t' {
			// Not a valid table
			return false
		}
	}

	// Parse and render cells in one pass
	// Pre-allocate rows slice (numLines - 1 because we skip the separator)
	rows := make([][]tableCell, 0, numLines-1)
	numCols := 0

	for i := range numLines {
		if i == 1 {
			// Skip separator line
			continue
		}
		cells := p.parseAndRenderTableRow(p.lines[p.lineIdx+i])
		if len(cells) > numCols {
			numCols = len(cells)
		}
		rows = append(rows, cells)
	}

	if len(rows) == 0 || numCols == 0 {
		return false
	}

	// Advance line index past all table lines
	p.lineIdx = startIdx + numLines

	// Calculate desired column widths (natural width = max cell width per column)
	// and minimum widths (longest single word in each column to avoid mid-word breaks)
	desired := make([]int, numCols)
	minWidths := make([]int, numCols)
	for _, row := range rows {
		for i, cell := range row {
			if cell.width > desired[i] {
				desired[i] = cell.width
			}
			if cell.longestWord > minWidths[i] {
				minWidths[i] = cell.longestWord
			}
		}
	}

	// Compute viewport-fit layout
	layout := computeTableLayout(desired, minWidths, p.width)
	colWidths := layout.colWidths

	// Build separator line based on fitted widths
	sepLine := p.buildTableSeparatorLine(colWidths, layout.dividerSep)

	// Use ansiText style for table chrome (separators, dividers) to match content
	textStyle := p.styles.ansiText
	styledSepLine := textStyle.render(sepLine)
	styledSep := textStyle.render(layout.sep)

	if !layout.needsWrap {
		// Fast path: no wrapping needed, render single-line rows
		p.renderTableRowsFast(rows, colWidths, styledSep, styledSepLine)
	} else {
		// Slow path: wrap cells and render multi-line rows
		p.renderTableRowsWrapped(rows, colWidths, styledSep, styledSepLine)
	}

	p.out.WriteByte('\n')
	return true
}

// buildTableSeparatorLine builds the horizontal separator line for table header
func (p *parser) buildTableSeparatorLine(colWidths []int, dividerSep string) string {
	numCols := len(colWidths)
	var sepBuilder strings.Builder
	// Estimate size: each column width + divider separators
	sepBuilder.Grow(numCols * 10)
	for i, w := range colWidths {
		for range w {
			sepBuilder.WriteString("─")
		}
		if i < numCols-1 {
			sepBuilder.WriteString(dividerSep)
		}
	}
	return sepBuilder.String()
}

// renderTableRowsFast renders table rows without wrapping (fast path)
func (p *parser) renderTableRowsFast(rows [][]tableCell, colWidths []int, styledSep, styledSepLine string) {
	numCols := len(colWidths)
	blankRow := buildTableBlankRow(colWidths, styledSep)

	for rowIdx, row := range rows {
		// Add blank row between data rows for visual separation
		if rowIdx > 1 {
			p.out.WriteString(blankRow)
			p.out.WriteByte('\n')
		}

		for i := range numCols {
			var cell tableCell
			if i < len(row) {
				cell = row[i]
			}

			if rowIdx == 0 {
				// Header row - bold
				p.styles.ansiBold.renderTo(&p.out, cell.rendered)
			} else {
				p.out.WriteString(cell.rendered)
			}

			// Add padding
			padding := colWidths[i] - cell.width
			if padding > 0 {
				p.out.WriteString(spaces(padding))
			}

			if i < numCols-1 {
				p.out.WriteString(styledSep)
			}
		}
		p.out.WriteByte('\n')

		// Add separator after header
		if rowIdx == 0 {
			p.out.WriteString(styledSepLine)
			p.out.WriteByte('\n')
		}
	}
}

// renderTableRowsWrapped renders table rows with cell wrapping (slow path)
func (p *parser) renderTableRowsWrapped(rows [][]tableCell, colWidths []int, styledSep, styledSepLine string) {
	numCols := len(colWidths)
	blankRow := buildTableBlankRow(colWidths, styledSep)

	for rowIdx, row := range rows {
		// Add blank row between data rows for visual separation
		if rowIdx > 1 {
			p.out.WriteString(blankRow)
			p.out.WriteByte('\n')
		}

		// Wrap each cell and collect wrapped lines
		wrappedCells := make([][]string, numCols)
		maxLines := 1

		for i := range numCols {
			var cell tableCell
			if i < len(row) {
				cell = row[i]
			}

			if cell.width <= colWidths[i] {
				// Cell fits, no wrapping needed
				wrappedCells[i] = []string{cell.rendered}
			} else {
				// Wrap the cell content
				wrapped := p.wrapText(cell.rendered, colWidths[i])
				lines := strings.Split(wrapped, "\n")
				wrappedCells[i] = lines
			}

			if len(wrappedCells[i]) > maxLines {
				maxLines = len(wrappedCells[i])
			}
		}

		// Render each physical line of the row
		for lineIdx := range maxLines {
			for colIdx := range numCols {
				var lineContent string
				if lineIdx < len(wrappedCells[colIdx]) {
					lineContent = wrappedCells[colIdx][lineIdx]
				}

				// Apply bold to header row
				if rowIdx == 0 {
					p.styles.ansiBold.renderTo(&p.out, lineContent)
				} else {
					p.out.WriteString(lineContent)
				}

				// Pad to column width
				lineWidth := ansiStringWidth(lineContent)
				padding := colWidths[colIdx] - lineWidth
				if padding > 0 {
					p.out.WriteString(spaces(padding))
				}

				if colIdx < numCols-1 {
					p.out.WriteString(styledSep)
				}
			}
			p.out.WriteByte('\n')
		}

		// Add separator after header
		if rowIdx == 0 {
			p.out.WriteString(styledSepLine)
			p.out.WriteByte('\n')
		}
	}
}

// parseAndRenderTableRow parses a table row and renders cells in one pass
func (p *parser) parseAndRenderTableRow(line string) []tableCell {
	// Trim leading/trailing whitespace and pipes
	line = strings.TrimSpace(line)
	if line != "" && line[0] == '|' {
		line = line[1:]
	}
	if line != "" && line[len(line)-1] == '|' {
		line = line[:len(line)-1]
	}

	// Count cells first to pre-allocate
	numCells := 1
	for i := range len(line) {
		if line[i] == '|' {
			numCells++
		}
	}

	cells := make([]tableCell, 0, numCells)
	start := 0

	for i := 0; i <= len(line); i++ {
		if i < len(line) && line[i] != '|' {
			continue
		}
		// Extract and trim the cell
		cellText := strings.TrimSpace(line[start:i])
		var rendered string
		var width int
		// Fast path: if cell has no markdown, skip full inline rendering
		if !hasInlineMarkdown(cellText) {
			// Apply base text style directly
			rendered = p.styles.ansiText.render(cellText)
			width = textWidth(cellText)
		} else {
			// Use renderInlineWithWidth for markdown content
			rendered, width = p.renderInlineWithWidth(cellText)
		}
		cells = append(cells, tableCell{
			rendered:    rendered,
			width:       width,
			longestWord: longestWordWidth(cellText),
		})
		start = i + 1
	}

	return cells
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

		rendered := p.renderInline(item.content)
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
	renderedContent := p.renderInline(fullContent)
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
	p.renderCodeBlockWithIndent(code, lang, indent, availableWidth)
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
	rendered := p.renderInline(text)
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

// renderInline processes inline markdown elements: bold, italic, code, links, etc.
// It uses the document's base text style for restoring after styled elements.
func (p *parser) renderInline(text string) string {
	return p.renderInlineWithStyle(text, p.styles.ansiText)
}

// renderInlineWithWidth renders inline markdown and returns both the rendered string and visual width.
// This avoids a separate width calculation pass for cases like table cells.
func (p *parser) renderInlineWithWidth(text string) (string, int) {
	var out strings.Builder
	out.Grow(len(text) + 64)
	p.inlineSGR = sgrState{}
	width := p.renderInlineWithStyleTo(&out, text, p.styles.ansiText)
	return out.String(), width
}

// renderInlineWithStyle processes inline markdown with a custom restore style.
// The restoreStyle is applied to plain text after styled elements (code, bold, etc.)
// to maintain proper styling context (e.g., within headings or blockquotes).
func (p *parser) renderInlineWithStyle(text string, restoreStyle ansiStyle) string {
	if text == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(text) + 64)
	p.inlineSGR = sgrState{}
	p.renderInlineWithStyleTo(&out, text, restoreStyle)
	return out.String()
}

// renderInlineWithStyleTo writes inline markdown to the provided builder and returns the visual width.
// This is the core implementation that avoids intermediate string allocations in recursive calls.
func (p *parser) renderInlineWithStyleTo(out *strings.Builder, text string, restoreStyle ansiStyle) int {
	if text == "" {
		return 0
	}

	// Fast path: check if text contains any markdown characters or URLs
	// If not, apply the restore style directly and return
	firstMarker := indexOutsideEscapes(text, inlineMarkdownChars)
	firstURL := findFirstURL(text)
	if firstMarker == -1 && firstURL == -1 {
		p.inlineSGR.renderStyled(out, restoreStyle, text)
		return textWidth(text)
	}

	// Determine the first trigger position (marker or URL)
	firstTrigger := firstMarker
	if firstTrigger == -1 || (firstURL != -1 && firstURL < firstTrigger) {
		firstTrigger = firstURL
	}

	width := 0

	// Optimization: write any leading plain text in one batch
	if firstTrigger > 0 {
		plain := text[:firstTrigger]
		p.inlineSGR.renderStyled(out, restoreStyle, plain)
		width += textWidth(plain)
		text = text[firstTrigger:]
	}

	i := 0
	n := len(text)

	for i < n {
		// LaTeX must be recognized before backslash escape processing so \(...\)
		// remains a math delimiter while escaped dollar signs remain literal.
		if rendered, consumed, recognized := renderInlineLatex(text[i:]); recognized {
			p.inlineSGR.renderStyled(out, restoreStyle, rendered)
			width += textWidth(rendered)
			i += consumed
			continue
		}

		// Check for escaped characters; an escape sequence is never escaped.
		if text[i] == '\\' && i+1 < n && text[i+1] != '\x1b' {
			r, size := utf8.DecodeRuneInString(text[i+1:])
			p.inlineSGR.renderStyled(out, restoreStyle, text[i+1:i+1+size])
			width += runewidth.RuneWidth(r)
			i += 1 + size
			continue
		}

		// Check for inline code
		if text[i] == '`' {
			end := strings.Index(text[i+1:], "`")
			if end != -1 {
				code := text[i+1 : i+1+end]
				// Carry the parent's bold and strikethrough into the code span.
				codeStyle := p.styles.ansiCode
				if restoreStyle.hasBold {
					codeStyle.prefix += "\x1b[1m"
				}
				if restoreStyle.hasStrike {
					codeStyle.prefix += "\x1b[9m"
				}
				p.inlineSGR.renderStyled(out, codeStyle, code)
				// Restore parent style after code (since ansiCode.suffix resets everything)
				out.WriteString(restoreStyle.prefix)
				width += textWidth(code)
				i = i + 1 + end + 1
				continue
			}
		}

		// Check for bold (**text** or __text__)
		if i+1 < n && ((text[i] == '*' && text[i+1] == '*') || (text[i] == '_' && text[i+1] == '_')) {
			delim := text[i : i+2]
			end := strings.Index(text[i+2:], delim)
			if end != -1 {
				inner := text[i+2 : i+2+end]
				// Check for bold+italic (***text***)
				if strings.HasPrefix(inner, "*") && strings.HasSuffix(inner, "*") && len(inner) >= 2 {
					innerText := inner[1 : len(inner)-1]
					if restoreStyle.hasBold {
						// Heading (or already-bold) context: bold is redundant, keep italic
						combinedStyle := restoreStyle.withItalic()
						width += p.renderInlineWithStyleTo(out, innerText, combinedStyle)
					} else {
						// Add bold+italic formatting while preserving parent color (e.g., heading)
						combinedStyle := restoreStyle.withBoldItalic()
						width += p.renderInlineWithStyleTo(out, innerText, combinedStyle)
					}
				} else {
					if restoreStyle.hasBold {
						// Bold is redundant in bold contexts (e.g., headings)
						width += p.renderInlineWithStyleTo(out, inner, restoreStyle)
					} else {
						// Add bold formatting while preserving parent color (e.g., heading)
						combinedStyle := restoreStyle.withBold()
						width += p.renderInlineWithStyleTo(out, inner, combinedStyle)
					}
				}
				i = i + 2 + end + 2
				continue
			}
		}

		// Check for italic (*text* or _text_) - but not in the middle of words for _
		if text[i] == '*' || (text[i] == '_' && !endsWithWord(text[:i])) {
			delim := text[i]
			end := -1
			for j := i + 1; j < n; j++ {
				if text[j] == delim {
					// For underscore, check it's not in the middle of a word
					if delim == '_' && startsWithWord(text[j+1:]) {
						continue
					}
					end = j
					break
				}
			}
			if end != -1 && end > i+1 {
				inner := text[i+1 : end]
				// Add italic formatting while preserving parent color (e.g., heading)
				combinedStyle := restoreStyle.withItalic()
				width += p.renderInlineWithStyleTo(out, inner, combinedStyle)
				i = end + 1
				continue
			}
		}

		// Check for strikethrough (~~text~~)
		if i+1 < n && text[i] == '~' && text[i+1] == '~' {
			end := strings.Index(text[i+2:], "~~")
			if end != -1 {
				inner := text[i+2 : i+2+end]
				// Add strikethrough formatting while preserving parent color (e.g., heading)
				combinedStyle := restoreStyle.withStrikethrough()
				width += p.renderInlineWithStyleTo(out, inner, combinedStyle)
				i = i + 2 + end + 2
				continue
			}
		}

		// Check for footnote references [^1] or [^name]
		if text[i] == '[' && i+2 < n && text[i+1] == '^' {
			// Find closing bracket
			closeBracket := strings.Index(text[i:], "]")
			if closeBracket != -1 {
				footnoteRef := text[i : i+closeBracket+1]
				// Validate it looks like a footnote (not empty after ^)
				if closeBracket > 2 {
					p.inlineSGR.renderStyled(out, p.styles.ansiFootnote, footnoteRef)
					width += textWidth(footnoteRef)
					i = i + closeBracket + 1
					continue
				}
			}
		}

		// Check for links [text](url)
		switch c := text[i]; c {
		case '[':
			closeBracket := findClosingBracket(text[i:])
			if closeBracket != -1 && i+closeBracket+1 < n && text[i+closeBracket+1] == '(' {
				linkText := text[i+1 : i+closeBracket]
				rest := text[i+closeBracket+2:]
				closeParen := findClosingParen(rest)
				if closeParen != -1 {
					url := rest[:closeParen]
					cleanTarget := stripEscapes(url, false)
					cleanText := stripEscapes(linkText, false)
					resolved := resolveLinkTarget(cleanTarget, p.workingDir)
					if resolved.clickable {
						writeHyperlinkStart(out, resolved.uri)
						if cleanText != cleanTarget {
							p.inlineSGR.renderStyled(out, p.styles.ansiLinkText, linkText)
						} else {
							p.inlineSGR.renderStyled(out, p.styles.ansiLink, linkText)
						}
						writeHyperlinkEnd(out)
						width += textWidth(linkText)
						if p.showLinkURLs && cleanText != cleanTarget {
							p.inlineSGR.renderStyled(out, restoreStyle, " (")
							writeHyperlinkStart(out, resolved.uri)
							p.inlineSGR.renderStyled(out, p.styles.ansiLink, cleanTarget)
							writeHyperlinkEnd(out)
							p.inlineSGR.renderStyled(out, restoreStyle, ")")
							width += textWidth(" (" + cleanTarget + ")")
						}
					} else {
						p.inlineSGR.renderStyled(out, restoreStyle, linkText)
						width += textWidth(linkText)
						if cleanTarget != "" && cleanText != cleanTarget {
							suffix := " (" + cleanTarget + ")"
							p.inlineSGR.renderStyled(out, restoreStyle, suffix)
							width += textWidth(suffix)
						}
					}
					i = i + closeBracket + 2 + closeParen + 1
					continue
				}
			}
			fallthrough
		default:
			// Regular character - collect consecutive plain text
			start := i
			origStart := i // Track original start to detect no-progress
			for i < n && !isInlineMarker(text[i]) {
				// Transformer styling stays inside the run it decorates.
				if text[i] == '\x1b' {
					i, _ = scanAnsiSequence(text, i)
					continue
				}
				// Auto-link URL detection. URLs we recognize all start with 'h'
				// ("http://" or "https://"), so a single-byte gate keeps this hot
				// loop tight on prose: we only pay for slice creation + memequal
				// on the rare 'h' bytes.
				if text[i] == 'h' && ((i+8 <= n && text[i:i+8] == "https://") || (i+7 <= n && text[i:i+7] == "http://")) {
					// First, emit any plain text before the URL
					if i > start {
						plainText := text[start:i]
						p.inlineSGR.renderStyled(out, restoreStyle, plainText)
						width += textWidth(plainText)
					}
					// Find URL boundaries, but don't extend past inline markdown markers.
					// Use urlStopMarkdownChars (excludes _ and \ which are valid in URLs)
					// to avoid splitting URLs like https://example.com/Thing_(foo).
					remaining := text[i:]
					if nextMarker := indexOutsideEscapes(remaining, urlStopMarkdownChars); nextMarker >= 0 {
						remaining = remaining[:nextMarker]
					}
					urlLen := findURLEnd(remaining)
					autoURL := text[i : i+urlLen]
					// Emit OSC 8 hyperlink
					writeHyperlinkStart(out, autoURL)
					p.inlineSGR.renderStyled(out, p.styles.ansiLink, autoURL)
					writeHyperlinkEnd(out)
					width += textWidth(autoURL)
					i += urlLen
					start = i
					continue
				}
				i++
			}
			// If we didn't advance from the original position (unmatched marker), consume one char as literal
			if i == origStart {
				i++
			}
			// Emit remaining plain text
			if i > start && start < n {
				plainText := text[start:i]
				p.inlineSGR.renderStyled(out, restoreStyle, plainText)
				width += textWidth(plainText)
			}
		}
	}

	return width
}

// renderCodeBlock renders a fenced code block with syntax highlighting.
func (p *parser) renderCodeBlock(code, lang string) {
	if code == "" {
		p.out.WriteString("\n")
		return
	}
	p.renderCodeBlockWithIndent(code, lang, "", p.width)
}

// renderCodeBlockWithIndent renders a fenced code block with indentation and width constraints.
func (p *parser) renderCodeBlockWithIndent(code, lang, indent string, availableWidth int) {
	if strings.EqualFold(strings.TrimSpace(lang), "mermaid") {
		if diagram, ok := mermaid.Render(code, availableWidth); ok {
			for line := range strings.SplitSeq(diagram, "\n") {
				p.out.WriteString(indent)
				p.styles.ansiText.renderTo(&p.out, line)
				p.out.WriteByte('\n')
			}
			p.out.WriteByte('\n')
			return
		}
	}

	// Get syntax highlighting tokens
	tokens := syntaxHighlight(code, lang, p.styles)

	// Calculate content width with adaptive padding
	// Only apply padding if we have enough width to make it worthwhile
	paddingLeft := 2
	paddingRight := 2
	const minWidthForPadding = 24

	if availableWidth < minWidthForPadding {
		// Disable padding for narrow widths to avoid exceeding available width
		paddingLeft = 0
		paddingRight = 0
	}

	contentWidth := max(availableWidth-paddingLeft-paddingRight,
		// Minimum content width
		1)

	// Pre-compute padding strings (avoids repeated strings.Repeat calls)
	paddingLeftStr := spaces(paddingLeft)
	fullWidthPad := spaces(availableWidth)

	// Use cached background style
	bgStyle := p.styles.ansiCodeBg

	// Styling embedded in the code, replayed on each wrapped part.
	var sgr sgrState

	// Render empty line at the top with a copy affordance pushed to the right
	// edge. Record the rendered line index so click handlers can map a click
	// back to this block's raw content. When the copy icon is hidden the row
	// stays as plain top padding and no block is recorded: CodeBlock entries
	// exist solely to hit-test clicks on the icon.
	topLine := strings.Count(p.out.String(), "\n")
	p.out.WriteString(indent)
	iconWidth := runewidth.StringWidth(CodeBlockCopyIcon)
	leftFill := max(availableWidth-paddingRight-iconWidth, 0)
	if !p.hideCopyIcon && availableWidth >= iconWidth+paddingRight {
		bgStyle.renderTo(&p.out, spaces(leftFill))
		p.styles.ansiCodeBlockCopyIcon.renderTo(&p.out, CodeBlockCopyIcon)
		if paddingRight > 0 {
			bgStyle.renderTo(&p.out, spaces(paddingRight))
		}
		p.codeBlocks = append(p.codeBlocks, CodeBlock{Content: code, Line: topLine})
	} else {
		// Too narrow for the icon (or icon hidden); plain top padding row.
		bgStyle.renderTo(&p.out, fullWidthPad)
	}
	p.out.WriteByte('\n')

	// Process tokens line by line for better performance
	var lineBuilder strings.Builder
	lineBuilder.Grow(contentWidth + 32)
	lineWidth := 0

	flushLine := func() {
		// Add left padding with background
		p.out.WriteString(indent)
		bgStyle.renderTo(&p.out, paddingLeftStr)
		// Write line content
		p.out.WriteString(lineBuilder.String())
		// Pad to full width (including right padding)
		padWidth := contentWidth - lineWidth + paddingRight
		if padWidth > 0 {
			bgStyle.renderTo(&p.out, spaces(padWidth))
		}
		p.out.WriteByte('\n')
		lineBuilder.Reset()
		lineWidth = 0
	}

	// writeSegmentWrapped prefers breaking at whitespace for code readability.
	// Falls back to character-level breaking only when no whitespace exists.
	writeSegmentWrapped := func(segment string, style ansiStyle) {
		for segment != "" {
			remaining := contentWidth - lineWidth
			if remaining <= 0 {
				flushLine()
				remaining = contentWidth
			}

			// Single pass: track width and last whitespace within remaining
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
				r, size := utf8.DecodeRuneInString(segment[pos:])
				rw := runewidth.RuneWidth(r)

				if width+rw > remaining {
					exceeded = true
					break
				}

				if r == ' ' || r == '\t' {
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
				// Found whitespace - break there (preferred)
				part := segment[:lastSpacePos+1] // include the space
				sgr.renderStyled(&lineBuilder, style, part)
				lineWidth += lastSpaceWidth
				segment = segment[lastSpaceBytePos:]
				flushLine()
			case lineWidth > 0:
				// No whitespace found and we're mid-line - flush and retry with full width
				flushLine()
				// Don't consume segment, let next iteration try with full line width
			case width > 0:
				// No whitespace, at line start, but we measured some chars that fit
				// Break at character boundary as last resort
				sgr.renderStyled(&lineBuilder, style, segment[:pos])
				lineWidth += width
				segment = segment[pos:]
				flushLine()
			default:
				// Nothing visible fits: write the next rune with the zero-width
				// bytes around it, so no row holds only escapes.
				r, size := utf8.DecodeRuneInString(segment[pos:])
				end := pos + size
				for end < len(segment) && segment[end] == '\x1b' {
					end, _ = scanAnsiSequence(segment, end)
				}
				sgr.renderStyled(&lineBuilder, style, segment[:end])
				lineWidth += runewidth.RuneWidth(r)
				segment = segment[end:]
				flushLine()
			}
		}
	}

	for _, tok := range tokens {
		text := tok.text

		// Process text, splitting by newlines and handling tabs
		start := 0
		for i := range len(text) {
			if text[i] == '\n' {
				// Render text before newline
				if i > start {
					segment := text[start:i]
					segment = expandTabs(segment, lineWidth)
					writeCodeSegmentsWithAutoLinks(segment, tok.style, &lineBuilder, writeSegmentWrapped)
				}
				flushLine()
				start = i + 1
			}
		}
		// Render remaining text
		if start < len(text) {
			segment := text[start:]
			segment = expandTabs(segment, lineWidth)
			writeCodeSegmentsWithAutoLinks(segment, tok.style, &lineBuilder, writeSegmentWrapped)
		}
	}

	// Flush remaining content
	if lineBuilder.Len() > 0 {
		flushLine()
	}

	// Render empty line at the bottom (use pre-computed padding)
	p.out.WriteString(indent)
	bgStyle.renderTo(&p.out, fullWidthPad)
	p.out.WriteByte('\n')

	p.out.WriteByte('\n')
}

func (p *parser) wrapText(text string, width int) string {
	return wrapText(text, width)
}
