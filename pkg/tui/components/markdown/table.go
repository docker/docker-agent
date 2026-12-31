package markdown

import (
	"cmp"
	"slices"
	"strings"
)

// tableCell holds pre-rendered cell data to avoid re-rendering
type tableCell struct {
	rendered    string // rendered with inline styles
	width       int    // visual width (excluding ANSI codes)
	longestWord int    // width of longest single word (for minimum column width)
}

// tableLayout holds the computed table layout parameters
type tableLayout struct {
	colWidths  []int  // width for each column
	sepWidth   int    // visual width of column separator (1 or 3)
	sep        string // separator string (" │ " or "│")
	dividerSep string // divider join string ("─┼─" or "┼")
	needsWrap  bool   // whether cells need wrapping
}

// computeTableLayout calculates viewport-fit column widths using proportional distribution.
// It returns the column widths and separator configuration that fit within viewportWidth.
func computeTableLayout(desired, headerWidths []int, viewportWidth int) tableLayout {
	numCols := len(desired)
	if numCols == 0 {
		return tableLayout{}
	}

	// Standard separator: " │ " (width 3), divider: "─┼─" (width 3)
	// Compact separator: "│" (width 1), divider: "┼" (width 1)
	const (
		wideSepWidth    = 3
		compactSepWidth = 1
	)

	// Calculate total natural width with wide separators
	totalDesired := 0
	for _, w := range desired {
		totalDesired += w
	}
	totalWithWideSep := totalDesired + (numCols-1)*wideSepWidth

	// Fast path: table fits with natural widths
	if totalWithWideSep <= viewportWidth {
		colWidths := make([]int, numCols)
		copy(colWidths, desired)
		return tableLayout{
			colWidths:  colWidths,
			sepWidth:   wideSepWidth,
			sep:        " │ ",
			dividerSep: "─┼─",
			needsWrap:  false,
		}
	}

	// Try with wide separators first
	sepWidth := wideSepWidth
	sep := " │ "
	dividerSep := "─┼─"
	availableForCells := viewportWidth - (numCols-1)*sepWidth

	// If wide separators don't leave enough room, try compact
	minColWidth := 1
	if availableForCells < numCols*minColWidth {
		sepWidth = compactSepWidth
		sep = "│"
		dividerSep = "┼"
		availableForCells = viewportWidth - (numCols-1)*sepWidth
	}

	// If even compact mode can't fit, use minimal widths
	if availableForCells < numCols*minColWidth {
		availableForCells = numCols * minColWidth
	}

	colWidths := distributeWidth(desired, headerWidths, availableForCells)

	return tableLayout{
		colWidths:  colWidths,
		sepWidth:   sepWidth,
		sep:        sep,
		dividerSep: dividerSep,
		needsWrap:  true,
	}
}

// distributeWidth distributes available width proportionally to desired widths.
// Columns that need less than their proportional share keep their desired width,
// and the excess is redistributed to columns that need more.
// minWidths specifies the minimum width for each column (e.g., longest word).
func distributeWidth(desired, minWidths []int, available int) []int {
	numCols := len(desired)
	if numCols == 0 {
		return nil
	}

	colWidths := make([]int, numCols)

	// Calculate total desired width
	totalDesired := 0
	for _, w := range desired {
		totalDesired += w
	}

	// If we have enough space for everything, use desired widths
	if totalDesired <= available {
		copy(colWidths, desired)
		return colWidths
	}

	// Start with minimum widths (longest word in column), capped at desired
	remaining := available
	for i, d := range desired {
		minW := 1
		if i < len(minWidths) && minWidths[i] > minW {
			minW = minWidths[i]
		}
		colWidths[i] = min(d, minW)
		remaining -= colWidths[i]
	}

	// Distribute remaining width proportionally to columns that still need more
	for remaining > 0 {
		// Find columns that can still grow
		totalNeed := 0
		for i, d := range desired {
			if colWidths[i] < d {
				totalNeed += d - colWidths[i]
			}
		}
		if totalNeed == 0 {
			break
		}

		// Distribute proportionally using largest remainder method
		distributed := 0
		remainders := make([]struct {
			idx       int
			remainder float64
		}, 0, numCols)

		for i, d := range desired {
			need := d - colWidths[i]
			if need <= 0 {
				continue
			}
			// Proportional share of remaining width
			share := float64(remaining) * float64(need) / float64(totalNeed)
			intPart := int(share)
			fracPart := share - float64(intPart)

			// Cap at what the column actually needs
			if intPart > need {
				intPart = need
			}
			colWidths[i] += intPart
			distributed += intPart

			// Track remainder for later distribution
			if colWidths[i] < d {
				remainders = append(remainders, struct {
					idx       int
					remainder float64
				}{i, fracPart})
			}
		}

		remaining -= distributed

		// Distribute leftover 1-by-1 to columns with largest remainders
		// Sort by remainder descending
		slices.SortFunc(remainders, func(a, b struct {
			idx       int
			remainder float64
		},
		) int {
			return cmp.Compare(b.remainder, a.remainder) // descending order
		})

		for _, r := range remainders {
			if remaining <= 0 {
				break
			}
			if colWidths[r.idx] < desired[r.idx] {
				colWidths[r.idx]++
				remaining--
			}
		}
	}

	// Ensure minimum of 1 for all columns
	for i := range colWidths {
		if colWidths[i] < 1 {
			colWidths[i] = 1
		}
	}

	return colWidths
}

// buildTableBlankRow builds a blank row with column separators for visual separation
func buildTableBlankRow(colWidths []int, styledSep string) string {
	var b strings.Builder
	for i, w := range colWidths {
		b.WriteString(spaces(w))
		if i < len(colWidths)-1 {
			b.WriteString(styledSep)
		}
	}
	return b.String()
}
