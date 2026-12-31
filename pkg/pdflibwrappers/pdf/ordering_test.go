package pdf

import (
	"bytes"
	"strings"
	"testing"
)

// ─── spansToString ordering ───────────────────────────────────────────────────

// makeSpan is a helper that builds a TextSpan at a given position.
func makeSpan(text string, x, y, fs float64) TextSpan {
	return TextSpan{Text: text, X: x, Y: y, EndX: x + float64(len(text))*fs*0.6, FontSize: fs}
}

// TestSpansToStringVisualOrder verifies that preserveOrder=false sorts spans
// by Y descending then X ascending, regardless of the order they were appended.
func TestSpansToStringVisualOrder(t *testing.T) {
	// Two "lines": y=700 has "Hello World", y=680 has "Second line".
	// We supply them in the wrong spatial order to confirm the sort fixes it.
	spans := []TextSpan{
		makeSpan("Second", 72, 680, 12),
		makeSpan("Hello", 72, 700, 12),
		makeSpan("line", 115, 680, 12),
		makeSpan("World", 120, 700, 12),
	}
	got := spansToString(spans, false)
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected 2 lines, got %d: %q", len(lines), got)
	}
	if !strings.Contains(lines[0], "Hello") || !strings.Contains(lines[0], "World") {
		t.Errorf("first line should contain 'Hello World', got %q", lines[0])
	}
	if !strings.Contains(lines[1], "Second") || !strings.Contains(lines[1], "line") {
		t.Errorf("second line should contain 'Second line', got %q", lines[1])
	}
}

func TestSeparatedColumnEntries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		leftWidth float64
		want      string
	}{
		{
			name:      "narrow labels",
			leftWidth: 75,
			want:      "Header\nContinuation\nFirst label\nFirst detail\nOne more line\nSecond label\nSecond detail\nAnother line\nThird label\nThird detail\nThe last line",
		},
		{
			name:      "parallel columns",
			leftWidth: 155,
			want:      "Header\nFirst label\nSecond label\nThird label\nContinuation\nFirst detail\nOne more line\nSecond detail\nAnother line\nThird detail\nThe last line",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans := []TextSpan{{Text: "Header", X: 60, EndX: 540, Y: 760, FontSize: 10}}
			add := func(label string, x, y, width float64) {
				spans = append(spans, TextSpan{Text: label, X: x, EndX: x + width, Y: y, FontSize: 10})
			}
			add("Continuation", 320, 720, 155)
			add("First label", 110, 675, tc.leftWidth)
			add("First detail", 320, 675, 155)
			add("One more line", 320, 663, 155)
			add("Second label", 110, 620, tc.leftWidth)
			add("Second detail", 320, 620, 155)
			add("Another line", 320, 608, 155)
			add("Third label", 110, 565, tc.leftWidth)
			add("Third detail", 320, 565, 155)
			add("The last line", 320, 553, 155)

			if got := SpansToString(spans, false); got != tc.want {
				t.Errorf("span assembly got %q, want %q", got, tc.want)
			}
			var arena []byte
			meta := make([]spanMeta, 0, len(spans))
			for _, sp := range spans {
				meta = append(meta, spanMeta{start: len(arena), length: len(sp.Text), x: sp.X, y: sp.Y, endX: sp.EndX, fontSize: sp.FontSize})
				arena = append(arena, sp.Text...)
			}
			var output bytes.Buffer
			writeAssembledArena(&output, arena, meta, false)
			if got := output.String(); got != tc.want {
				t.Errorf("streaming assembly got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSpansToStringPreserveOrder verifies that preserveOrder=true keeps spans
// in exactly the order they were supplied, even when that order is not
// Y-descending. This mirrors how a marked-content PDF's BDC/EMC sequence
// encodes logical order that may differ from visual position.
func TestSpansToStringPreserveOrder(t *testing.T) {
	// Simulate a two-column layout where the content stream emits all of
	// column 2 before column 1 (legal, common in some generators): the
	// content-stream order here is [col2-line1, col2-line2, col1-line1, col1-line2].
	// With preserveOrder=false we'd get col1 first (higher X); with
	// preserveOrder=true we preserve the generator's intended sequence.
	spans := []TextSpan{
		makeSpan("RightA", 300, 700, 12), // column 2, line 1
		makeSpan("RightB", 300, 688, 12), // column 2, line 2
		makeSpan("LeftA", 72, 700, 12),   // column 1, line 1
		makeSpan("LeftB", 72, 688, 12),   // column 1, line 2
	}
	got := spansToString(spans, true)
	idxRight := strings.Index(got, "Right")
	idxLeft := strings.Index(got, "Left")
	if idxLeft < 0 || idxRight < 0 {
		t.Fatalf("spans missing from output: %q", got)
	}
	if idxLeft < idxRight {
		t.Errorf("preserveOrder=true should keep RightA before LeftA, got: %q", got)
	}
}

// TestSpansToStringWordGapBothModes confirms that word-gap insertion (space
// between runs whose X gap exceeds 15% of font size) works in both modes.
func TestSpansToStringWordGapBothModes(t *testing.T) {
	// Two adjacent runs on the same Y line with a realistic gap.
	// EndX of first span = 72 + 5*12*0.6 = 108; gap to 115 is 7 > 12*0.15=1.8
	spans := []TextSpan{
		{Text: "Hello", X: 72, Y: 700, EndX: 108, FontSize: 12},
		{Text: "World", X: 115, Y: 700, EndX: 155, FontSize: 12},
	}
	for _, po := range []bool{false, true} {
		got := spansToString(spans, po)
		if !strings.Contains(got, "Hello World") {
			t.Errorf("preserveOrder=%v: expected space between runs, got %q", po, got)
		}
	}
}

// TestSpansToStringNoGapNoSpace confirms that tightly adjacent runs (kerning)
// do NOT get a spurious space inserted between them.
func TestSpansToStringNoGapNoSpace(t *testing.T) {
	// EndX of first run = 72 + gap of only 1 point (< 12*0.15=1.8).
	spans := []TextSpan{
		{Text: "Hel", X: 72, Y: 700, EndX: 90, FontSize: 12},
		{Text: "lo", X: 91, Y: 700, EndX: 103, FontSize: 12},
	}
	got := spansToString(spans, false)
	if strings.Contains(got, " ") {
		t.Errorf("expected no space for tight kerning gap, got %q", got)
	}
}

// ─── Extractor: sawMarkedContent flag ────────────────────────────────────────

// TestExtractorSawMarkedContentBMC verifies the flag is set by BMC.
func TestExtractorSawMarkedContentBMC(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		Name("Span"), "BMC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("Hi"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	if !ex.sawMarkedContent {
		t.Error("sawMarkedContent should be true after BMC")
	}
}

// TestExtractorSawMarkedContentBDC verifies the flag is set by BDC.
func TestExtractorSawMarkedContentBDC(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		Name("P"), Dict{Name("MCID"): Integer(0)}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("Hi"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	if !ex.sawMarkedContent {
		t.Error("sawMarkedContent should be true after BDC")
	}
}

// TestExtractorNoMarkedContent verifies the flag stays false for plain content.
func TestExtractorNoMarkedContent(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("Hi"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	if ex.sawMarkedContent {
		t.Error("sawMarkedContent should be false when no BMC/BDC present")
	}
}

// ─── preserveContentOrder decision ───────────────────────────────────────────

// TestPreserveContentOrderNoMarkedContent: no marked content → visual sort.
func TestPreserveContentOrderNoMarkedContent(t *testing.T) {
	pg := buildMinimalPage()
	// Page has no struct tree (buildMinimalPage creates a bare Document).
	ex := newExtractor(pg, nil, ExtractionOptions{})
	ex.sawMarkedContent = false
	if pg.preserveContentOrder(ex) {
		t.Error("no marked content → should use visual sort (preserveOrder=false)")
	}
}

// TestPreserveContentOrderMarkedNoStructTree: marked content, no struct tree → content-stream order.
func TestPreserveContentOrderMarkedNoStructTree(t *testing.T) {
	pg := buildMinimalPage()
	// buildMinimalPage uses a bare &Document{} with no catalog, so
	// HasStructTree() returns false.
	ex := newExtractor(pg, nil, ExtractionOptions{})
	ex.sawMarkedContent = true
	if !pg.preserveContentOrder(ex) {
		t.Error("marked content + no struct tree → should preserve content-stream order")
	}
}

// TestPreserveContentOrderMarkedWithStructTree: marked content + struct tree → visual sort.
// TestPreserveContentOrderMarkedWithStructTreeCoveringPage: marked content +
// a struct tree that genuinely references this page (a real MCR pointing at
// pageRef) → visual sort, since the struct tree provides an actual,
// page-specific signal that content-stream order might not be reading order.
func TestPreserveContentOrderMarkedWithStructTreeCoveringPage(t *testing.T) {
	pageRef := Ref{Num: 3, Gen: 0}
	doc := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
		trailer:  Dict{Name("Root"): Ref{Num: 1, Gen: 0}},
	}
	doc.objCache[1] = Dict{
		Name("Type"): Name("Catalog"),
		Name("StructTreeRoot"): Dict{
			Name("Type"): Name("StructTreeRoot"),
			Name("K"): Dict{
				Name("Type"): Name("StructElem"),
				Name("S"):    Name("P"),
				Name("K"): Dict{
					Name("Type"): Name("MCR"),
					Name("Pg"):   pageRef,
					Name("MCID"): Integer(0),
				},
			},
		},
		Name("Pages"): Ref{Num: 2, Gen: 0},
	}

	pg := &Page{
		doc:       doc,
		ref:       pageRef,
		fonts:     map[Name]*Font{Name("F1"): fallbackFont()},
		Resources: Dict{},
	}

	ex := newExtractor(pg, nil, ExtractionOptions{})
	ex.sawMarkedContent = true

	if !pg.preserveContentOrder(ex) {
		t.Error("marked content + struct tree covering this page → should preserve the struct-tree order (preserveOrder=true)")
	}
}

// TestPreserveContentOrderMarkedWithUnrelatedStructTree reproduces the actual
// reported bug: a document has a structure tree (covering some OTHER page),
// but this specific page's own marked content isn't referenced by it at all.
// Content-stream order must still be used for this page — the mere existence
// of a structure tree elsewhere in the document must not silently override a
// perfectly reliable page-local ordering signal.
func TestPreserveContentOrderMarkedWithUnrelatedStructTree(t *testing.T) {
	otherPageRef := Ref{Num: 5, Gen: 0} // the page the struct tree actually covers
	thisPageRef := Ref{Num: 8, Gen: 0}  // the page we're actually extracting

	doc := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
		trailer:  Dict{Name("Root"): Ref{Num: 1, Gen: 0}},
	}
	doc.objCache[1] = Dict{
		Name("Type"): Name("Catalog"),
		Name("StructTreeRoot"): Dict{
			Name("Type"): Name("StructTreeRoot"),
			Name("K"): Dict{
				Name("Type"): Name("StructElem"),
				Name("S"):    Name("H1"),
				Name("K"): Dict{
					Name("Type"): Name("MCR"),
					Name("Pg"):   otherPageRef, // NOT thisPageRef
					Name("MCID"): Integer(0),
				},
			},
		},
		Name("Pages"): Ref{Num: 2, Gen: 0},
	}

	pg := &Page{
		doc:       doc,
		ref:       thisPageRef,
		fonts:     map[Name]*Font{Name("F1"): fallbackFont()},
		Resources: Dict{},
	}

	ex := newExtractor(pg, nil, ExtractionOptions{})
	ex.sawMarkedContent = true

	if !pg.preserveContentOrder(ex) {
		t.Error("marked content on a page NOT covered by the document's struct tree → " +
			"should still use content-stream order (preserveOrder=true), " +
			"regardless of the struct tree covering other pages")
	}
}

// TestStructTreeCoversPage directly exercises the new page-scoped coverage
// check in isolation from preserveContentOrder's other logic.
func TestStructTreeCoversPage(t *testing.T) {
	coveredRef := Ref{Num: 4, Gen: 0}
	uncoveredRef := Ref{Num: 9, Gen: 0}

	doc := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
		trailer:  Dict{Name("Root"): Ref{Num: 1, Gen: 0}},
	}
	doc.objCache[1] = Dict{
		Name("Type"): Name("Catalog"),
		Name("StructTreeRoot"): Dict{
			Name("Type"): Name("StructTreeRoot"),
			Name("K"): Dict{
				Name("Type"): Name("StructElem"),
				Name("K"): Dict{
					Name("Type"): Name("MCR"),
					Name("Pg"):   coveredRef,
					Name("MCID"): Integer(0),
				},
			},
		},
	}

	if !StructTreeCoversPage(doc, coveredRef) {
		t.Error("expected StructTreeCoversPage=true for the page an MCR actually references")
	}
	if StructTreeCoversPage(doc, uncoveredRef) {
		t.Error("expected StructTreeCoversPage=false for a page no MCR references")
	}
}

// TestStructTreeCoversPageNoStructTree confirms the check degrades cleanly
// (returns false, not an error/panic) when there's no struct tree at all.
func TestStructTreeCoversPageNoStructTree(t *testing.T) {
	doc := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
		trailer:  Dict{Name("Root"): Ref{Num: 1, Gen: 0}},
	}
	doc.objCache[1] = Dict{
		Name("Type"):  Name("Catalog"),
		Name("Pages"): Ref{Num: 2, Gen: 0},
	}
	if StructTreeCoversPage(doc, Ref{Num: 3, Gen: 0}) {
		t.Error("expected false when the document has no /StructTreeRoot at all")
	}
}

// ─── End-to-end ordering via ExtractString ───────────────────────────────────

// TestExtractStringContentStreamOrder verifies that a page with BDC but no
// struct tree returns text in content-stream sequence, not sorted visually.
//
// The content stream emits "Second" (Y=680) before "First" (Y=700). Without
// preserveOrder, visual sort would put "First" first. With preserveOrder
// (triggered because BDC is present and there's no struct tree), "Second"
// must appear first.
func TestExtractStringContentStreamOrder(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		// First BDC block: emits "Second" at the lower Y position
		Name("P"), Dict{Name("MCID"): Integer(0)}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(680), "Td",
		String("Second"), "Tj",
		"ET",
		"EMC",
		// Second BDC block: emits "First" at the higher Y position
		Name("P"), Dict{Name("MCID"): Integer(1)}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("First"), "Tj",
		"ET",
		"EMC",
	)
	pg.content = cs
	pg.loaded = true

	// No struct tree → preserveContentOrder=true → content-stream order.
	got, err := pg.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	idxSecond := strings.Index(got, "Second")
	idxFirst := strings.Index(got, "First")
	if idxSecond < 0 || idxFirst < 0 {
		t.Fatalf("missing expected text in %q", got)
	}
	if idxFirst < idxSecond {
		t.Errorf("content-stream order: 'Second' (emitted first) should precede 'First', got: %q", got)
	}
}

// TestExtractStringVisualOrderNoMarkedContent verifies that without BDC/BMC,
// the same stream is re-sorted into visual order (First at Y=700 before
// Second at Y=680), regardless of emission order.
func TestExtractStringVisualOrderNoMarkedContent(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		// Same content, but plain Tj with no BDC wrappers.
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(680), "Td",
		String("Second"), "Tj",
		"ET",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("First"), "Tj",
		"ET",
	)
	pg.content = cs
	pg.loaded = true

	// No marked content → preserveContentOrder=false → visual sort.
	got, err := pg.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	idxSecond := strings.Index(got, "Second")
	idxFirst := strings.Index(got, "First")
	if idxSecond < 0 || idxFirst < 0 {
		t.Fatalf("missing expected text in %q", got)
	}
	if idxSecond < idxFirst {
		t.Errorf("visual sort: 'First' (Y=700, higher) should precede 'Second' (Y=680), got: %q", got)
	}
}

func TestStructTreeAlreadyOrdered(t *testing.T) {
	// Leading, unknown and untagged MCIDs do not introduce a decrease.
	// Compare ranks, not MCID values, and allow repeated ranks.
	order := map[int]int{8: 0, 2: 1}
	ids := []int{-1, 8, 99, 8, 2, -1}
	spans := make([]TextSpan, len(ids))
	meta := make([]spanMeta, len(ids))
	for i, id := range ids {
		spans[i] = TextSpan{mcid: id, discretionary: i == 2}
		meta[i] = spanMeta{mcid: id, discretionary: i == 2}
	}
	got := orderSpansByStructTree(spans, order)
	stream := orderMetaByStructTree(meta, order)
	if &got[0] != &spans[0] || &stream[0] != &meta[0] {
		t.Fatal("already ordered spans should reuse their backing arrays")
	}
	if !got[2].discretionary || !stream[2].discretionary {
		t.Fatal("lost a discretionary hyphen with unchanged neighbours")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		orderSpansByStructTree(spans, order)
		orderMetaByStructTree(meta, order)
	}); allocs != 0 {
		t.Errorf("already ordered paths allocated %.1f times per run", allocs)
	}

	last := len(ids) - 1
	spans[0].discretionary, spans[last].discretionary = true, true
	meta[0].discretionary, meta[last].discretionary = true, true
	got = orderSpansByStructTree(spans, order)
	stream = orderMetaByStructTree(meta, order)
	if got[0].discretionary || got[last].discretionary || stream[0].discretionary || stream[last].discretionary {
		t.Fatal("a boundary hyphen has no neighbour on one side")
	}
	if !spans[0].discretionary || !spans[last].discretionary || &stream[0] != &meta[0] {
		t.Fatal("expected unchanged input spans and in-place streaming metadata")
	}
}

func TestStructTreeRankDecrease(t *testing.T) {
	order := map[int]int{3: 0, 4: 1, 5: 2}
	ids := []int{-1, 4, 99, 4, 5, 3, -1}
	spans := make([]TextSpan, len(ids))
	meta := make([]spanMeta, len(ids))
	for i, id := range ids {
		spans[i] = TextSpan{mcid: id, X: float64(i), discretionary: true}
		meta[i] = spanMeta{mcid: id, start: i, discretionary: true}
	}
	got := orderSpansByStructTree(spans, order)
	stream := orderMetaByStructTree(meta, order)
	// Leading unresolved spans stay first. Unknown MCIDs follow the
	// previous rank and equal ranks stay in their original order.
	for i, src := range []int{0, 5, 6, 1, 2, 3, 4} {
		if int(got[i].X) != src || stream[i].start != src {
			t.Errorf("index %d: span source %v, metadata source %d, want %d", i, got[i].X, stream[i].start, src)
		}
		want := src == 2 || src == 3
		if got[i].discretionary != want || stream[i].discretionary != want {
			t.Errorf("source %d: expected discretionary = %v", src, want)
		}
	}
}
