package ui

import "github.com/charmbracelet/x/ansi"

// frameRow is a rendered row identified by its transcript block and text.
// Formatting is ignored: it can change as markdown wraps.
type frameRow struct {
	block int
	text  string
}

func blockAt(blocks []int, row int) int {
	if row < len(blocks) {
		return blocks[row]
	}
	return -1
}

func frameRows(lines []string, blocks []int, from, to int) []frameRow {
	rows := make([]frameRow, 0, to-from)
	for i := from; i < to; i++ {
		rows = append(rows, frameRow{block: blockAt(blocks, i), text: ansi.Strip(lines[i])})
	}
	return rows
}

// archivedRows maps each row of next to the row of prev showing the same text
// in the same block, or -1 for a new or changed row. Rows are only aligned
// within their block, and the alignment is an exact longest common
// subsequence, so unchanged rows are never reported as changed.
func archivedRows(prev, next []frameRow) []int {
	matched := make([]int, len(next))
	for i := range matched {
		matched[i] = -1
	}
	prevRuns := map[int][2]int{}
	for start := 0; start < len(prev); {
		end := runEnd(prev, start)
		if _, ok := prevRuns[prev[start].block]; !ok {
			prevRuns[prev[start].block] = [2]int{start, end}
		}
		start = end
	}
	for start := 0; start < len(next); {
		end := runEnd(next, start)
		if run, ok := prevRuns[next[start].block]; ok {
			alignRows(prev, next, run[0], run[1], start, end, matched)
		}
		start = end
	}
	return matched
}

func runEnd(rows []frameRow, start int) int {
	end := start + 1
	for end < len(rows) && rows[end].block == rows[start].block {
		end++
	}
	return end
}

// alignRows matches prev[a0:a1] against next[b0:b1] with Hirschberg's
// algorithm: exact, in linear space.
func alignRows(prev, next []frameRow, a0, a1, b0, b1 int, matched []int) {
	for a0 < a1 && b0 < b1 && prev[a0].text == next[b0].text {
		matched[b0] = a0
		a0, b0 = a0+1, b0+1
	}
	for a0 < a1 && b0 < b1 && prev[a1-1].text == next[b1-1].text {
		a1, b1 = a1-1, b1-1
		matched[b1] = a1
	}
	if a0 == a1 || b0 == b1 {
		return
	}
	if a1-a0 == 1 {
		for j := b0; j < b1; j++ {
			if next[j].text == prev[a0].text {
				matched[j] = a0
				return
			}
		}
		return
	}
	mid := (a0 + a1) / 2
	n := b1 - b0
	forward := lcsLengths(mid-a0, n, func(i, j int) bool { return prev[a0+i].text == next[b0+j].text })
	backward := lcsLengths(a1-mid, n, func(i, j int) bool { return prev[a1-1-i].text == next[b1-1-j].text })
	split, best := 0, -1
	for k := 0; k <= n; k++ {
		if l := forward[k] + backward[n-k]; l > best {
			split, best = k, l
		}
	}
	alignRows(prev, next, a0, mid, b0, b0+split, matched)
	alignRows(prev, next, mid, a1, b0+split, b1, matched)
}

// lcsLengths returns, for each j in 0..n, the length of the longest common
// subsequence of the first m rows of a and the first j rows of b.
func lcsLengths(m, n int, eq func(i, j int) bool) []int {
	last, cur := make([]int, n+1), make([]int, n+1)
	for i := range m {
		for j := 1; j <= n; j++ {
			if eq(i, j-1) {
				cur[j] = last[j-1] + 1
			} else {
				cur[j] = max(last[j], cur[j-1])
			}
		}
		last, cur = cur, last
	}
	return last
}
