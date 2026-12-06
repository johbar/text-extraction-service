package pdf

import (
	"os"
	"strings"
	"testing"
)

// TestSpansToStringCollapsesSpaceRuns verifies that runs of ASCII spaces are
// collapsed to one, matching how PDFium normalizes extracted text. PDF
// producers often emit the same word space more than once (e.g. once inside a
// text run and again as a standalone space glyph), and without this every
// duplicate becomes a visible double space.
func TestSpansToStringCollapsesSpaceRuns(t *testing.T) {
	cases := []struct {
		name  string
		spans []TextSpan
		want  string
	}{
		{
			name:  "within one span",
			spans: []TextSpan{{Text: "a  b", X: 72, Y: 700, EndX: 90, FontSize: 12}},
			want:  "a b",
		},
		{
			name: "across spans",
			spans: []TextSpan{
				{Text: "a  ", X: 72, Y: 700, EndX: 90, FontSize: 12},
				{Text: "  b", X: 90, Y: 700, EndX: 110, FontSize: 12},
			},
			want: "a b",
		},
		{
			name:  "leading and trailing",
			spans: []TextSpan{{Text: "   a   ", X: 72, Y: 700, EndX: 100, FontSize: 12}},
			want:  " a ",
		},
		{
			name: "word gap after trailing space is not doubled",
			spans: []TextSpan{
				{Text: "a ", X: 72, Y: 700, EndX: 81, FontSize: 12},
				{Text: "b", X: 100, Y: 700, EndX: 107, FontSize: 12},
			},
			want: "a b",
		},
		{
			name: "word gap before leading space is not doubled",
			spans: []TextSpan{
				{Text: "a", X: 72, Y: 700, EndX: 79, FontSize: 12},
				{Text: " b", X: 100, Y: 700, EndX: 110, FontSize: 12},
			},
			want: "a b",
		},
		{
			name:  "non-breaking spaces are content",
			spans: []TextSpan{{Text: "a\u00a0\u00a0b", X: 72, Y: 700, EndX: 90, FontSize: 12}},
			want:  "a\u00a0\u00a0b",
		},
	}

	for _, tc := range cases {
		tc := tc
		for _, preserveOrder := range []bool{false, true} {
			preserveOrder := preserveOrder
			t.Run(tc.name, func(t *testing.T) {
				got := spansToString(tc.spans, preserveOrder)
				if got != tc.want {
					t.Errorf("preserveOrder=%v: got %q, want %q", preserveOrder, got, tc.want)
				}
			})
		}
	}
}

// TestSpansToStringDropsOverprintedWhitespace reproduces the reading-order bug
// where a standalone space span is fully contained in the previous visible
// run's advance box. Structure-tree ordering can place such a duplicate after
// the whole run even though the whitespace it overprints is in the middle of
// it, which used to split "können" into "kön nen".
func TestSpansToStringDropsOverprintedWhitespace(t *testing.T) {
	spans := []TextSpan{
		{Text: "Geschäftsordnung, kön", X: 225.217, Y: 275.764, EndX: 268.175, FontSize: 10.56},
		{Text: " ", X: 248.875, Y: 275.764, EndX: 252.233, FontSize: 10.56},
		{Text: "nen", X: 268.052, Y: 275.764, EndX: 278.021, FontSize: 10.56},
	}
	for _, preserveOrder := range []bool{false, true} {
		got := spansToString(spans, preserveOrder)
		if got != "Geschäftsordnung, können" {
			t.Errorf("preserveOrder=%v: got %q, want %q", preserveOrder, got, "Geschäftsordnung, können")
		}
	}
}

// TestSpansToStringKeepsStandaloneWordSpace verifies the overprint filter does
// not remove a genuine standalone space between two runs: such a space starts
// at the previous run's EndX and extends past it, so it is not contained.
func TestSpansToStringKeepsStandaloneWordSpace(t *testing.T) {
	spans := []TextSpan{
		{Text: "Hello", X: 72, Y: 700, EndX: 108, FontSize: 12},
		{Text: " ", X: 108, Y: 700, EndX: 111, FontSize: 12},
		{Text: "World", X: 111, Y: 700, EndX: 150, FontSize: 12},
	}
	for _, preserveOrder := range []bool{false, true} {
		got := spansToString(spans, preserveOrder)
		if got != "Hello World" {
			t.Errorf("preserveOrder=%v: got %q, want %q", preserveOrder, got, "Hello World")
		}
	}
}

// TestExtractStringNoOverprintedWhitespace is the regression test on the real
// fixture that exposed the bug: the page draws word spaces twice in an
// invisible overlay, so raw extraction used to contain doubled spaces and
// split words such as "kön nen" and "i hren".
func TestExtractStringNoOverprintedWhitespace(t *testing.T) {
	data, err := os.ReadFile("../testdata/2000001.pdf")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := OpenBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	defer doc.Close()
	pg, err := doc.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	opts := ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
	got, err := pg.ExtractString(opts)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "  ") {
		t.Errorf("extracted text contains doubled spaces: %q", excerptAround(got, "  "))
	}
	for _, split := range []string{"kön nen", "i hren", "i n S"} {
		if strings.Contains(got, split) {
			t.Errorf("word split across spans: %q", excerptAround(got, split))
		}
	}
	for _, joined := range []string{"können", "ihren"} {
		if !strings.Contains(got, joined) {
			t.Errorf("expected joined word %q in extracted text", joined)
		}
	}

	// The span-based assembly path must agree byte-for-byte with the
	// streaming/arena path ExtractString uses.
	spans, err := pg.ExtractText(opts)
	if err != nil {
		t.Fatal(err)
	}
	preserve, err := pg.ContentStreamOrdered()
	if err != nil {
		t.Fatal(err)
	}
	if fromSpans := SpansToString(spans, preserve); fromSpans != got {
		t.Errorf("span assembly differs from ExtractString:\nspans: %q\nstring: %q", fromSpans, got)
	}
}

func excerptAround(s, sub string) string {
	i := strings.Index(s, sub)
	if i < 0 {
		return s
	}
	start := i - 40
	if start < 0 {
		start = 0
	}
	end := min(i + len(sub) + 40, len(s))
	return s[start:end]
}
