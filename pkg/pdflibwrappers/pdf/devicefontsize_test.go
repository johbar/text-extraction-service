package pdf

import (
	"math"
	"testing"
)

func almostEqual(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// ─── Cache mechanics ──────────────────────────────────────────────────────────

func TestDeviceFontSizeCacheBasic(t *testing.T) {
	e := newExtractor(buildMinimalPage(), nil, ExtractionOptions{})
	e.ts.fontSize = 12
	e.ts.tm = identMatrix()
	e.gs.ctm = identMatrix()

	got := e.deviceFontSize()
	if !almostEqual(got, 12) {
		t.Errorf("deviceFontSize = %v, want 12", got)
	}
	if !e.dfsCacheValid {
		t.Error("expected cache to be marked valid after first computation")
	}
	// A second call must return the cached value without recomputation —
	// verified indirectly: mutate the inputs WITHOUT invalidating and
	// confirm the (now-stale-by-design) cached answer is still returned.
	e.ts.fontSize = 999 // change input directly, bypassing invalidation
	got2 := e.deviceFontSize()
	if !almostEqual(got2, 12) {
		t.Errorf("expected cached (stale) value 12, got %v — cache did not actually cache", got2)
	}
}

func TestDeviceFontSizeCacheInvalidateRecomputes(t *testing.T) {
	e := newExtractor(buildMinimalPage(), nil, ExtractionOptions{})
	e.ts.fontSize = 12
	e.ts.tm = identMatrix()
	e.gs.ctm = identMatrix()
	_ = e.deviceFontSize() // populate cache

	e.ts.fontSize = 24
	e.invalidateDeviceFontSize()
	got := e.deviceFontSize()
	if !almostEqual(got, 24) {
		t.Errorf("deviceFontSize after invalidation = %v, want 24", got)
	}
}

// ─── Per-operator invalidation correctness (unit level) ──────────────────────

func TestDeviceFontSizeInvalidatedByTf(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(0), Integer(0), "Td",
		String("a"), "Tj",
		Name("F1"), Integer(24), "Tf", // font size doubles mid-text-object
		String("b"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(ex.spans))
	}
	if !almostEqual(ex.spans[0].FontSize, 12) {
		t.Errorf("span 0 FontSize = %v, want 12", ex.spans[0].FontSize)
	}
	if !almostEqual(ex.spans[1].FontSize, 24) {
		t.Errorf("span 1 FontSize = %v, want 24 (Tf must invalidate the cache)", ex.spans[1].FontSize)
	}
}

func TestDeviceFontSizeInvalidatedByTm(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(1), "Tf",
		Real(10), Integer(0), Integer(0), Real(10), Integer(0), Integer(0), "Tm",
		String("a"), "Tj",
		Real(20), Integer(0), Integer(0), Real(20), Integer(0), Integer(0), "Tm", // scale doubles
		String("b"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(ex.spans))
	}
	if !almostEqual(ex.spans[0].FontSize, 10) {
		t.Errorf("span 0 FontSize = %v, want 10", ex.spans[0].FontSize)
	}
	if !almostEqual(ex.spans[1].FontSize, 20) {
		t.Errorf("span 1 FontSize = %v, want 20 (Tm must invalidate the cache)", ex.spans[1].FontSize)
	}
}

func TestDeviceFontSizeInvalidatedByCm(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		Real(2), Integer(0), Integer(0), Real(2), Integer(0), Integer(0), "cm",
		"BT", Name("F1"), Integer(10), "Tf",
		Integer(0), Integer(0), "Td",
		String("a"), "Tj",
		"ET",
		"Q", // no-op here since no q was pushed, but exercise the path harmlessly
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(ex.spans))
	}
	// FontSize should reflect the 2x CTM scale applied via cm.
	if !almostEqual(ex.spans[0].FontSize, 20) {
		t.Errorf("span FontSize = %v, want 20 (10 * 2x cm scale)", ex.spans[0].FontSize)
	}
}

func TestDeviceFontSizeInvalidatedByQ(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"q",
		Real(3), Integer(0), Integer(0), Real(3), Integer(0), Integer(0), "cm",
		"BT", Name("F1"), Integer(10), "Tf",
		Integer(0), Integer(0), "Td",
		String("a"), "Tj",
		"ET",
		"Q", // restore to pre-cm (1x) scale
		"BT", Name("F1"), Integer(10), "Tf",
		Integer(0), Integer(0), "Td",
		String("b"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(ex.spans))
	}
	if !almostEqual(ex.spans[0].FontSize, 30) {
		t.Errorf("span 0 FontSize = %v, want 30 (10 * 3x cm scale)", ex.spans[0].FontSize)
	}
	if !almostEqual(ex.spans[1].FontSize, 10) {
		t.Errorf("span 1 FontSize = %v, want 10 (Q must restore and invalidate the cache)", ex.spans[1].FontSize)
	}
}

func TestDeviceFontSizeInvalidatedByBT(t *testing.T) {
	// Two separate text objects with different Tf sizes; BT resets Tm to
	// identity each time, which must be reflected even if the previous
	// text object happened to leave a matching-scale Tm behind.
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(0), Integer(0), "Td",
		String("a"), "Tj",
		"ET",
		"BT", Name("F1"), Integer(18), "Tf",
		Integer(0), Integer(0), "Td",
		String("b"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(ex.spans))
	}
	if !almostEqual(ex.spans[0].FontSize, 12) {
		t.Errorf("span 0 FontSize = %v, want 12", ex.spans[0].FontSize)
	}
	if !almostEqual(ex.spans[1].FontSize, 18) {
		t.Errorf("span 1 FontSize = %v, want 18", ex.spans[1].FontSize)
	}
}

// TestDeviceFontSizeNotInvalidatedByTd is a positive correctness check (not
// just "doesn't crash"): Td/TD/T* only change Tm's translation, and must NOT
// need cache invalidation for FontSize to remain correct across many of them
// — exactly the pattern a real kerning-heavy TJ array relies on for the
// caching to pay off at all.
func TestDeviceFontSizeNotInvalidatedByTd(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(14), "Tf",
		Integer(10), Integer(10), "Td",
		String("a"), "Tj",
		Integer(5), Integer(0), "Td",
		String("b"), "Tj",
		Integer(0), Integer(-20), "TD",
		String("c"), "Tj",
		"T*",
		String("d"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 4 {
		t.Fatalf("expected 4 spans, got %d", len(ex.spans))
	}
	for i, sp := range ex.spans {
		if !almostEqual(sp.FontSize, 14) {
			t.Errorf("span %d FontSize = %v, want 14 (Td/TD/T* must not perturb FontSize)", i, sp.FontSize)
		}
	}
}

// TestDeviceFontSizeKerningHeavyManyChunksShareOneComputation is the
// scenario the caching was built for: many TJ-array string chunks sharing
// one Tm/Tf setting must all report the identical, correct FontSize.
func TestDeviceFontSizeKerningHeavyManyChunksShareOneComputation(t *testing.T) {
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
			String("s"),
		}, "TJ",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) == 0 {
		t.Fatal("expected at least one span")
	}
	for i, sp := range ex.spans {
		if !almostEqual(sp.FontSize, 9.96) {
			t.Errorf("span %d FontSize = %v, want 9.96", i, sp.FontSize)
		}
	}
}
