package pdf

import (
	"math"
	"strings"
	"testing"
)

// ─── deviceFontSize: Tm-encoded scale ────────────────────────────────────────

// TestDeviceFontSizeFromTf verifies the traditional case: font size passed
// directly to Tf, identity Tm/CTM.
func TestDeviceFontSizeFromTf(t *testing.T) {
	e := newExtractor(buildMinimalPage(), nil, ExtractionOptions{})
	e.ts.fontSize = 12
	e.ts.tm = identMatrix()
	e.gs.ctm = identMatrix()
	got := e.deviceFontSize()
	if math.Abs(got-12) > 0.001 {
		t.Errorf("deviceFontSize = %.3f, want 12", got)
	}
}

// TestDeviceFontSizeFromTm is the regression case for the bug fixed here:
// many real-world PDF generators (observed in German Bundestag publications
// among others) always pass 1 to Tf and encode the actual point size as the
// scale components of Tm, e.g. "/F1 1 Tf" followed by "9.96 0 0 9.96 x y Tm".
// deviceFontSize must pick up the Tm scale, not just Tf's fontSize operand.
func TestDeviceFontSizeFromTm(t *testing.T) {
	e := newExtractor(buildMinimalPage(), nil, ExtractionOptions{})
	e.ts.fontSize = 1 // Tf operand is 1, as in "/F1 1 Tf"
	e.ts.tm = [6]float64{9.96, 0, 0, 9.96, 70.92, 761.64}
	e.gs.ctm = identMatrix()
	got := e.deviceFontSize()
	if math.Abs(got-9.96) > 0.01 {
		t.Errorf("deviceFontSize = %.3f, want 9.96 (Tm-encoded scale must be picked up)", got)
	}
}

// TestDeviceFontSizeFromCTM verifies scaling introduced purely via the CTM
// (e.g. inside a scaled Form XObject) is still correctly picked up.
func TestDeviceFontSizeFromCTM(t *testing.T) {
	e := newExtractor(buildMinimalPage(), nil, ExtractionOptions{})
	e.ts.fontSize = 10
	e.ts.tm = identMatrix()
	e.gs.ctm = [6]float64{2, 0, 0, 2, 0, 0} // 2x scale via CTM
	got := e.deviceFontSize()
	if math.Abs(got-20) > 0.01 {
		t.Errorf("deviceFontSize = %.3f, want 20 (CTM scale must be picked up)", got)
	}
}

// TestDeviceFontSizeCombined verifies Tf, Tm, and CTM scale all compose
// correctly (fontSize × Tm-scale × CTM-scale).
func TestDeviceFontSizeCombined(t *testing.T) {
	e := newExtractor(buildMinimalPage(), nil, ExtractionOptions{})
	e.ts.fontSize = 1
	e.ts.tm = [6]float64{5, 0, 0, 5, 0, 0}  // 5x via Tm
	e.gs.ctm = [6]float64{2, 0, 0, 2, 0, 0} // 2x via CTM
	got := e.deviceFontSize()
	want := 1.0 * 5.0 * 2.0 // = 10
	if math.Abs(got-want) > 0.01 {
		t.Errorf("deviceFontSize = %.3f, want %.3f", got, want)
	}
}

// ─── End-to-end regression: no spurious mid-word spaces with Tm-encoded size ──

// TestExtractionNoSpuriousSpacesWithTmScale reproduces the exact real-world
// pattern that caused spurious mid-word spaces: "/F1 1 Tf" combined with a
// scaled Tm, followed by a heavily kerned TJ array that splits words into
// many small runs (a very common pattern from layout engines that emit
// per-glyph-pair optical kerning even within a single word).
//
// Before the deviceFontSize fix, every span's FontSize was reported as 1.0
// instead of ~9.96 (the true Tm-encoded size). Since the word-gap threshold
// in spansToString is FontSize-relative (fontSize * 0.15), the threshold
// collapsed to 0.15 units — far below the ~0.05 to 0.25 unit gaps produced
// by ordinary tight kerning — so nearly every kerned letter pair triggered a
// spurious space. With the fix, the threshold correctly scales to ~1.49
// units and those same kerning gaps no longer cross it.
func TestExtractionNoSpuriousSpacesWithTmScale(t *testing.T) {
	pg := buildMinimalPage()
	// Reproduces: /F21 1 Tf ; 9.96 0 0 9.96 70.92 761.64 Tm ;
	// [(B)-13.7(u)-12.1(n)-12.1(d)-12.1(e)-7.7(s)-2.6( )-11.9(m)13(i)-17.2(t)] TJ
	// i.e. "Bundes mit" split letter-by-letter with small kerning adjustments,
	// exactly as observed in the source document.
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
		t.Errorf("expected exactly %q with a single space at the real word boundary, got %q", "Bundes mit", got)
	}
}

// TestExtractionRealWordGapStillDetected is the inverse check: with the
// Tm-encoded scale correctly picked up, a genuine word-gap-sized jump (e.g.
// from a Td move to a new word, not a TJ kerning adjustment) must still
// produce a space. This guards against a fix that overcorrects by making the
// threshold too large to ever trigger.
func TestExtractionRealWordGapStillDetected(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"BT",
		Name("F1"), Real(1), "Tf",
		Real(9.96), Integer(0), Integer(0), Real(9.96), Real(70.92), Real(761.64), "Tm",
		String("Hello"), "Tj",
		// Jump well past where "Hello" naturally ends (fallback font advances
		// ~5.97 units/glyph at this scale, so 5 letters ≈ 30 units from 70.92,
		// landing around x≈101). Jump to x=140 to leave an unambiguous gap.
		Real(9.96), Integer(0), Integer(0), Real(9.96), Real(140.0), Real(761.64), "Tm",
		String("World"), "Tj",
		"ET",
	)
	pg.content = cs
	pg.loaded = true

	got, err := pg.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	got = strings.TrimSpace(got)
	if got != "Hello World" {
		t.Errorf("expected a real word-gap space, got %q", got)
	}
}
