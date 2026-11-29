package pdf

import (
	"strings"
	"testing"
)

// ─── mcStack ──────────────────────────────────────────────────────────────────

func TestMCStackPushPop(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Span"})
	s.push(mcFrame{tag: "P"})
	f, ok := s.pop()
	if !ok || f.tag != "P" {
		t.Errorf("pop: got tag=%q ok=%v, want P/true", f.tag, ok)
	}
	f, ok = s.pop()
	if !ok || f.tag != "Span" {
		t.Errorf("pop: got tag=%q ok=%v, want Span/true", f.tag, ok)
	}
	_, ok = s.pop()
	if ok {
		t.Error("pop on empty stack should return false")
	}
}

func TestMCStackSuppressArtifact(t *testing.T) {
	var s mcStack
	if s.suppressGlyphs(ExtractionOptions{}) {
		t.Error("empty stack should not suppress")
	}
	s.push(mcFrame{tag: "Artifact", isArtifact: true})
	if !s.suppressGlyphs(ExtractionOptions{}) {
		t.Error("Artifact frame should suppress")
	}
	s.pop()
	if s.suppressGlyphs(ExtractionOptions{}) {
		t.Error("after pop, should not suppress")
	}
}

func TestMCStackSuppressActualText(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Span", hasActualText: true, actualText: "fi"})
	if !s.suppressGlyphs(ExtractionOptions{}) {
		t.Error("ActualText frame should suppress glyph output")
	}
}

func TestMCStackCaptureStart(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Span", hasActualText: true, actualText: "fi"})
	s.captureStart(10, 20)
	f := s.frames[0]
	if !f.startCaptured || f.startX != 10 || f.startY != 20 {
		t.Errorf("captureStart: got x=%.0f y=%.0f captured=%v", f.startX, f.startY, f.startCaptured)
	}
	// Second captureStart should not overwrite.
	s.captureStart(99, 99)
	if s.frames[0].startX != 10 {
		t.Error("captureStart should not overwrite already-captured start")
	}
}

func TestMCStackNestedActualText(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "P"})
	s.push(mcFrame{tag: "Span", hasActualText: true, actualText: "outer"})
	s.push(mcFrame{tag: "Span", hasActualText: true, actualText: "inner"})

	// captureStart should set startCaptured on the innermost frame.
	s.captureStart(5, 15)
	if s.frames[2].startCaptured != true || s.frames[2].startX != 5 {
		t.Error("captureStart should target innermost ActualText frame")
	}
	if s.frames[1].startCaptured {
		t.Error("outer ActualText frame should not have been captured yet")
	}
}

// ─── pdfStringToUnicode ───────────────────────────────────────────────────────

func TestPDFStringToUnicodeUTF16BE(t *testing.T) {
	// "AB" encoded as UTF-16BE with BOM.
	b := []byte{0xFE, 0xFF, 0x00, 0x41, 0x00, 0x42}
	got := pdfStringToUnicode(String(b))
	if got != "AB" {
		t.Errorf("UTF-16BE: got %q, want %q", got, "AB")
	}
}

func TestPDFStringToUnicodeUTF8BOM(t *testing.T) {
	b := []byte{0xEF, 0xBB, 0xBF, 'H', 'i'}
	got := pdfStringToUnicode(String(b))
	if got != "Hi" {
		t.Errorf("UTF-8 BOM: got %q, want %q", got, "Hi")
	}
}

func TestPDFStringToUnicodePDFDoc(t *testing.T) {
	// 0x80 in PDFDocEncoding is U+2022 BULLET.
	b := []byte{0x41, 0x80, 0x42}
	got := pdfStringToUnicode(String(b))
	if got != "A\u2022B" {
		t.Errorf("PDFDocEncoding: got %q, want %q", got, "A\u2022B")
	}
}

func TestPDFStringToUnicodeEmpty(t *testing.T) {
	got := pdfStringToUnicode(String(nil))
	if got != "" {
		t.Errorf("empty: got %q", got)
	}
}

func TestPDFStringToUnicodeName(t *testing.T) {
	got := pdfStringToUnicode(Name("Hello"))
	if got != "Hello" {
		t.Errorf("Name: got %q", got)
	}
}

// ─── pdfDocEncoding ───────────────────────────────────────────────────────────

func TestPDFDocEncodingSpot(t *testing.T) {
	cases := []struct {
		b    byte
		want rune
	}{
		{0x41, 'A'},
		{0x80, 0x2022}, // bullet
		{0x84, 0x2014}, // em dash
		{0x93, 0xFB01}, // fi ligature
		{0xA0, 0x00A0}, // non-breaking space
		{0xFF, 0x00FF}, // ÿ
		{0x7F, 0xFFFD}, // undefined
		{0x9F, 0xFFFD}, // undefined
		{0x00, 0xFFFD}, // undefined
	}
	for _, c := range cases {
		got := pdfDocEncoding[c.b]
		if got != c.want {
			t.Errorf("pdfDocEncoding[0x%02X] = U+%04X, want U+%04X", c.b, got, c.want)
		}
	}
}

// ─── resolveBDCProps ──────────────────────────────────────────────────────────

func TestResolveBDCPropsInlineDict(t *testing.T) {
	d := Dict{Name("ActualText"): String("fi")}
	got := resolveBDCProps(d, nil, nil)
	if _, ok := got[Name("ActualText")]; !ok {
		t.Error("inline dict should be returned as-is")
	}
}

func TestResolveBDCPropsNameLookup(t *testing.T) {
	// Build a minimal Document with a Properties sub-dict in Resources.
	props := Dict{Name("MC0"): Dict{Name("MCID"): Integer(7)}}
	resources := Dict{Name("Properties"): props}
	// resolveBDCProps with a Name key.
	got := resolveBDCProps(Name("MC0"), resources, &Document{})
	if got == nil {
		t.Fatal("expected non-nil dict for MC0")
	}
	if asInt(got[Name("MCID")]) != 7 {
		t.Errorf("MCID: got %v, want 7", got[Name("MCID")])
	}
}

// ─── buildMCFrame ─────────────────────────────────────────────────────────────

func TestBuildMCFrameArtifact(t *testing.T) {
	f := buildMCFrame("Artifact", nil, nil)
	if !f.isArtifact {
		t.Error("Artifact tag should set isArtifact")
	}
	if f.hasActualText {
		t.Error("Artifact frame should not have ActualText")
	}
}

func TestBuildMCFrameInlineActualText(t *testing.T) {
	props := Dict{
		Name("ActualText"): String("\xFE\xFF\x00f\x00i"), // UTF-16BE "fi"
	}
	f := buildMCFrame("Span", props, nil)
	if !f.hasActualText {
		t.Error("expected hasActualText=true")
	}
	if f.actualText != "fi" {
		t.Errorf("actualText: got %q, want %q", f.actualText, "fi")
	}
}

func TestBuildMCFrameMCIDLookup(t *testing.T) {
	props := Dict{Name("MCID"): Integer(3)}
	mcidMap := map[int]string{3: "ffl"}
	f := buildMCFrame("Span", props, mcidMap)
	if !f.hasActualText {
		t.Error("expected hasActualText=true from MCID map")
	}
	if f.actualText != "ffl" {
		t.Errorf("actualText: got %q, want %q", f.actualText, "ffl")
	}
}

func TestBuildMCFrameNoActualText(t *testing.T) {
	props := Dict{Name("MCID"): Integer(99)}
	f := buildMCFrame("Span", props, nil)
	if f.hasActualText {
		t.Error("should not have ActualText when MCID not in map")
	}
}

// ─── Extractor: BDC/EMC ActualText round-trip ─────────────────────────────────

// buildMinimalPage creates a Page with a fallback font so we can run the
// extractor without a real Document.
func buildMinimalPage() *Page {
	return &Page{
		doc:       &Document{pools: newPools()},
		fonts:     map[Name]*Font{Name("F1"): fallbackFont()},
		Resources: Dict{},
	}
}

func TestExtractorActualTextInline(t *testing.T) {
	// Content stream: set font, begin text object, use BDC with ActualText "fi",
	// show the ligature glyph (0xFB), end BDC, end text object.
	// The extractor should emit "fi", not the glyph.
	//
	// /Span << /ActualText (fi) >> BDC
	//   BT /F1 12 Tf 100 700 Td (\xFB) Tj ET
	// EMC

	actualTextDict := Dict{Name("ActualText"): String("fi")}
	cs := buildCS(
		Name("Span"), actualTextDict, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(100), Integer(700), "Td",
		String("\xFB"), "Tj",
		"ET",
		"EMC",
	)

	pg := buildMinimalPage()
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(cs); err != nil {
		t.Fatal(err)
	}
	if len(ex.spans) != 1 {
		t.Fatalf("expected 1 span, got %d: %v", len(ex.spans), ex.spans)
	}
	if ex.spans[0].Text != "fi" {
		t.Errorf("text: got %q, want %q", ex.spans[0].Text, "fi")
	}
}

func TestExtractorArtifactSuppressed(t *testing.T) {
	// Content inside /Artifact should be suppressed.
	cs := buildCS(
		Name("Artifact"), Dict{}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(750), "Td",
		String("Page 1"), "Tj",
		"ET",
		"EMC",
	)
	pg := buildMinimalPage()
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	if len(ex.spans) != 0 {
		t.Errorf("expected 0 spans (Artifact suppressed), got %d: %v", len(ex.spans), ex.spans)
	}
}

func TestExtractorMixedTaggedAndPlain(t *testing.T) {
	// Plain text before + ActualText span + plain text after.
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		// plain "Hello "
		Integer(72), Integer(700), "Td",
		String("Hello "), "Tj",
		// ActualText span for "ffi" ligature
		Name("Span"), Dict{Name("ActualText"): String("ffi")}, "BDC",
		String("\xFC"), "Tj", // some ligature glyph
		"EMC",
		// plain " world"
		String(" world"), "Tj",
		"ET",
	)
	pg := buildMinimalPage()
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)

	// Collect all text.
	var sb strings.Builder
	for _, s := range ex.spans {
		sb.WriteString(s.Text)
	}
	got := sb.String()
	if !strings.Contains(got, "Hello") {
		t.Errorf("missing 'Hello' in %q", got)
	}
	if !strings.Contains(got, "ffi") {
		t.Errorf("missing 'ffi' (ActualText) in %q", got)
	}
	if !strings.Contains(got, "world") {
		t.Errorf("missing 'world' in %q", got)
	}
}

func TestExtractorActualTextEmpty(t *testing.T) {
	// Empty ActualText = soft hyphen / discretionary; should emit nothing.
	cs := buildCS(
		Name("Span"), Dict{Name("ActualText"): String("")}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(100), Integer(700), "Td",
		String("\x2D"), "Tj",
		"ET",
		"EMC",
	)
	pg := buildMinimalPage()
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	for _, sp := range ex.spans {
		if sp.Text == "" {
			t.Error("should not emit empty ActualText span")
		}
	}
}

func TestExtractorActualTextFromMCIDMap(t *testing.T) {
	// ActualText comes from the structure tree map, not inline.
	mcidMap := map[int]string{5: "Ω"} // U+03A9 OHM SIGN
	props := Dict{Name("MCID"): Integer(5)}
	cs := buildCS(
		Name("Span"), props, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(100), Integer(700), "Td",
		String("\x57"), "Tj", // would decode as 'W' via fallback
		"ET",
		"EMC",
	)
	pg := buildMinimalPage()
	ex := newExtractor(pg, mcidMap, ExtractionOptions{})
	_ = ex.process(cs)
	if len(ex.spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(ex.spans))
	}
	if ex.spans[0].Text != "Ω" {
		t.Errorf("text: got %q, want %q", ex.spans[0].Text, "Ω")
	}
}

func TestExtractorNestedMCNoActualText(t *testing.T) {
	// Nested BDC/EMC without ActualText should not suppress anything.
	cs := buildCS(
		Name("P"), Dict{Name("MCID"): Integer(1)}, "BDC",
		Name("Span"), Dict{Name("MCID"): Integer(2)}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("Hello"), "Tj",
		"ET",
		"EMC",
		"EMC",
	)
	pg := buildMinimalPage()
	ex := newExtractor(pg, nil, ExtractionOptions{}) // no mcidMap → no ActualText
	_ = ex.process(cs)
	if len(ex.spans) == 0 {
		t.Error("expected spans for untagged BDC without ActualText")
	}
	if ex.spans[0].Text != "Hello" {
		t.Errorf("text: got %q, want %q", ex.spans[0].Text, "Hello")
	}
}

// ─── Structure tree walker ────────────────────────────────────────────────────

func TestWalkStructNodeSingleMCR(t *testing.T) {
	pageRef := Ref{Num: 5, Gen: 0}

	// /StructElem with /ActualText containing one MCR for our page.
	se := Dict{
		Name("Type"):       Name("StructElem"),
		Name("S"):          Name("Span"),
		Name("ActualText"): String("fi"),
		Name("K"): Dict{
			Name("Type"): Name("MCR"),
			Name("Pg"):   pageRef,
			Name("MCID"): Integer(3),
		},
	}
	idx := &structIndex{
		mcidMaps:    make(map[Ref]map[int]string),
		covered:     make(map[Ref]bool),
		order:       make(map[Ref]map[int]int),
		nextOrder:   make(map[Ref]int),
		orphanOrder: make(map[int]int),
		orphanMCIDs: make(map[int]string)}
	walkStructTreeOnce(nil, se, Ref{}, "", idx, 0)
	if got := idx.mcidMaps[pageRef][3]; got != "fi" {
		t.Errorf("MCID 3: got %q, want %q", got, "fi")
	}
}

func TestWalkStructNodeInheritedActualText(t *testing.T) {
	pageRef := Ref{Num: 2, Gen: 0}

	// Parent SE has ActualText; child SE overrides for one MCR.
	inner := Dict{
		Name("Type"):       Name("StructElem"),
		Name("S"):          Name("Span"),
		Name("ActualText"): String("ffl"),
		Name("K"): Dict{
			Name("Type"): Name("MCR"),
			Name("Pg"):   pageRef,
			Name("MCID"): Integer(10),
		},
	}
	outer := Dict{
		Name("Type"):       Name("StructElem"),
		Name("S"):          Name("P"),
		Name("ActualText"): String("outer"),
		Name("K"): Array{
			inner,
			Dict{
				Name("Type"): Name("MCR"),
				Name("Pg"):   pageRef,
				Name("MCID"): Integer(11),
			},
		},
	}
	idx := &structIndex{mcidMaps: make(map[Ref]map[int]string), covered: make(map[Ref]bool), order: make(map[Ref]map[int]int), nextOrder: make(map[Ref]int), orphanOrder: make(map[int]int), orphanMCIDs: make(map[int]string)}
	walkStructTreeOnce(nil, outer, Ref{}, "", idx, 0)

	if got := idx.mcidMaps[pageRef][10]; got != "ffl" {
		t.Errorf("MCID 10 (inner override): got %q, want %q", got, "ffl")
	}
	if got := idx.mcidMaps[pageRef][11]; got != "outer" {
		t.Errorf("MCID 11 (inherited): got %q, want %q", got, "outer")
	}
}

func TestWalkStructNodeWrongPage(t *testing.T) {
	pageRef := Ref{Num: 3, Gen: 0}
	otherPage := Ref{Num: 7, Gen: 0}

	se := Dict{
		Name("Type"):       Name("StructElem"),
		Name("ActualText"): String("fi"),
		Name("K"): Dict{
			Name("Type"): Name("MCR"),
			Name("Pg"):   otherPage, // wrong page
			Name("MCID"): Integer(1),
		},
	}
	idx := &structIndex{mcidMaps: make(map[Ref]map[int]string), covered: make(map[Ref]bool), order: make(map[Ref]map[int]int), nextOrder: make(map[Ref]int), orphanOrder: make(map[int]int), orphanMCIDs: make(map[int]string)}
	walkStructTreeOnce(nil, se, Ref{}, "", idx, 0)
	if _, exists := idx.mcidMaps[pageRef][1]; exists {
		t.Error("MCR on wrong page should not be included")
	}
	if got := idx.mcidMaps[otherPage][1]; got != "fi" {
		t.Errorf("MCR should be bucketed under its actual page: got %q, want %q", got, "fi")
	}
}

func TestWalkStructNodeArray(t *testing.T) {
	pageRef := Ref{Num: 1, Gen: 0}
	kids := Array{
		Dict{
			Name("Type"):       Name("StructElem"),
			Name("ActualText"): String("A"),
			Name("K"): Dict{
				Name("Type"): Name("MCR"),
				Name("Pg"):   pageRef,
				Name("MCID"): Integer(0),
			},
		},
		Dict{
			Name("Type"):       Name("StructElem"),
			Name("ActualText"): String("B"),
			Name("K"): Dict{
				Name("Type"): Name("MCR"),
				Name("Pg"):   pageRef,
				Name("MCID"): Integer(1),
			},
		},
	}
	idx := &structIndex{mcidMaps: make(map[Ref]map[int]string), covered: make(map[Ref]bool), order: make(map[Ref]map[int]int), nextOrder: make(map[Ref]int), orphanOrder: make(map[int]int), orphanMCIDs: make(map[int]string)}
	walkStructTreeOnce(nil, kids, Ref{}, "", idx, 0)
	result := idx.mcidMaps[pageRef]
	if result[0] != "A" || result[1] != "B" {
		t.Errorf("result = %v, want {0:A 1:B}", result)
	}
}

func TestWalkStructNodeNoActualText(t *testing.T) {
	// MCRs without any ancestor /ActualText should not appear in the map.
	pageRef := Ref{Num: 1, Gen: 0}
	se := Dict{
		Name("Type"): Name("StructElem"),
		Name("S"):    Name("P"),
		// No /ActualText
		Name("K"): Dict{
			Name("Type"): Name("MCR"),
			Name("Pg"):   pageRef,
			Name("MCID"): Integer(42),
		},
	}
	idx := &structIndex{mcidMaps: make(map[Ref]map[int]string), covered: make(map[Ref]bool), order: make(map[Ref]map[int]int), nextOrder: make(map[Ref]int), orphanOrder: make(map[int]int), orphanMCIDs: make(map[int]string)}
	walkStructTreeOnce(nil, se, Ref{}, "", idx, 0)
	if _, exists := idx.mcidMaps[pageRef][42]; exists {
		t.Error("MCR without ActualText ancestor should not be in result")
	}
	// The page should still be marked as covered, even with no ActualText.
	if !idx.covered[pageRef] {
		t.Error("expected page to be marked covered even without ActualText")
	}
}

// ─── Helper: build a content stream from a mixed list of operands + operators ─

// buildCS serialises a mixed list of PDF operands and operator strings into a
// content stream that the Parser can read back.
//
// Type mapping:
//
//	string  → bare keyword / operator  (e.g. "BT", "Tj", "BDC")
//	Name    → /name operand            (e.g. Name("Span"), Name("F1"))
//	String  → PDF literal string       (e.g. String("hello"))
//	Integer → integer                  (e.g. Integer(12))
//	Real    → real                     (e.g. Real(3.14))
//	Dict    → inline dict              (e.g. Dict{...})
//	Array   → inline array             (e.g. Array{...})
func buildCS(items ...interface{}) []byte {
	var sb strings.Builder
	for _, item := range items {
		switch v := item.(type) {
		case string:
			// Bare keyword / operator — no leading slash.
			sb.WriteByte(' ')
			sb.WriteString(v)
			sb.WriteByte('\n')
		case Name:
			// Name operand — with leading slash.
			sb.WriteByte('/')
			sb.WriteString(string(v))
			sb.WriteByte(' ')
		case String:
			sb.WriteByte('(')
			for _, b := range []byte(v) {
				if b == '(' || b == ')' || b == '\\' {
					sb.WriteByte('\\')
				}
				sb.WriteByte(b)
			}
			sb.WriteByte(')')
			sb.WriteByte(' ')
		case Integer:
			sb.WriteString(intToStr(int64(v)))
			sb.WriteByte(' ')
		case Real:
			sb.WriteString(floatToStr(float64(v)))
			sb.WriteByte(' ')
		case Dict:
			sb.WriteString("<<")
			for k, val := range v {
				sb.WriteByte('/')
				sb.WriteString(string(k))
				sb.WriteByte(' ')
				writeObj(&sb, val)
			}
			sb.WriteString(">> ")
		case Array:
			sb.WriteByte('[')
			for _, el := range v {
				writeObj(&sb, el)
			}
			sb.WriteString("] ")
		}
	}
	return []byte(sb.String())
}

func writeObj(sb *strings.Builder, obj Object) {
	switch v := obj.(type) {
	case Name:
		sb.WriteByte('/')
		sb.WriteString(string(v))
		sb.WriteByte(' ')
	case String:
		sb.WriteByte('(')
		sb.Write([]byte(v))
		sb.WriteByte(')')
		sb.WriteByte(' ')
	case Integer:
		sb.WriteString(intToStr(int64(v)))
		sb.WriteByte(' ')
	case Real:
		sb.WriteString(floatToStr(float64(v)))
		sb.WriteByte(' ')
	case Dict:
		sb.WriteString("<<")
		for k, val := range v {
			sb.WriteByte('/')
			sb.WriteString(string(k))
			sb.WriteByte(' ')
			writeObj(sb, val)
		}
		sb.WriteString(">> ")
	}
}

func intToStr(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	buf := [20]byte{}
	i := 20
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func floatToStr(f float64) string {
	// Minimal float formatter sufficient for test coordinates.
	i := int64(f * 100)
	whole := i / 100
	frac := i % 100
	if frac < 0 {
		frac = -frac
	}
	return intToStr(whole) + "." + intToStr(frac)
}
