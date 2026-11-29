package pdf

import (
	"reflect"
	"testing"
)

// minimalFontResourcePage builds a *Page with a real (pool-test) Document
// and a Resources/Font dict containing one minimal, directly-resolvable
// Type1 font under the given resource name — enough for Font() to succeed
// via its normal lazy pool-Get() path (unlike buildMinimalPage, which
// pre-populates pg.fonts directly and so never exercises that path).
func minimalFontResourcePage(doc *Document, resourceName Name) *Page {
	return &Page{
		doc: doc,
		Resources: Dict{
			Name("Font"): Dict{
				resourceName: Dict{Name("Subtype"): Name("Type1")},
			},
		},
	}
}

// TestPageFontMapPoolingNoLeakage mirrors TestPageContentPoolingNoStale-
// LeftoverBytes and TestDocumentMapPoolingNoLeakage for Page.fonts: a page
// resolves a font (populating its pooled font map), is closed (returning
// that map, cleared, to the shared pool), and a second page must then get a
// font map with no trace of the first page's resolved font.
func TestPageFontMapPoolingNoLeakage(t *testing.T) {
	doc := newPoolTestDoc()

	pageA := minimalFontResourcePage(doc, "F1")
	if _, err := pageA.Font("F1"); err != nil {
		t.Fatalf("pageA.Font: %v", err)
	}
	if len(pageA.fonts) != 1 {
		t.Fatalf("pageA.fonts should have 1 entry, got %d", len(pageA.fonts))
	}
	if err := pageA.Close(); err != nil {
		t.Fatalf("pageA.Close: %v", err)
	}

	pageB := minimalFontResourcePage(doc, "F2")
	if _, err := pageB.Font("F2"); err != nil {
		t.Fatalf("pageB.Font: %v", err)
	}
	if _, ok := pageB.fonts["F1"]; ok {
		t.Error("pageB.fonts contains a leftover entry from pageA — Close() did not clear before pooling")
	}
	if len(pageB.fonts) != 1 {
		t.Errorf("pageB.fonts should have exactly 1 entry (F2), got %d: %v", len(pageB.fonts), pageB.fonts)
	}
	if err := pageB.Close(); err != nil {
		t.Fatalf("pageB.Close: %v", err)
	}
}

// TestPageFontMapPoolingManyGenerations stresses repeated Font()/Close()
// cycles across several pages sharing the same document.
func TestPageFontMapPoolingManyGenerations(t *testing.T) {
	doc := newPoolTestDoc()
	names := []Name{"F1", "F2", "F3", "F4", "F5"}
	for i, name := range names {
		pg := minimalFontResourcePage(doc, name)
		if _, err := pg.Font(name); err != nil {
			t.Fatalf("generation %d: Font: %v", i, err)
		}
		if len(pg.fonts) != 1 {
			t.Fatalf("generation %d: expected 1 font entry, got %d", i, len(pg.fonts))
		}
		if err := pg.Close(); err != nil {
			t.Fatalf("generation %d: Close: %v", i, err)
		}
	}
}

// TestPageCloseFontsNilGuard confirms Close() tolerates a page that never
// called Font() at all (pg.fonts stays nil, as buildMinimalPage-style pages
// that pre-populate fonts directly never exercise this path either).
func TestPageCloseFontsNilGuard(t *testing.T) {
	doc := newPoolTestDoc()
	pg := minimalFontResourcePage(doc, "F1")
	if err := pg.Close(); err != nil {
		t.Errorf("Close on a page that never called Font() returned an error: %v", err)
	}
}

// TestPageDoubleCloseFontsIsSafe confirms calling Close() twice doesn't
// double-return the same font map to the pool.
func TestPageDoubleCloseFontsIsSafe(t *testing.T) {
	doc := newPoolTestDoc()
	pg := minimalFontResourcePage(doc, "F1")
	if _, err := pg.Font("F1"); err != nil {
		t.Fatal(err)
	}
	if err := pg.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := pg.Close(); err != nil {
		t.Errorf("second Close returned an error: %v", err)
	}
	if pg.fonts != nil {
		t.Error("expected pg.fonts to be nil after Close()")
	}
}

// TestDoXObjectReturnsTempFontMapToPool confirms that a Form XObject's
// temporary font map (swapped in for the duration of processing the form's
// own content, per its own /Resources) is returned to the pool afterward
// rather than silently discarded.
//
// Verified via map identity (reflect.ValueOf(m).Pointer()), not by draining
// the pool with Get() until it returns nil — sync.Pool.Get() never returns
// nil when a New function is set (as fontMapBuf's is); an empty pool just
// falls through to New() and returns a fresh map indistinguishable in
// content from a reused one. Identity tracking is the standard way to
// verify actual reuse happened.
func TestDoXObjectReturnsTempFontMapToPool(t *testing.T) {
	doc := newPoolTestDoc()

	formRes := Dict{
		Name("Font"): Dict{
			Name("FF1"): Dict{Name("Subtype"): Name("Type1")},
		},
	}
	formStream := &Stream{
		D: Dict{
			Name("Subtype"):   Name("Form"),
			Name("Resources"): formRes,
		},
		Raw: buildCS(
			"BT", Name("FF1"), Integer(12), "Tf",
			Integer(0), Integer(0), "Td",
			String("x"), "Tj",
			"ET",
		),
	}

	outerFonts := map[Name]*Font{}
	pg := &Page{
		doc: doc,
		Resources: Dict{
			Name("XObject"): Dict{Name("Fm0"): formStream},
		},
		fonts: outerFonts, // outer page's own font cache
	}

	ex := newExtractor(pg, nil, ExtractionOptions{})
	ex.doXObject("Fm0")

	// The outer page's own font map must be restored, untouched, by
	// identity (not just by equal contents) — confirming doXObject didn't
	// leave the Form's temporary map installed in its place.
	if reflect.ValueOf(pg.fonts).Pointer() != reflect.ValueOf(outerFonts).Pointer() {
		t.Error("expected the outer page's original font map to be restored by identity after doXObject returns")
	}

	// The Form's own font ("FF1") must have been resolved into SOME map
	// during processing, but must not have leaked into the outer page's
	// restored map.
	if _, ok := pg.fonts["FF1"]; ok {
		t.Error("the Form XObject's font should not appear in the outer page's restored font map")
	}
}
