package pdf

import (
	"math"
	"unicode"
	"unicode/utf8"
)

type glyphPosition struct {
	font                         *Font
	text                         string
	x, y, endX, endY, em, dx, dy float64
}

func (e *extractor) position(r recognition, width float64) glyphPosition {
	m := matMul(e.ts.tm, e.gs.ctm)
	x, y := e.textOrigin()
	scale := math.Hypot(m[0], m[1])
	if scale == 0 {
		return glyphPosition{font: e.ts.font, text: r.text + r.candidate}
	}
	text := r.text
	if r.candidate != "" {
		text = r.candidate
	}
	return glyphPosition{font: e.ts.font, text: text, x: x, y: y, endX: x + width*m[0], endY: y + width*m[1],
		em: math.Abs(e.ts.fontSize) * math.Hypot(m[2], m[3]), dx: m[0] / scale, dy: m[1] / scale}
}

func adjacent(a, b glyphPosition, comma bool) bool {
	em := min(a.em, b.em)
	if em <= 0 || a.dx*b.dx+a.dy*b.dy < .99999 {
		return false
	}
	if a.font != b.font && (!comma || math.Abs(a.em-b.em) > .05*em) {
		return false
	}
	x, y := b.x-a.endX, b.y-a.endY
	return math.Abs(x*a.dy-y*a.dx) <= .05*em && math.Abs(x*a.dx+y*a.dy) <= .12*em
}

func contextualGlyph(left, p, right glyphPosition) string {
	comma := p.text == ","
	prev, next := rune(-1), rune(-1)
	if left.text != "" && adjacent(left, p, comma) {
		prev, _ = utf8.DecodeLastRuneInString(left.text)
	}
	if right.text != "" && adjacent(p, right, comma) {
		next, _ = utf8.DecodeRuneInString(right.text)
	}
	alnum := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	if comma {
		if alnum(prev) && (next == -1 || unicode.IsSpace(next) || unicode.IsDigit(prev) && unicode.IsDigit(next)) {
			return ","
		}
		return ""
	}
	if unicode.IsLower(prev) && (unicode.IsLower(next) || p.text == "l" && !alnum(next)) {
		return "l"
	}
	if p.text == "I" && (!alnum(prev) || prev == 'I') && (next == ':' || next == 'I' || next == 'V' || next == 'X') {
		return "I"
	}
	return ""
}

func (e *extractor) resolveCandidate(right glyphPosition) string {
	p := e.pending
	p.text = contextualGlyph(e.previous, p, right)
	e.previous = p
	e.pending = glyphPosition{}
	return p.text
}

// Across strings the reserved byte is always the last byte in the last
// span. Resolve it before appending any new span or deduplicating the block.
func (e *extractor) finishCandidate(right glyphPosition) {
	text := e.resolveCandidate(right)
	if e.streaming {
		last := len(e.meta) - 1
		e.arena = append(e.arena[:len(e.arena)-1], text...)
		if text == "" {
			e.meta[last].length--
			if e.meta[last].length == 0 {
				e.meta = e.meta[:last]
			}
		}
	} else {
		last := len(e.spans) - 1
		old := e.spans[last].Text
		e.spans[last].Text = old[:len(old)-1] + text
		if e.spans[last].Text == "" {
			e.spans = e.spans[:last]
		}
	}
}

func (e *extractor) endGlyphContext() {
	if e.pending.font != nil {
		e.finishCandidate(glyphPosition{})
	}
	e.previous = glyphPosition{}
}
