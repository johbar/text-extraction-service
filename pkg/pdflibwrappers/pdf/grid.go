package pdf

import (
	"math"
	"sort"
)

// gridCell is page-local layout metadata. Zero means no reliable enclosure.
// A band is a row between two full-width rules and can contain nested cells.
type gridCell struct{ band, column uint16 }

type rule struct{ pos, lo, hi float64 }
type point struct{ x, y float64 }

// A clipping path often traces a border just before the real stroke.
// Keep segments provisional until a stroking operator paints the path.
type tableRules struct {
	horizontal, vertical []rule
	paintedH, paintedV   int
	start, current       point
	active               bool
}

// Bound work on pages with complex vector art. A partial grid could merge
// unrelated cells, so skip the entire page on overflow.
const maxRules = 1024

func (r *tableRules) path(op string, args []csValue, m [6]float64) {
	if len(r.horizontal)+len(r.vertical) > maxRules {
		return
	}
	transform := func(x, y float64) point {
		return point{x*m[0] + y*m[2] + m[4], x*m[1] + y*m[3] + m[5]}
	}
	switch op {
	case "m", "l", "re":
		if len(args) < 2 {
			r.active = false
			return
		}
		x, y := args[0].AsFloat(), args[1].AsFloat()
		p := transform(x, y)
		if op == "l" {
			r.line(p)
			return
		}
		r.start, r.current, r.active = p, p, true
		if op == "re" && len(args) >= 4 {
			x2, y2 := x+args[2].AsFloat(), y+args[3].AsFloat()
			r.line(transform(x2, y))
			r.line(transform(x2, y2))
			r.line(transform(x, y2))
			r.line(p)
		}
	case "h":
		r.line(r.start)
	case "c", "v", "y":
		r.active = false
	case "n", "f", "F", "f*":
		r.horizontal = r.horizontal[:r.paintedH]
		r.vertical = r.vertical[:r.paintedV]
		r.active = false
	case "s", "b", "b*":
		r.line(r.start)
		fallthrough
	case "S", "B", "B*":
		r.paintedH, r.paintedV = len(r.horizontal), len(r.vertical)
		r.active = false
	}
}

func (r *tableRules) line(p point) {
	if !r.active {
		return
	}
	q := r.current
	r.current = p
	if math.Abs(q.x-p.x) < 0.01 && math.Abs(q.y-p.y) > 1 {
		r.vertical = append(r.vertical, rule{p.x, min(p.y, q.y), max(p.y, q.y)})
	} else if math.Abs(q.y-p.y) < 0.01 && math.Abs(q.x-p.x) > 1 {
		r.horizontal = append(r.horizontal, rule{p.y, min(p.x, q.x), max(p.x, q.x)})
	}
}

// Adjacent cells often draw their own fraction of a shared edge. Allow for
// rounding and square line caps at the junctions (in PDF user units).
const ruleTolerance = 0.75

func mergeRules(lines []rule) []rule {
	sort.Slice(lines, func(i, j int) bool { return lines[i].pos < lines[j].pos })
	out := lines[:0]
	for len(lines) > 0 {
		n := 1
		for n < len(lines) && lines[n].pos-lines[0].pos <= ruleTolerance {
			n++
		}
		group := lines[:n]
		lines = lines[n:]
		sort.Slice(group, func(i, j int) bool { return group[i].lo < group[j].lo })
		current := group[0]
		for _, next := range group[1:] {
			if next.lo <= current.hi+ruleTolerance {
				current.hi = max(current.hi, next.hi)
			} else {
				out = append(out, current)
				current = next
			}
		}
		out = append(out, current)
	}
	return out
}

type gridBox struct{ left, right, bottom, top float64 }

func (l rule) covers(lo, hi float64) bool {
	return l.lo <= lo+ruleTolerance && l.hi >= hi-ruleTolerance
}

// Cut on rules that cross a whole rectangle. A line ending at a merged
// heading only becomes a divider after the heading has been separated.
func (r *tableRules) cells(b gridBox, boxes *[]gridBox, depth int) bool {
	if depth > 32 || len(*boxes) >= maxRules {
		return false
	}
	for _, h := range r.horizontal {
		if h.pos > b.bottom+ruleTolerance && h.pos < b.top-ruleTolerance && h.covers(b.left, b.right) {
			upper := b
			upper.bottom = h.pos
			b.top = h.pos
			return r.cells(upper, boxes, depth+1) && r.cells(b, boxes, depth+1)
		}
	}
	for _, v := range r.vertical {
		if v.pos > b.left+ruleTolerance && v.pos < b.right-ruleTolerance && v.covers(b.bottom, b.top) {
			left := b
			left.right = v.pos
			b.left = v.pos
			return r.cells(left, boxes, depth+1) && r.cells(b, boxes, depth+1)
		}
	}
	*boxes = append(*boxes, b)
	return true
}

func (e *extractor) markGridCells() {
	r := &e.rules
	if r.paintedV < 3 || r.paintedH < 2 || len(r.horizontal)+len(r.vertical) > maxRules {
		return
	}
	r.horizontal = mergeRules(r.horizontal[:r.paintedH])
	r.vertical = mergeRules(r.vertical[:r.paintedV])
	var boxes []gridBox
	for i, bottom := range r.horizontal {
		for _, top := range r.horizontal[i+1:] {
			if math.Abs(bottom.lo-top.lo) > ruleTolerance || math.Abs(bottom.hi-top.hi) > ruleTolerance {
				continue
			}
			b := gridBox{bottom.lo, bottom.hi, bottom.pos, top.pos}
			left, right := false, false
			for _, v := range r.vertical {
				if v.covers(b.bottom, b.top) {
					left = left || math.Abs(v.pos-b.left) <= ruleTolerance
					right = right || math.Abs(v.pos-b.right) <= ruleTolerance
				}
			}
			if left && right {
				boxes = boxes[:0]
				if r.cells(b, &boxes, 0) && len(boxes) >= 2 {
					e.assignBand(uint16(i+1), b, boxes)
				}
			}
			break
		}
	}
}

func (e *extractor) assignBand(id uint16, b gridBox, boxes []gridBox) {
	// A border may enclose a whole body with no horizontal lines between
	// records. In a flat grid, returning to a previous column on a lower
	// baseline signals the next record. Nested headings can legitimately
	// return to the left when the producer draws the next header level.
	flat := true
	for _, box := range boxes {
		if box.top != b.top || box.bottom != b.bottom {
			flat = false
			break
		}
	}
	type placement struct {
		cell   *gridCell
		column uint16
	}
	var pending []placement
	prevColumn := -1
	var prevY float64
	n := len(e.spans)
	if e.streaming {
		n = len(e.meta)
	}
	for i := 0; i < n; i++ {
		var x, end, y float64
		var cell *gridCell
		if e.streaming {
			m := &e.meta[i]
			x, end, y, cell = m.x, m.endX, m.y, &m.cell
		} else {
			s := &e.spans[i]
			x, end, y, cell = s.X, s.EndX, s.Y, &s.cell
		}
		if y <= b.bottom || y >= b.top || end <= b.left || x >= b.right {
			continue
		}
		if end < x {
			return
		}
		placed := false
		for j, box := range boxes {
			if x >= box.left-ruleTolerance && end <= box.right+ruleTolerance && y > box.bottom && y < box.top {
				if flat && j < prevColumn && y < prevY-ruleTolerance {
					return
				}
				prevColumn, prevY = j, y
				pending = append(pending, placement{cell, uint16(j + 1)})
				placed = true
				break
			}
		}
		if !placed {
			// A span straddles a proposed divider. Keep the original layout.
			return
		}
	}
	for _, p := range pending {
		*p.cell = gridCell{id, p.column}
	}
}
