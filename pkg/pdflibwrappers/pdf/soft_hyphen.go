package pdf

import (
	"math"
	"unicode"
	"unicode/utf8"
)

const softHyphen = "\u00ad"

// Structure-tree ActualText is only a hint. Keep the drawn '-' in the
// span until both its direct parent and its neighbours have been checked.
type pageHyphens struct {
	seen                      []uint64
	candidates                []hyphenCandidate
	active, inline, ambiguous bool
	start                     int
}

type hyphenCandidate struct {
	index, mcid int
}

func (e *extractor) beginHyphenCandidate(f mcFrame, props Dict) {
	h := &e.hyphens
	// Any nested BDC disqualifies its enclosing span. An inline marker
	// needs no tree lookup, even on an otherwise untagged page.
	_, explicit := props["ActualText"]
	h.inline = explicit && f.actualText == softHyphen
	h.active = h.inline
	h.start = e.spanCount()
	if !f.hasMCID || h.ambiguous || e.xobjDepth != 0 || e.page.dict["StructParents"] == nil {
		return
	}
	id, ok := props["MCID"].(Integer)
	if !ok || id < 0 || id >= 1_000_000 {
		return
	}
	word, bit := int(id)/64, uint64(1)<<(id%64)
	if word >= len(h.seen) {
		h.seen = append(h.seen, make([]uint64, word+1-len(h.seen))...)
	}
	if h.seen[word]&bit != 0 {
		// Reused page MCIDs make the parent association ambiguous.
		h.ambiguous = true
		return
	}
	h.seen[word] |= bit
	if !explicit && !f.hasActualText {
		h.active = true
	}
}

func (e *extractor) spanCount() int {
	if e.streaming {
		return len(e.meta)
	}
	return len(e.spans)
}

func (e *extractor) endHyphenCandidate(f mcFrame) {
	h := &e.hyphens
	h.active = false
	i := h.start
	if e.spanCount() != i+1 {
		return
	}
	if !h.inline {
		h.candidates = append(h.candidates, hyphenCandidate{i, f.mcid})
	} else if e.streaming {
		e.meta[i].discretionary = true
	} else {
		e.spans[i].discretionary = true
	}
}

// Look up the page only once, after all MCIDs have been seen. A parent
// must point back to this page and exactly one integer /K, not a subtree.
func (e *extractor) markStructureHyphens() {
	if e.hyphens.ambiguous || len(e.hyphens.candidates) == 0 {
		return
	}
	parents := e.page.structureParents()
	if len(parents) == 0 {
		return
	}
	for _, c := range e.hyphens.candidates {
		if !e.page.hasSoftHyphenParent(parents, c.mcid) {
			continue
		}
		// A duplicate text block may have been rolled back since EMC.
		i := c.index
		if e.streaming {
			if i < len(e.meta) && e.meta[i].mcid == c.mcid {
				e.meta[i].discretionary = true
			}
		} else if i < len(e.spans) && e.spans[i].mcid == c.mcid {
			e.spans[i].discretionary = true
		}
	}
}

func (pg *Page) hasSoftHyphenParent(parents Array, id int) bool {
	if id < 0 || id >= len(parents) {
		return false
	}
	elem, _ := pg.doc.structureObject(parents[id]).(Dict)
	page, ok := elem["Pg"].(Ref)
	if !ok || page != pg.ref {
		return false
	}
	k := pg.doc.structureObject(elem["K"])
	if k != Integer(id) {
		return false
	}
	at := pg.doc.structureObject(elem["ActualText"])
	return pdfStringToUnicode(at) == softHyphen
}

// Descend one branch of the ParentTree number tree, bounding cyclic input.
func (pg *Page) structureParents() Array {
	d := pg.doc
	keyObj, _ := d.DictGet(pg.dict, "StructParents")
	key, ok := keyObj.(Integer)
	if !ok || key < 0 {
		return nil
	}
	// Reuse number tree branches across pages, but keep the per-page
	// arrays and the individual structure elements out of the document cache.
	node := d.resolveToDict(d.structIndex().parentTree)
	for depth := 0; node != nil && depth < 32; depth++ {
		obj, _ := d.DictGet(node, "Nums")
		if nums, ok := obj.(Array); ok {
			for i := 0; i+1 < len(nums); i += 2 {
				if nums[i] == key {
					parents, _ := pg.doc.structureObject(nums[i+1]).(Array)
					return parents
				}
			}
			return nil
		}
		obj, _ = d.DictGet(node, "Kids")
		kids, _ := obj.(Array)
		node = nil
		for _, child := range kids {
			kid := d.resolveToDict(child)
			obj, _ := d.DictGet(kid, "Limits")
			limits, _ := obj.(Array)
			if len(limits) != 2 {
				continue
			}
			lo, loOK := limits[0].(Integer)
			hi, hiOK := limits[1].(Integer)
			if loOK && hiOK && lo <= key && key <= hi {
				node = kid
				break
			}
		}
	}
	return nil
}

func adjacentInSource(order []int, i int) bool {
	return i > 0 && i+1 < len(order) && order[i-1]+1 == order[i] && order[i]+1 == order[i+1]
}

// PDF user-space Y increases upwards. Approximate the glyph height used
// by PDFBox with the device font size since spans have no ink bounds.
func softHyphenWrap(before []byte, right, y, size, left, nextY, nextSize float64, next rune) bool {
	last, _ := utf8.DecodeLastRune(before)
	height := size * 0.6
	step := y - nextY
	return unicode.IsLetter(last) && unicode.IsLower(next) &&
		left < right-height && step >= height && step <= 3*height &&
		math.Abs(nextSize-size) <= size*0.2
}
