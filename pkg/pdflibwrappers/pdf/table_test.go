package pdf

import (
	"bytes"
	"testing"
)

// Reduced geometry of 2001000.pdf, page 3371. The description wraps at
// 9.6 pt, the values at 11.6 pt. The header is drawn after the table.
func TestWrappedTableDescription(t *testing.T) {
	span := func(text string, x, end, y float64) TextSpan {
		return TextSpan{Text: text, X: x, EndX: end, Y: y, FontSize: 8}
	}
	spans := []TextSpan{
		span("686 05 - V", 55, 92, 647),
		span("erstärkung von Maß-", 91.5, 165, 647),
		span("nahmen zur Förderung der Digi-", 55, 169, 637.4),
		span("talisierung", 55, 91, 627.8),
		span("-", 210, 212, 647),
		span("a)", 219, 226, 647),
		span("-", 274, 277, 647),
		span("-", 322, 325, 647),
		span("-", 563, 566, 647),
		span("b)", 219, 226, 635.4),
		span("500 000", 248, 277, 635.4),
		span("-", 322, 325, 635.4),
		span("500 000", 537, 566, 635.4),
		span("c)", 219, 226, 623.8),
		span("-", 274, 277, 623.8),
		span("Total", 55, 84, 610),
		span("Header", 55, 92, 700),
	}
	const body = "686 05 - Verstärkung von Maß-\nnahmen zur Förderung der Digi-\ntalisierung\n- a) - - -\nb) 500 000 - 500 000\nc) -\nTotal"
	const want = "Header\n" + body
	if got := SpansToString(spans, false); got != want {
		t.Errorf("span assembly = %q, want %q", got, want)
	}
	if got := SpansToString(spans, true); got != body+"\nHeader" {
		t.Errorf("preserved order = %q", got)
	}
	var arena []byte
	var meta []spanMeta
	for _, sp := range spans {
		meta = append(meta, spanMeta{start: len(arena), length: len(sp.Text), x: sp.X, y: sp.Y, endX: sp.EndX, fontSize: sp.FontSize})
		arena = append(arena, sp.Text...)
	}
	var buf bytes.Buffer
	writeAssembledArena(&buf, arena, meta, false)
	if got := buf.String(); got != want {
		t.Errorf("arena assembly = %q, want %q", got, want)
	}
}

func TestTableRowRequiresGeometryAndDrawingOrder(t *testing.T) {
	const visual = "First A B C\nSecond D E F"
	const grouped = "First\nSecond\nA B C\nD E F"
	for _, tc := range []struct {
		name   string
		change func([]TextSpan)
		want   string
	}{
		{"aligned", func([]TextSpan) {}, grouped},
		{"staggered values", func(s []TextSpan) { s[6].X += 10; s[6].EndX += 10 }, visual},
		{"different left edge", func(s []TextSpan) { s[1].X += 10 }, visual},
		{"large vertical gap", func(s []TextSpan) {
			for i := range s {
				if s[i].Y == 688 {
					s[i].Y = 650
				}
			}
		}, visual},
		{"independent rows", func(s []TextSpan) { second := s[1]; copy(s[1:4], s[2:5]); s[4] = second }, visual},
		{"values drawn out of order", func(s []TextSpan) { s[6], s[7] = s[7], s[6] }, visual},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans := []TextSpan{
				makeSpan("First", 50, 700, 10), makeSpan("Second", 50, 688, 10),
				makeSpan("A", 150, 700, 10), makeSpan("B", 200, 700, 10), makeSpan("C", 250, 700, 10),
				makeSpan("D", 150, 688, 10), makeSpan("E", 200, 688, 10), makeSpan("F", 250, 688, 10),
			}
			tc.change(spans)
			if got := SpansToString(spans, false); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
