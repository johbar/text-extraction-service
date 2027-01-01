package pdf

import (
	"strings"
	"testing"
	"unsafe"
)

// ─── csValue packing correctness ─────────────────────────────────────────────

func TestCSValueIntRoundTrip(t *testing.T) {
	cases := []int64{0, 1, -1, 1000, -1000, 1 << 40, -(1 << 40)}
	for _, v := range cases {
		got := csValInt(v).AsFloat()
		if got != float64(v) {
			t.Errorf("csValInt(%d).AsFloat() = %v, want %v", v, got, v)
		}
	}
}

func TestCSValueRealRoundTrip(t *testing.T) {
	cases := []float64{0, 1.5, -1.5, 3.14159, -13.7, 1e10, -1e-10}
	for _, v := range cases {
		got := csValReal(v).AsFloat()
		if got != v {
			t.Errorf("csValReal(%v).AsFloat() = %v, want %v", v, got, v)
		}
	}
}

func TestCSValueAsFloatWrongKind(t *testing.T) {
	v := csValue{kind: csString, bits: packRange(0, 5)}
	if v.AsFloat() != 0 {
		t.Errorf("AsFloat() on a non-numeric csValue = %v, want 0", v.AsFloat())
	}
}

func TestPackUnpackRange(t *testing.T) {
	cases := []struct{ off, length int }{
		{0, 0}, {0, 1}, {100, 50}, {1 << 20, 1 << 10},
	}
	for _, c := range cases {
		bits := packRange(c.off, c.length)
		off, length := unpackRange(bits)
		if off != c.off || length != c.length {
			t.Errorf("packRange(%d,%d) round-trip = (%d,%d)", c.off, c.length, off, length)
		}
	}
}

func TestCSValueStructSize(t *testing.T) {
	// Not a hard correctness requirement, but a useful regression guard: if
	// this ever grows beyond 16 bytes, the whole point of this design (avoid
	// the interface's own per-value heap allocation while staying no larger
	// than its inline cost) has been lost, silently, by some future edit.
	var v csValue
	size := unsafe.Sizeof(v)
	if size != 16 {
		t.Errorf("csValue size = %d bytes, want 16 (see csvalue.go doc comment)", size)
	}
}

// ─── extractor.csString / csName / csArrayRange ──────────────────────────────

func TestExtractorCSStringRoundTrip(t *testing.T) {
	pg := buildMinimalPage()
	e := newExtractor(pg, nil, ExtractionOptions{})
	e.csStrArena = append(e.csStrArena, "hello world"...)
	v := csValue{kind: csString, bits: packRange(6, 5)}
	if got := string(e.csString(v)); got != "world" {
		t.Errorf("csString = %q, want %q", got, "world")
	}
}

func TestExtractorCSNameConversion(t *testing.T) {
	pg := buildMinimalPage()
	e := newExtractor(pg, nil, ExtractionOptions{})
	e.csStrArena = append(e.csStrArena, "F1"...)
	v := csValue{kind: csName, bits: packRange(0, 2)}
	if got := e.csName(v); got != Name("F1") {
		t.Errorf("csName = %q, want %q", got, "F1")
	}
}

func TestExtractorCSArrayRange(t *testing.T) {
	pg := buildMinimalPage()
	e := newExtractor(pg, nil, ExtractionOptions{})
	e.csArrayElems = append(e.csArrayElems, csValInt(1), csValInt(2), csValInt(3))
	v := csValue{kind: csArray, bits: packRange(1, 2)}
	got := e.csArrayRange(v)
	if len(got) != 2 || got[0].AsFloat() != 2 || got[1].AsFloat() != 3 {
		t.Errorf("csArrayRange = %v, want [2 3]", got)
	}
}

// ─── End-to-end tokenizer/dispatch tests ─────────────────────────────────────

func TestCSTokenizerBasicOperators(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("Hello"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 1 || ex.spans[0].Text != "Hello" {
		t.Errorf("spans = %v, want one span with text \"Hello\"", ex.spans)
	}
}

func TestCSTokenizerTJArray(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		Array{String("Hel"), Integer(-50), String("lo")}, "TJ",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, s := range ex.spans {
		sb.WriteString(s.Text)
	}
	if sb.String() != "Hello" {
		t.Errorf("TJ text = %q, want %q", sb.String(), "Hello")
	}
}

func TestCSTokenizerRealNumbers(t *testing.T) {
	// cm with Real operands, matching a typical Form XObject matrix — makes
	// sure TokReal is handled correctly by the fast-path tokenizer.
	pg := buildMinimalPage()
	cs := buildCS(
		Real(0.5), Integer(0), Integer(0), Real(0.5), Real(10.5), Real(20.25), "cm",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(0), Integer(0), "Td",
		String("X"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	want := [6]float64{0.5, 0, 0, 0.5, 10.5, 20.25}
	if ex.gs.ctm != want {
		t.Errorf("ctm = %v, want %v", ex.gs.ctm, want)
	}
}

// ─── BDC dict-fallback regression tests ──────────────────────────────────────
//
// Parsing a dictionary peeks one token past >> to check for a stream.
// The content loop must consume that token (usually BDC) on the next step.

func TestCSTokenizerBDCInlineDictActualText(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		Name("Span"), Dict{Name("ActualText"): String("fi")}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(100), Integer(700), "Td",
		String("\xFB"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 1 || ex.spans[0].Text != "fi" {
		t.Fatalf("spans = %v, want one span with ActualText \"fi\"", ex.spans)
	}
}

func TestCSTokenizerBDCInlineDictThenMoreOperators(t *testing.T) {
	// The critical regression case: operators AFTER the BDC...EMC block must
	// still dispatch correctly. Before the fix, the "BDC" keyword itself was
	// silently dropped, which desynced every operator that followed it.
	pg := buildMinimalPage()
	cs := buildCS(
		Name("Artifact"), Dict{Name("Type"): Name("Pagination")}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(750), "Td",
		String("Header"), "Tj",
		"ET",
		"EMC",
		// This second, plain text block must extract correctly — it only
		// will if the tokenizer correctly resumed after the BDC dict.
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(650), "Td",
		String("Body text"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	// Header is inside an Artifact (Pagination), suppressed by default;
	// only "Body text" should appear.
	if len(ex.spans) != 1 {
		t.Fatalf("expected 1 span (body only), got %d: %v", len(ex.spans), ex.spans)
	}
	if ex.spans[0].Text != "Body text" {
		t.Errorf("spans[0].Text = %q, want %q", ex.spans[0].Text, "Body text")
	}
}

func TestCSTokenizerBDCEmptyInlineDict(t *testing.T) {
	// An empty inline dict ("<<>>") is the exact shape that first exposed
	// the bug — no whitespace at all between the dict delimiters.
	pg := buildMinimalPage()
	cs := buildCS(
		Name("Artifact"), Dict{}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(750), "Td",
		String("decorative"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 0 {
		t.Errorf("expected untyped Artifact to be suppressed by default, got %d spans: %v",
			len(ex.spans), ex.spans)
	}
}

func TestCSTokenizerBDCMCIDInlineDict(t *testing.T) {
	mcidMap := map[int]string{7: "ffl"}
	pg := buildMinimalPage()
	cs := buildCS(
		Name("Span"), Dict{Name("MCID"): Integer(7)}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(100), Integer(700), "Td",
		String("\x57"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, mcidMap, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 1 || ex.spans[0].Text != "ffl" {
		t.Fatalf("spans = %v, want one span with ActualText \"ffl\" from the MCID map", ex.spans)
	}
}

func TestCSTokenizerBDCNameProps(t *testing.T) {
	// BDC's second operand as a resource Name (not an inline dict) is the
	// common, non-fallback path — confirm it still works after the rewrite.
	pg := buildMinimalPage()
	pg.Resources = Dict{
		Name("Properties"): Dict{
			Name("MC0"): Dict{Name("MCID"): Integer(3)},
		},
	}
	mcidMap := map[int]string{3: "fi"}
	cs := buildCS(
		Name("Span"), Name("MC0"), "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(100), Integer(700), "Td",
		String("\xFB"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, mcidMap, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 1 || ex.spans[0].Text != "fi" {
		t.Fatalf("spans = %v, want one span with ActualText \"fi\"", ex.spans)
	}
}

func TestCSTokenizerMultipleBDCBlocks(t *testing.T) {
	// Several BDC...EMC blocks in sequence, each with an inline dict —
	// stresses the leftover-lookahead replay across repeated occurrences.
	pg := buildMinimalPage()
	cs := buildCS(
		Name("P"), Dict{Name("ActualText"): String("one")}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(0), Integer(0), "Td",
		String("x"), "Tj",
		"ET",
		"EMC",

		Name("P"), Dict{Name("ActualText"): String("two")}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(0), Integer(0), "Td",
		String("y"), "Tj",
		"ET",
		"EMC",

		Name("P"), Dict{Name("ActualText"): String("three")}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(0), Integer(0), "Td",
		String("z"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 3 {
		t.Fatalf("expected 3 spans, got %d: %v", len(ex.spans), ex.spans)
	}
	got := []string{ex.spans[0].Text, ex.spans[1].Text, ex.spans[2].Text}
	want := []string{"one", "two", "three"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("spans[%d].Text = %q, want %q", i, got[i], want[i])
		}
	}
}

// ─── Full extraction regression (kerning-heavy, matches earlier bug fixes) ───

func TestCSTokenizerKerningHeavyNoRegression(t *testing.T) {
	// Reproduces the exact real-world shape (from the Bundestag fixture) that
	// motivated both the deviceFontSize fix and this csValue rewrite: dense
	// per-glyph-pair kerning inside a TJ array. Must still extract cleanly
	// with no spurious mid-word spaces.
	pg := buildMinimalPage()
	cs := buildCS(
		"BT",
		Name("F1"), Real(1), "Tf",
		Real(9.96), Integer(0), Integer(0), Real(9.96), Real(70.92), Real(761.64), "Tm",
		Array{
			String("B"), Real(-13.7),
			String("u"), Real(-12.1),
			String("n"), Real(-12.1),
			String("d"), Real(-12.1),
			String("e"), Real(-7.7),
			String("s"), Real(-2.6),
			String(" "), Real(-11.9),
			String("m"), Real(13),
			String("i"), Real(-17.2),
			String("t"),
		}, "TJ",
		"ET",
	)
	pg.content = cs
	pg.loaded = true

	got, err := pg.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	got = strings.TrimSpace(got)
	if got != "Bundes mit" {
		t.Errorf("got %q, want %q", got, "Bundes mit")
	}
}

func TestCSTokenizerBDCResetsInlineProperties(t *testing.T) {
	e := newExtractor(buildMinimalPage(), nil, ExtractionOptions{})
	cs := []byte(`
		/Span << /ActualText (first) /MCID 7 >> BDC
		BT /F1 12 Tf 72 700 Td (ignored) Tj ET EMC
		/Span << /Other << /MCID 9 >> >> BDC
		BT /F1 12 Tf 72 650 Td (second) Tj ET EMC
	`)
	if err := e.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(e.spans) != 2 || e.spans[0].Text != "first" ||
		e.spans[1].Text != "second" || e.spans[1].mcid != -1 {
		t.Fatalf("unexpected marked-content spans: %+v", e.spans)
	}
}
