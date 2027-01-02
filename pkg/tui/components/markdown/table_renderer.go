package markdown

import "strings"

type tableRenderer struct {
	styles *cachedStyles
	width  int
	inline *inlineRenderer
}

// Render parses and renders a markdown table starting at lines[0] into out.
// Returns the number of consumed lines and true on success, or (0, false) if
// lines does not start with a valid table.
func (t *tableRenderer) Render(out *strings.Builder, lines []string) (int, bool) {
	if len(lines) < 2 || !strings.Contains(lines[0], "|") {
		return 0, false
	}

	numLines := 0
	for _, line := range lines {
		if !strings.Contains(line, "|") {
			break
		}
		numLines++
	}
	if numLines < 2 {
		return 0, false
	}

	// Second line must be a separator (contains only -, |, :, and spaces).
	separator := lines[1]
	for _, c := range separator {
		if c != '-' && c != '|' && c != ':' && c != ' ' && c != '\t' {
			return 0, false
		}
	}

	rows := make([][]tableCell, 0, numLines-1)
	numCols := 0

	for i := range numLines {
		if i == 1 {
			continue
		}
		cells := t.parseAndRenderRow(lines[i])
		if len(cells) > numCols {
			numCols = len(cells)
		}
		rows = append(rows, cells)
	}

	if len(rows) == 0 || numCols == 0 {
		return 0, false
	}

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

	layout := computeTableLayout(desired, minWidths, t.width)
	colWidths := layout.colWidths

	sepLine := t.buildSeparatorLine(colWidths, layout.dividerSep)

	textStyle := t.styles.ansiText
	styledSepLine := textStyle.render(sepLine)
	styledSep := textStyle.render(layout.sep)

	if !layout.needsWrap {
		t.renderRowsFast(out, rows, colWidths, styledSep, styledSepLine)
	} else {
		t.renderRowsWrapped(out, rows, colWidths, styledSep, styledSepLine)
	}

	out.WriteByte('\n')
	return numLines, true
}

func (t *tableRenderer) buildSeparatorLine(colWidths []int, dividerSep string) string {
	numCols := len(colWidths)
	var sepBuilder strings.Builder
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

func (t *tableRenderer) renderRowsFast(out *strings.Builder, rows [][]tableCell, colWidths []int, styledSep, styledSepLine string) {
	numCols := len(colWidths)
	blankRow := buildTableBlankRow(colWidths, styledSep)

	for rowIdx, row := range rows {
		if rowIdx > 1 {
			out.WriteString(blankRow)
			out.WriteByte('\n')
		}

		for i := range numCols {
			var cell tableCell
			if i < len(row) {
				cell = row[i]
			}

			if rowIdx == 0 {
				t.styles.ansiBold.renderTo(out, cell.rendered)
			} else {
				out.WriteString(cell.rendered)
			}

			padding := colWidths[i] - cell.width
			if padding > 0 {
				out.WriteString(spaces(padding))
			}

			if i < numCols-1 {
				out.WriteString(styledSep)
			}
		}
		out.WriteByte('\n')

		if rowIdx == 0 {
			out.WriteString(styledSepLine)
			out.WriteByte('\n')
		}
	}
}

func (t *tableRenderer) renderRowsWrapped(out *strings.Builder, rows [][]tableCell, colWidths []int, styledSep, styledSepLine string) {
	numCols := len(colWidths)
	blankRow := buildTableBlankRow(colWidths, styledSep)

	for rowIdx, row := range rows {
		if rowIdx > 1 {
			out.WriteString(blankRow)
			out.WriteByte('\n')
		}

		wrappedCells := make([][]string, numCols)
		maxLines := 1

		for i := range numCols {
			var cell tableCell
			if i < len(row) {
				cell = row[i]
			}

			if cell.width <= colWidths[i] {
				wrappedCells[i] = []string{cell.rendered}
			} else {
				wrapped := wrapText(cell.rendered, colWidths[i])
				wrappedCells[i] = strings.Split(wrapped, "\n")
			}

			if len(wrappedCells[i]) > maxLines {
				maxLines = len(wrappedCells[i])
			}
		}

		for lineIdx := range maxLines {
			for colIdx := range numCols {
				var lineContent string
				if lineIdx < len(wrappedCells[colIdx]) {
					lineContent = wrappedCells[colIdx][lineIdx]
				}

				if rowIdx == 0 {
					t.styles.ansiBold.renderTo(out, lineContent)
				} else {
					out.WriteString(lineContent)
				}

				lineWidth := ansiStringWidth(lineContent)
				padding := colWidths[colIdx] - lineWidth
				if padding > 0 {
					out.WriteString(spaces(padding))
				}

				if colIdx < numCols-1 {
					out.WriteString(styledSep)
				}
			}
			out.WriteByte('\n')
		}

		if rowIdx == 0 {
			out.WriteString(styledSepLine)
			out.WriteByte('\n')
		}
	}
}

func (t *tableRenderer) parseAndRenderRow(line string) []tableCell {
	line = strings.TrimSpace(line)
	if line != "" && line[0] == '|' {
		line = line[1:]
	}
	if line != "" && line[len(line)-1] == '|' {
		line = line[:len(line)-1]
	}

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
		cellText := strings.TrimSpace(line[start:i])
		var rendered string
		var width int
		if !hasInlineMarkdown(cellText) {
			rendered = t.styles.ansiText.render(cellText)
			width = textWidth(cellText)
		} else {
			rendered, width = t.inline.RenderWithWidth(cellText)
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
