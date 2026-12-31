package pdf

import (
	"strings"
	"testing"
)

func checkGridText(t *testing.T, content, want string) {
	t.Helper()
	pg := buildMinimalPage()
	pg.content = []byte(content)
	pg.loaded = true
	got, err := pg.ExtractString()
	if err != nil || got != want {
		t.Errorf("ExtractString = %q, %v, want %q", got, err, want)
	}
	var b strings.Builder
	if n, err := pg.WriteText(&b); err != nil || n != int64(len(want)) || b.String() != want {
		t.Errorf("WriteText = %q, %v, want %q", b.String(), err, want)
	}
	spans, err := pg.ExtractText()
	if err != nil {
		t.Fatal(err)
	}
	ordered, err := pg.ContentStreamOrdered()
	if err != nil {
		t.Fatal(err)
	}
	if got := SpansToString(spans, ordered); got != want {
		t.Errorf("SpansToString = %q, want %q", got, want)
	}
}

// Like page 151 of 2001000.pdf, the right side has a heading over two
// columns. Its children are drawn in reverse order. Rule segments come
// after the text in a different coordinate system, including a Y flip.
func TestNestedRuledHeader(t *testing.T) {
	checkGridText(t, `
	BT /F1 8 Tf
	1 0 0 1 24 670 Tm (Entgelt-) Tj
	1 0 0 1 24 660 Tm (gruppen) Tj
	1 0 0 1 112 688 Tm (Changes) Tj
	1 0 0 1 190 670 Tm (New) Tj
	1 0 0 1 190 660 Tm (value) Tj
	1 0 0 1 110 670 Tm (Old) Tj
	1 0 0 1 110 660 Tm (value) Tj
	1 0 0 1 24 630 Tm (Body) Tj
	1 0 0 1 24 720 Tm (Title) Tj ET
	q 1 0 0 -1 20 700 cm
	0 0 m 240 0 l 240 50 l 120 50 l S
	120.2 50 m 0 50 l 0 0 l S
	80 0 m 80 50 l S
	80 20 m 240 20 l S
	160 20 m 160 50 l S Q`,
		"Title\nEntgelt-\ngruppen\nChanges\nOld value\nNew value\nBody")
}

func TestRuledHeaderRequiresPaintedBorders(t *testing.T) {
	const text = ` BT /F1 8 Tf 10 80 Td (Left) Tj 0 -10 Td (label) Tj
	100 10 Td (Right) Tj 0 -10 Td (label) Tj ET `
	const grid = "0 60 200 40 re 100 60 m 100 100 l "
	const visual = "Left Right\nlabel label"
	checkGridText(t, grid+"S"+text, "Left label\nRight label")
	checkGridText(t, grid+"W* n"+text+" 0 10 m 200 10 l S", visual)
	checkGridText(t, grid+"f"+text, visual)
	checkGridText(t, "0 60 200 40 re S 100 60 m 100 78 l S"+text, visual)
	checkGridText(t, grid+"S /P BMC"+text+"EMC", "Left\nlabel\nRight\nlabel")
}

// An outer frame and vertical dividers can cover many records, as on
// page 28. Drawing the next record from the left must preserve the rows.
func TestGridBodyWithoutHorizontalDividers(t *testing.T) {
	checkGridText(t, `
	0 0 300 80 re 100 0 m 100 80 l 200 0 m 200 80 l S
	BT /F1 8 Tf 10 60 Td (One) Tj 100 0 Td (A) Tj 100 0 Td (1) Tj
	-200 -15 Td (Two) Tj 100 0 Td (B) Tj 100 0 Td (2) Tj ET`,
		"One A 1\nTwo B 2")
}
