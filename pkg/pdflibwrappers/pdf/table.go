package pdf

import (
	"bytes"
	"math"
	"sort"
	"unicode"
	"unicode/utf8"
)

// spanGeometry lets both assembly paths inspect the same layout without
// converting arena text into strings or changing the caller's spans.
type spanGeometry[T any] struct {
	x, y, endX func(T) float64
	cell       func(T) gridCell
}

// Compute gutters before separating tables. Removing a full-width header
// from the sample can turn the gaps between numeric columns into apparent
// article gutters. Both span representations use this same layout pass.
func (g spanGeometry[T]) writeVisualBlocks(buf *bytes.Buffer, source []T, lineThresh float64, write func([]T, bool)) {
	order := visualOrder(len(source),
		func(i int) float64 { return g.y(source[i]) },
		func(i int) float64 { return g.x(source[i]) }, lineThresh)
	sorted := make([]T, len(source))
	for dst, src := range order {
		sorted[dst] = source[src]
	}
	ranges := splitRowRanges(len(sorted), func(i int) float64 { return g.y(sorted[i]) }, lineThresh)
	avg := lineThresh * 2
	minX, maxX := math.Inf(1), math.Inf(-1)
	var rows []rowSpans
	var bounds []float64
	if len(ranges) >= minRowsForColumnDetection {
		rows = make([]rowSpans, len(ranges))
		for i, rr := range ranges {
			line := sorted[rr[0]:rr[1]]
			row := rowSpans{xs: make([]float64, len(line)), endXs: make([]float64, len(line))}
			for j, sp := range line {
				row.xs[j], row.endXs[j] = g.x(sp), g.endX(sp)
				minX = min(minX, row.xs[j])
				maxX = max(maxX, row.endXs[j])
			}
			rows[i] = row
		}
		bounds = gutterMidpoints(detectColumnGutters(rows, minX, maxX, avg))
	}

	needSep := false
	emit := func(block []T, cell bool) {
		if len(block) == 0 {
			return
		}
		if needSep {
			buf.WriteByte('\n')
		}
		write(block, cell)
		needSep = true
	}

	// Without gutters, leave ordinary text in one contiguous slice so
	// assembly can still recognise hyphenated wraps across baselines.
	columns := make([][]T, len(bounds)+1)
	start := 0
	flush := func(end int) {
		if len(bounds) == 0 {
			emit(sorted[start:end], false)
			return
		}
		for i, col := range columns {
			emit(col, false)
			columns[i] = columns[i][:0]
		}
	}

	for i := 0; i < len(ranges); i++ {
		lo, hi := ranges[i][0], ranges[i][1]
		height := g.gridHeight(sorted, ranges[i:])
		ruled := height > 0
		if !ruled && i+1 < len(ranges) {
			height = g.wrappedTableRow(sorted, order, ranges[i:], lineThresh)
		}
		if height > 0 {
			flush(lo)
			i += height - 1
			start = ranges[i][1]
			if ruled && height > 1 {
				g.writeCells(sorted[lo:start], emit)
			} else if ruled {
				emit(sorted[lo:hi], false)
			} else {
				first := order[lo]
				emit(source[first:first+start-lo], false)
			}
			continue
		}
		if len(bounds) == 0 {
			continue
		}
		row := rows[i]
		full, _ := rowIsFullWidth(row, bounds, minX, maxX, avg)
		if full {
			flush(lo)
			emit(sorted[lo:hi], false)
			continue
		}
		if i > 0 && startsColumnEntry(row, bounds, g.y(sorted[ranges[i-1][0]])-g.y(sorted[lo]), avg) {
			flush(lo)
		}
		// Split simultaneous lines in different columns only at large gaps.
		group := 0
		for j := 1; j <= len(row.xs); j++ {
			if j == len(row.xs) || row.xs[j]-row.endXs[j-1] > avg {
				c := bandIndex(bounds, row.xs[group])
				columns[c] = append(columns[c], sorted[lo+group:lo+j]...)
				group = j
			}
		}
	}
	flush(len(sorted))
}

// Only override the reading order when at least two occupied cells account
// for complete physical lines. A single baseline stays on one output line.
func (g spanGeometry[T]) gridHeight(s []T, rows [][2]int) int {
	start := rows[0][0]
	first := g.cell(s[start])
	// Never reconsider a suffix of a band that failed validation.
	if first.band == 0 || (start > 0 && g.cell(s[start-1]).band == first.band) {
		return 0
	}
	height := 0
	multiple := false
	for _, row := range rows {
		if g.cell(s[row[0]]).band != first.band {
			break
		}
		for _, sp := range s[row[0]:row[1]] {
			cell := g.cell(sp)
			if cell.band != first.band {
				return 0
			}
			multiple = multiple || cell.column != first.column
		}
		height++
	}
	if !multiple {
		return 0
	}
	return height
}

func (g spanGeometry[T]) writeCells(block []T, emit func([]T, bool)) {
	// Stable grouping preserves the visual order inside each cell.
	sort.SliceStable(block, func(i, j int) bool { return g.cell(block[i]).column < g.cell(block[j]).column })
	start := 0
	for i := 1; i <= len(block); i++ {
		if i == len(block) || g.cell(block[i]) != g.cell(block[start]) {
			emit(block[start:i], true)
			start = i
		}
	}
}

// wrappedTableRow returns the number of physical lines occupied by a
// wrapped cell and its neighbouring values, or zero when uncertain.
func (g spanGeometry[T]) wrappedTableRow(s []T, order []int, rows [][2]int, tol float64) int {
	top, next := rows[0], rows[1]
	const minColumns = 3
	if top[1]-top[0] <= minColumns || next[1]-next[0] <= minColumns || tol <= 0 {
		return 0
	}
	// The first missing source span on the top line must be the start
	// of the next description line. The jump skips the remaining wraps.
	first := top[0]
	split := first + 1
	for split < top[1] && order[split] == order[split-1]+1 {
		split++
	}
	if top[1]-split < minColumns || order[next[0]] != order[split-1]+1 || order[split] <= order[next[0]] {
		return 0
	}

	// Validate two consecutive source runs, never crossing another cell
	// or a row boundary. Only then is it safe to use a slice of the source.
	left, right := order[first], order[split]
	maxLeft, minRight := math.Inf(-1), math.Inf(1)
	for i, row := range rows {
		// tol is half the mean font size. Allow up to two em between lines.
		if i > 0 && g.y(s[rows[i-1][0]])-g.y(s[row[0]]) > 4*tol {
			return 0
		}
		j := row[0]
		for j < row[1] && left < order[split] && order[j] == left {
			if j == row[0] && math.Abs(g.x(s[j])-g.x(s[first])) > tol {
				return 0
			}
			maxLeft = max(maxLeft, g.endX(s[j]))
			left++
			j++
		}
		if i == 1 && g.alignedColumns(s, split, top[1], j, row[1], tol) < minColumns {
			return 0
		}
		for ; j < row[1]; j++ {
			if order[j] != right {
				return 0
			}
			minRight = min(minRight, g.x(s[j]))
			right++
		}
		if minRight < maxLeft {
			return 0
		}
		if left == order[split] {
			return i + 1
		}
	}
	return 0
}

// Right-aligned values can have very different widths. Count only separate
// cells, so kerned text or a justified paragraph won't match. Each value
// region follows a description, hence a-1 and b-1 are valid for its first cell.
func (g spanGeometry[T]) alignedColumns(s []T, a, endA, b, endB int, tol float64) int {
	matches := 0
	for a < endA && b < endB {
		delta := g.endX(s[a]) - g.endX(s[b])
		switch {
		case delta > tol:
			b++
		case delta < -tol:
			a++
		default:
			if g.x(s[a])-g.endX(s[a-1]) > tol && g.x(s[b])-g.endX(s[b-1]) > tol {
				matches++
			}
			a++
			b++
		}
	}
	return matches
}

// In a closed cell, ordinary wraps become spaces. Leave hyphenated line
// breaks intact for downstream dehyphenation. Return the new space state.
func writeLineBreak(buf *bytes.Buffer, cell, lastSpace bool) bool {
	if cell {
		last, _ := utf8.DecodeLastRune(bytes.TrimRight(buf.Bytes(), " "))
		if !unicode.Is(unicode.Hyphen, last) {
			if !lastSpace {
				buf.WriteByte(' ')
			}
			return true
		}
	}
	buf.WriteByte('\n')
	return false
}
