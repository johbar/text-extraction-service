package pdf

import (
	_ "embed"
	"encoding/base64"
	"image"
	"image/draw"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/vector"
	"golang.org/x/text/unicode/norm"
)

// Go port of the Apache-2.0 glyph recovery code in pdf-text-extractor.
// See LICENSE-glyph-recovery.txt for the upstream license.
// Reference features from pdf-text-extractor (see GLYPH_RECOVERY.md and
// BuildGlyphTemplates / BuildAccentTemplates there for provenance).
//
//go:embed glyphs.tsv
var glyphData string

//go:embed accents.tsv
var accentData string

type recognition struct {
	text      string
	candidate string // requires neighboring glyphs in drawing order
}

type features struct {
	width, height, bottom, advance, contours int
	ink                                      [64]byte
}
type glyphTemplate struct {
	text string
	features
}

func readTemplates(data string) []glyphTemplate {
	var out []glyphTemplate
	for line := range strings.Lines(data) {
		fields := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
		t := glyphTemplate{text: fields[0]}
		for i, p := range []*int{&t.width, &t.height, &t.bottom, &t.advance, &t.contours} {
			v, err := strconv.Atoi(fields[i+1])
			if err != nil {
				panic(err)
			}
			*p = v
		}
		ink, err := base64.StdEncoding.DecodeString(fields[6])
		if err != nil || len(ink) != len(t.ink) {
			panic("invalid glyph template")
		}
		copy(t.ink[:], ink)
		out = append(out, t)
	}
	return out
}

var glyphTemplates = sync.OnceValue(func() []glyphTemplate { return readTemplates(glyphData) })
var accentTemplates = sync.OnceValues(func() (bases, marks []glyphTemplate) {
	for _, t := range readTemplates(accentData) {
		r, _ := utf8.DecodeRuneInString(t.text)
		if unicode.IsLetter(r) {
			bases = append(bases, t)
		} else if unicode.Is(unicode.Mn, r) {
			marks = append(marks, t)
		}
	}
	return
})

const (
	maxDistance = 0.19
	minMargin   = 0.02
	glyphSize   = 48
)

type glyphMatch struct {
	best, second     string
	distance, margin float64
}

func (m glyphMatch) accepted() string {
	if m.distance <= maxDistance && m.margin >= minMargin {
		return m.best
	}
	return ""
}

func (a *features) distance(b *features) float64 {
	diff, total := 0, 0
	for i, x := range a.ink {
		y := b.ink[i]
		diff += int(max(x, y) - min(x, y))
		total += int(x) + int(y)
	}
	metrics := math.Abs(float64(a.width-b.width)) + math.Abs(float64(a.height-b.height)) +
		math.Abs(float64(a.bottom-b.bottom)) + math.Abs(float64(a.advance-b.advance))
	d := float64(diff)/float64(total) + metrics/1000
	if a.contours != b.contours {
		d += .12
	}
	return d
}

func nearest(f features, templates []glyphTemplate) glyphMatch {
	m := glyphMatch{distance: math.Inf(1)}
	second := math.Inf(1)
	for i := range templates {
		t := &templates[i]
		d := f.distance(&t.features)
		if d < m.distance {
			if t.text != m.best {
				second, m.second = m.distance, m.best
			}
			m.distance, m.best = d, t.text
		} else if t.text != m.best && d < second {
			second, m.second = d, t.text
		}
	}
	m.margin = second - m.distance
	return m
}

// sfnt coordinates are y-down, at 1000 pixels per em in 26.6 fixed point.
// Normalize each axis separately, retaining the original metrics for scoring.
func describeGlyph(path sfnt.Segments, advance int) (features, bool) {
	box := path.Bounds()
	size := box.Max.Sub(box.Min)
	if box.Empty() || size.X > 2000*64 || size.Y > 2000*64 || advance < 0 || advance > 2000 {
		return features{}, false
	}
	f := features{width: size.X.Round(), height: size.Y.Round(), bottom: (-box.Max.Y).Round(), advance: advance}
	z := vector.NewRasterizer(glyphSize, glyphSize)
	for _, s := range path {
		var x, y [3]float32
		// Align pixel centers with Java2D's integer sample positions.
		for i, p := range s.Args {
			x[i] = float32(p.X-box.Min.X)*glyphSize/float32(size.X) + 0.5
			y[i] = float32(p.Y-box.Min.Y)*glyphSize/float32(size.Y) + 0.5
		}
		switch s.Op {
		case sfnt.SegmentOpMoveTo:
			z.MoveTo(x[0], y[0])
			f.contours++
		case sfnt.SegmentOpLineTo:
			z.LineTo(x[0], y[0])
		case sfnt.SegmentOpQuadTo:
			z.QuadTo(x[0], y[0], x[1], y[1])
		case sfnt.SegmentOpCubeTo:
			z.CubeTo(x[0], y[0], x[1], y[1], x[2], y[2])
		}
	}
	mask := image.NewAlpha(image.Rect(0, 0, glyphSize, glyphSize))
	z.DrawOp = draw.Src
	z.Draw(mask, mask.Bounds(), image.Opaque, image.Point{})
	total := 0
	for i, v := range mask.Pix {
		if v >= 128 {
			f.ink[i/glyphSize/6*8+i%glyphSize/6]++
			total++
		}
	}
	return f, total > 0
}

func classifyGlyph(path sfnt.Segments, advance int) recognition {
	f, ok := describeGlyph(path, advance)
	if !ok {
		return recognition{}
	}
	m := nearest(f, glyphTemplates())
	split := f.contours >= 2 && f.contours <= 6
	if text := m.accepted(); text != "" {
		if split && m.distance > 0 && text[0] >= 128 {
			orig := []rune(norm.NFD.String(text))
			if len(orig) == 2 && unicode.IsLetter(orig[0]) {
				refined := recognizeAccent(path, advance)
				if strings.HasPrefix(norm.NFD.String(refined), string(orig[0])) {
					text = refined
				}
			}
		}
		return recognition{text: text}
	}
	if m.margin < minMargin && m.distance+m.margin <= .03 && (m.best == "I" && m.second == "l" || m.best == "l" && m.second == "I") {
		return recognition{candidate: m.best}
	}
	if split {
		if v := recognizeAccent(path, advance); v != "" {
			return recognition{text: v}
		}
	}
	return punctuation(f, m)
}

func punctuation(f features, m glyphMatch) recognition {
	if f.contours != 1 || f.advance <= 0 {
		return recognition{}
	}
	w, h, c := f.width, f.height, f.bottom+f.height/2
	a := f.ink
	total := 0
	for _, v := range a {
		total += int(v)
	}
	fill := float64(total) / (glyphSize * glyphSize)
	delta := math.Abs(float64(w - h))
	switch {
	case h >= 200 && h <= 650 && delta <= float64(h)*.06 &&
		c >= 200 && c <= 450 && fill > .73 && fill < .84 &&
		max(a[0], a[7], a[56], a[63]) < 4 && a[27] == 36:
		return recognition{text: "•"}
	case m.best == "." && h >= 50 && h <= 190 && delta <= .2*float64(h) &&
		math.Abs(float64(f.bottom)) <= 30 && fill > .72 && f.advance <= 400:
		return recognition{text: "."}
	case w >= 450 && w <= 1100 && h >= 30 && h <= 120 && w >= 6*h &&
		c >= 200 && c <= 400 && fill > .95:
		if w >= 850 {
			return recognition{text: "—"}
		}
		return recognition{text: "–"}
	case w >= 180 && w <= 500 && h >= 600 && h <= 950 && math.Abs(float64(f.bottom)) <= 120 &&
		fill > .12 && fill < .53 && min(a[6], a[57], a[28]) > 12 && a[9] == 0 && a[54] == 0:
		return recognition{text: "/"}
	case w <= 225 && h >= 150 && h <= 360 && f.bottom < -50 && f.bottom+h > 50 &&
		m.distance+m.margin <= maxDistance &&
		(m.best == "," && m.second == "‚" || m.best == "‚" && m.second == ","):
		return recognition{candidate: ","}
	}
	return recognition{}
}

// Split above the body only at a clear horizontal gap. Keep nested contours
// together and ignore the mark's baseline when comparing it across cases.
func recognizeAccent(path sfnt.Segments, advance int) string {
	var contours []sfnt.Segments
	start := 0
	for i, s := range path {
		if i > 0 && s.Op == sfnt.SegmentOpMoveTo {
			contours = append(contours, path[start:i])
			start = i
		}
	}
	contours = append(contours, path[start:])
	slices.SortFunc(contours, func(a, b sfnt.Segments) int { return int(b.Bounds().Max.Y - a.Bounds().Max.Y) })
	var base, mark sfnt.Segments
	for _, p := range contours {
		if len(base) > 0 && p.Bounds().Max.Y+15*64 < base.Bounds().Min.Y {
			mark = append(mark, p...)
		} else {
			base = append(base, p...)
		}
	}
	b, m := base.Bounds(), mark.Bounds()
	centerGap := math.Abs(float64(m.Min.X+m.Max.X-b.Min.X-b.Max.X)) / 2
	if b.Empty() || m.Empty() || b.Max.Y-b.Min.Y < 350*64 || b.Max.Y < -100*64 ||
		m.Max.Y-m.Min.Y > 300*64 || m.Max.X-m.Min.X > 550*64 ||
		b.Min.Y-m.Max.Y > 200*64 || centerGap > 200*64 {
		return ""
	}
	body, ok := describeGlyph(base, advance)
	if !ok {
		return ""
	}
	best := nearest(body, glyphTemplates())
	bases, marks := accentTemplates()
	letter := best.accepted()
	if letter == "" && best.margin >= minMargin && nearest(body, bases).accepted() == best.best {
		letter = best.best
	}
	if len(letter) != 1 || !unicode.IsLetter(rune(letter[0])) {
		return ""
	}
	accent, ok := describeGlyph(mark, 0)
	if !ok {
		return ""
	}
	accent.bottom = 0
	label := nearest(accent, marks).accepted()
	if label == "" {
		return ""
	}
	text := norm.NFC.String(letter + label)
	if r, n := utf8.DecodeRuneInString(text); n == len(text) && unicode.IsLetter(r) {
		return text
	}
	return ""
}
