package pdf

// This file implements two complementary mechanisms for exploiting tagged PDF
// content in text extraction:
//
//  1. Inline marked content (content stream operators BMC/BDC/EMC):
//     - /Artifact spans are suppressed entirely.
//     - /ActualText properties override the decoded glyph output, giving
//       correct Unicode for ligatures, custom glyphs, soft hyphens, etc.
//
//  2. Structure tree ActualText (document-level):
//     - The /StructTreeRoot in the catalog carries a tree of logical structure
//       elements (SE). Each SE may have an /ActualText attribute and zero or
//       more Marked Content References (MCR) identified by integer MCIDs.
//     - We index the tree once per document. For discretionary hyphens
//       we also verify the direct parent link before joining lines.
//
// The two mechanisms are complementary: some generators put ActualText inline
// in the BDC dict, others put it only in the structure tree.

// ─── Marked content stack ────────────────────────────────────────────────────

// mcFrame represents one nesting level of marked content (BDC/BMC … EMC).
type mcFrame struct {
	tag Name

	artifactType Name // /Type from the BDC properties dict; "" = untyped

	actualText string

	mcid int

	// startX/Y: text-space origin at the moment the first text-showing
	// operator runs inside this frame. Captured lazily so that BDC operators
	// that appear outside BT…ET still work.
	startX, startY float64

	// isArtifact: frame represents decorative / pagination content.
	isArtifact bool

	// hasActualText: an /ActualText value was found for this frame.
	// The glyph operators inside still run (so Tm advances correctly),
	// but their Unicode output is discarded. At EMC time we emit one
	// TextSpan with actualText at the position captured below.
	hasActualText bool

	// hasMCID/mcid: this frame's own /MCID, if its BDC properties dict
	// carried one — independent of whether an ActualText mapping was
	// found for it. Recorded so spans emitted while this frame is active
	// can be tagged with the MCID that (via the structure tree) determines
	// their authoritative reading-order position; see mcStack.currentMCID
	// and the "Structure tree ordering" section in content.go.
	hasMCID       bool
	startCaptured bool
}

// mcStack is the marked-content nesting stack maintained by the extractor.
type mcStack struct{ frames []mcFrame }

func (s *mcStack) push(f mcFrame) { s.frames = append(s.frames, f) }

func (s *mcStack) pop() (mcFrame, bool) {
	n := len(s.frames)
	if n == 0 {
		return mcFrame{}, false
	}
	f := s.frames[n-1]
	s.frames = s.frames[:n-1]
	return f, true
}

// suppressGlyphs reports whether glyph output from a text-showing operator
// should be discarded. This is true in two distinct situations:
//
//  1. An enclosing frame is an /Artifact whose type is not
//     permitted by opts. The text matrix is still advanced so that subsequent
//     unsuppressed text lands in the correct position.
//
//  2. Any enclosing frame has /ActualText. Individual glyph runs are dropped
//     in favour of the single ActualText span emitted at EMC time.
//
// These two cases are intentionally kept separate — artifact suppression is
// caller-configurable, ActualText glyph suppression is always active.
func (s *mcStack) suppressGlyphs(opts ExtractionOptions) bool {
	return s.suppressesArtifact(opts) || s.insideActualText()
}

// Replacement text and Form XObjects can emit text outside the ordinary
// glyph path, so they also need to respect enclosing artifact filters.
func (s *mcStack) suppressesArtifact(opts ExtractionOptions) bool {
	for i := range s.frames {
		if s.frames[i].isArtifact && !artifactAllowed(s.frames[i].artifactType, opts) {
			return true
		}
	}
	return false
}

// activeArtifactType returns the artifact type of the innermost active
// artifact frame, and whether we are currently inside any artifact frame.
// Used to tag TextSpans produced inside allowed artifact sequences.
func (s *mcStack) activeArtifactType() (Name, bool) {
	for i := len(s.frames) - 1; i >= 0; i-- {
		if s.frames[i].isArtifact {
			return s.frames[i].artifactType, true
		}
	}
	return "", false
}

// insideActualText reports whether any enclosing frame has /ActualText active.
// Used to distinguish "suppress because ActualText" from "suppress because Artifact".
func (s *mcStack) insideActualText() bool {
	for i := range s.frames {
		if s.frames[i].hasActualText {
			return true
		}
	}
	return false
}

// currentMCID returns the MCID of the innermost active frame that carries
// one, and whether such a frame exists. Per PDF's marked-content model, a
// glyph's MCID (when it has one at all) is the one declared by the
// nearest enclosing BDC — an outer frame's MCID never applies to content
// nested inside a more specific, differently-tagged inner frame.
func (s *mcStack) currentMCID() (mcid int, ok bool) {
	for i := len(s.frames) - 1; i >= 0; i-- {
		if s.frames[i].hasMCID {
			return s.frames[i].mcid, true
		}
	}
	return 0, false
}

// captureStart records x, y as the start position of the innermost ActualText
// frame that has not yet captured a start position.
func (s *mcStack) captureStart(x, y float64) {
	for i := len(s.frames) - 1; i >= 0; i-- {
		if s.frames[i].hasActualText && !s.frames[i].startCaptured {
			s.frames[i].startX = x
			s.frames[i].startY = y
			s.frames[i].startCaptured = true
			return
		}
	}
}

// ─── BDC property resolution ──────────────────────────────────────────────────

// resolveBDCProps returns the effective properties dict for a BDC operator.
// The second BDC operand is either an inline Dict or a Name key into the
// page's /Resources/Properties sub-dict.
func resolveBDCProps(arg Object, resources Dict, doc *Document) Dict {
	switch v := arg.(type) {
	case Dict:
		return v
	case Name:
		propsObj, _ := doc.DictGet(resources, Name("Properties"))
		propsDict := doc.resolveToDict(propsObj)
		if propsDict == nil {
			return nil
		}
		obj, _ := doc.DictGet(propsDict, v)
		return doc.resolveToDict(obj)
	case Ref:
		return doc.resolveToDict(v)
	}
	return nil
}

// buildMCFrame constructs an mcFrame for a BDC/BMC operator.
// mcidMap (may be nil) maps MCID integers to ActualText from the structure tree.
func buildMCFrame(tag Name, props Dict, mcidMap map[int]string) mcFrame {
	f := mcFrame{tag: tag}

	if tag == "Artifact" {
		f.isArtifact = true
		// Parse the /Type property to distinguish artifact subtypes
		// (Pagination, Layout, Page, Background). An absent /Type means the
		// artifact is untyped — stored as the empty string.
		if props != nil {
			f.artifactType = asName(props[Name("Type")])
		}
		return f
	}

	if props == nil {
		return f
	}

	// Record this frame's own /MCID, if any, regardless of whether an
	// ActualText mapping is found for it below — spans need it purely for
	// structure-tree-order tagging, independent of ActualText.
	if mcidObj, ok := props[Name("MCID")]; ok {
		f.hasMCID = true
		f.mcid = int(asInt(mcidObj))
	}

	// 1. Inline /ActualText in the BDC properties dict.
	if at, ok := props[Name("ActualText")]; ok {
		f.actualText = pdfStringToUnicode(at)
		// Preserve discretionary glyphs and geometry until layout confirms a wrap.
		if f.actualText != "" {
			f.hasActualText = f.actualText != softHyphen
			return f
		}
	}

	// 2. Structure tree ActualText looked up by /MCID.
	if f.hasMCID && mcidMap != nil {
		// The map includes inherited and orphaned values. Keep the
		// visible glyph until we can verify its own parent and layout.
		if text := mcidMap[f.mcid]; text != "" && text != softHyphen {
			f.actualText = text
			f.hasActualText = true
		}
	}

	return f
}

// ─── PDF string → Go string ───────────────────────────────────────────────────

// pdfStringToUnicode converts a PDF String (or Name) object to a Go string.
// PDF strings may be encoded as:
//   - UTF-16BE with BOM 0xFE 0xFF (most common for /ActualText, /T, /TU, etc.)
//   - UTF-8 with BOM 0xEF 0xBB 0xBF (PDF 2.0)
//   - PDFDocEncoding (essentially ISO-8859-1 with specific 0x00–0x1F / 0x80–0x9F overrides)
func pdfStringToUnicode(obj Object) string {
	var b []byte
	switch v := obj.(type) {
	case String:
		b = []byte(v)
	case Name:
		return string(v)
	default:
		return ""
	}
	if len(b) == 0 {
		return ""
	}
	// UTF-16BE BOM
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		return decodeUTF16BE(b[2:])
	}
	// UTF-8 BOM (PDF 2.0)
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return string(b[3:])
	}
	// PDFDocEncoding
	return pdfDocDecode(b)
}

// pdfDocDecode decodes a PDFDocEncoding byte slice.
func pdfDocDecode(b []byte) string {
	runes := make([]rune, len(b))
	for i, x := range b {
		runes[i] = pdfDocEncoding[x]
	}
	return string(runes)
}

// pdfDocEncoding maps byte values to Unicode code points per PDF spec Annex D.
// Ranges 0x00–0x07, 0x10–0x17, 0x7F, 0x9F map to U+FFFD (undefined).
var pdfDocEncoding = [256]rune{
	// 0x00–0x07: undefined
	0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD,
	// 0x08–0x0F: PDF-specific diacritical marks
	0x02D8, 0x02C7, 0x02C6, 0x02D9, 0x02DD, 0x02DB, 0x02DA, 0x02DC,
	// 0x10–0x17: undefined
	0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD, 0xFFFD,
	// 0x18–0x1F: repeated PDF-specific diacritical marks
	0x02D8, 0x02C7, 0x02C6, 0x02D9, 0x02DD, 0x02DB, 0x02DA, 0x02DC,
	// 0x20–0x7E: identical to ASCII / Latin-1
	0x0020, 0x0021, 0x0022, 0x0023, 0x0024, 0x0025, 0x0026, 0x0027,
	0x0028, 0x0029, 0x002A, 0x002B, 0x002C, 0x002D, 0x002E, 0x002F,
	0x0030, 0x0031, 0x0032, 0x0033, 0x0034, 0x0035, 0x0036, 0x0037,
	0x0038, 0x0039, 0x003A, 0x003B, 0x003C, 0x003D, 0x003E, 0x003F,
	0x0040, 0x0041, 0x0042, 0x0043, 0x0044, 0x0045, 0x0046, 0x0047,
	0x0048, 0x0049, 0x004A, 0x004B, 0x004C, 0x004D, 0x004E, 0x004F,
	0x0050, 0x0051, 0x0052, 0x0053, 0x0054, 0x0055, 0x0056, 0x0057,
	0x0058, 0x0059, 0x005A, 0x005B, 0x005C, 0x005D, 0x005E, 0x005F,
	0x0060, 0x0061, 0x0062, 0x0063, 0x0064, 0x0065, 0x0066, 0x0067,
	0x0068, 0x0069, 0x006A, 0x006B, 0x006C, 0x006D, 0x006E, 0x006F,
	0x0070, 0x0071, 0x0072, 0x0073, 0x0074, 0x0075, 0x0076, 0x0077,
	0x0078, 0x0079, 0x007A, 0x007B, 0x007C, 0x007D, 0x007E,
	// 0x7F: undefined
	0xFFFD,
	// 0x80–0x9E: PDF-specific typographic characters
	0x2022, // •  BULLET
	0x2020, // †  DAGGER
	0x2021, // ‡  DOUBLE DAGGER
	0x2026, // …  HORIZONTAL ELLIPSIS
	0x2014, // —  EM DASH
	0x2013, // –  EN DASH
	0x0192, // ƒ  LATIN SMALL LETTER F WITH HOOK
	0x2044, // ⁄  FRACTION SLASH
	0x2039, // ‹  SINGLE LEFT-POINTING ANGLE QUOTATION MARK
	0x203A, // ›  SINGLE RIGHT-POINTING ANGLE QUOTATION MARK
	0x2212, // −  MINUS SIGN
	0x2030, // ‰  PER MILLE SIGN
	0x201E, // „  DOUBLE LOW-9 QUOTATION MARK
	0x201C, // "  LEFT DOUBLE QUOTATION MARK
	0x201D, // "  RIGHT DOUBLE QUOTATION MARK
	0x2018, // '  LEFT SINGLE QUOTATION MARK
	0x2019, // '  RIGHT SINGLE QUOTATION MARK
	0x201A, // ‚  SINGLE LOW-9 QUOTATION MARK
	0x2122, // ™  TRADE MARK SIGN
	0xFB01, // ﬁ  LATIN SMALL LIGATURE FI
	0xFB02, // ﬂ  LATIN SMALL LIGATURE FL
	0x0141, // Ł  LATIN CAPITAL LETTER L WITH STROKE
	0x0152, // Œ  LATIN CAPITAL LIGATURE OE
	0x0160, // Š  LATIN CAPITAL LETTER S WITH CARON
	0x0178, // Ÿ  LATIN CAPITAL LETTER Y WITH DIAERESIS
	0x017D, // Ž  LATIN CAPITAL LETTER Z WITH CARON
	0x0131, // ı  LATIN SMALL LETTER DOTLESS I
	0x0142, // ł  LATIN SMALL LETTER L WITH STROKE
	0x0153, // œ  LATIN SMALL LIGATURE OE
	0x0161, // š  LATIN SMALL LETTER S WITH CARON
	0x017E, // ž  LATIN SMALL LETTER Z WITH CARON
	// 0x9F: undefined
	0xFFFD,
	// 0xA0–0xFF: same as Latin-1 / Unicode
	0x00A0, 0x00A1, 0x00A2, 0x00A3, 0x00A4, 0x00A5, 0x00A6, 0x00A7,
	0x00A8, 0x00A9, 0x00AA, 0x00AB, 0x00AC, 0x00AD, 0x00AE, 0x00AF,
	0x00B0, 0x00B1, 0x00B2, 0x00B3, 0x00B4, 0x00B5, 0x00B6, 0x00B7,
	0x00B8, 0x00B9, 0x00BA, 0x00BB, 0x00BC, 0x00BD, 0x00BE, 0x00BF,
	0x00C0, 0x00C1, 0x00C2, 0x00C3, 0x00C4, 0x00C5, 0x00C6, 0x00C7,
	0x00C8, 0x00C9, 0x00CA, 0x00CB, 0x00CC, 0x00CD, 0x00CE, 0x00CF,
	0x00D0, 0x00D1, 0x00D2, 0x00D3, 0x00D4, 0x00D5, 0x00D6, 0x00D7,
	0x00D8, 0x00D9, 0x00DA, 0x00DB, 0x00DC, 0x00DD, 0x00DE, 0x00DF,
	0x00E0, 0x00E1, 0x00E2, 0x00E3, 0x00E4, 0x00E5, 0x00E6, 0x00E7,
	0x00E8, 0x00E9, 0x00EA, 0x00EB, 0x00EC, 0x00ED, 0x00EE, 0x00EF,
	0x00F0, 0x00F1, 0x00F2, 0x00F3, 0x00F4, 0x00F5, 0x00F6, 0x00F7,
	0x00F8, 0x00F9, 0x00FA, 0x00FB, 0x00FC, 0x00FD, 0x00FE, 0x00FF,
}

// ─── Structure tree ActualText map ───────────────────────────────────────────
//
// BuildMCIDMap and StructTreeCoversPage are documented below; both are thin
// accessors over a whole-document structIndex computed exactly once and
// cached on the Document (see Document.structIndex). This replaced an
// earlier design that re-walked the entire structure tree from scratch on
// every single page — correct, but O(pages × tree size). For a small
// tagged PDF that's negligible; for a large, table-heavy multi-page
// document (thousands of Table/TR/TD structure elements, each page walking
// the whole thing again) it dominated total extraction time. Profiling a
// real 258-page tagged government document confirmed this directly: ~90%
// of CPU time was in map lookups inside the structure-tree walk, called
// twice per page (once each from BuildMCIDMap and StructTreeCoversPage) —
// 258 pages × a many-thousand-node tree, re-walked and re-resolved every
// time despite the tree never changing between pages.

// BuildMCIDMap returns the page's MCID→ActualText map. Returns nil if the
// document has no structure tree or no ActualText applies to this page.
//
// ActualText is inherited: if a parent structure element carries /ActualText,
// all descendant Marked Content References (MCR) on this page receive it,
// unless a descendant element overrides it with its own /ActualText.
func BuildMCIDMap(doc *Document, pageRef Ref) map[int]string {
	idx := doc.structIndex()
	m := idx.mcidMaps[pageRef]
	if len(idx.orphanMCIDs) > 0 {
		// Rare fallback: MCRs with no /Pg anywhere in their ancestor chain
		// (only occurs in malformed or genuinely single-page-oriented
		// trees) apply to every page, matching the old per-page design's
		// "no /Pg → conservatively include" default.
		merged := make(map[int]string, len(m)+len(idx.orphanMCIDs))
		for k, v := range idx.orphanMCIDs {
			merged[k] = v
		}
		for k, v := range m {
			merged[k] = v
		}
		m = merged
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// BuildMCIDOrder returns the page's MCID→rank map, giving each MCID its
// 0-based position in the order the structure tree's Marked Content
// References (or bare-integer /K entries) for this page were encountered
// during the tree walk — i.e. the tree's own intended reading-order
// sequence, independent of both visual position and content-stream order.
// Returns nil if the document has no structure tree, or no MCID on this
// page resolves to a rank.
//
// Like BuildMCIDMap, orphaned entries (no /Pg anywhere in their ancestor
// chain) are merged in as a fallback applying to every page. Orphan ranks
// come from their own, page-independent counter, so when both an orphan
// and a page-specific rank exist for the same document, the two rank
// spaces aren't truly interleaved relative to each other — an inherent
// limitation of this already-rare, already-malformed case (see
// recordMCID's doc comment), not something worth a more elaborate
// reconciliation.
func BuildMCIDOrder(doc *Document, pageRef Ref) map[int]int {
	idx := doc.structIndex()
	m := idx.order[pageRef]
	if len(idx.orphanOrder) > 0 {
		merged := make(map[int]int, len(m)+len(idx.orphanOrder))
		for k, v := range idx.orphanOrder {
			merged[k] = v
		}
		for k, v := range m {
			merged[k] = v
		}
		m = merged
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// StructTreeCoversPage reports whether the document's structure tree
// contains at least one Marked Content Reference (MCR) pointing at pageRef —
// i.e., whether this specific page is actually part of the tagged content,
// as opposed to merely sharing a catalog with a document whose structure
// tree covers only other pages.
//
// This is deliberately different from Page.HasStructTree(), which only
// checks whether /StructTreeRoot exists anywhere in the catalog — a
// document-level, page-independent signal. Many real-world documents,
// especially government and institutional PDFs, carry some accessibility
// tagging (e.g. covering a table of contents or a title page) while leaving
// large sections of running body-text pages outside the structure tree
// entirely, using only content-stream marked content (BDC/EMC — often just
// /Artifact tags for running headers, with no corresponding structure
// element at all). For those pages, content-stream order remains the most
// reliable available signal even though the document as a whole has a
// structure tree. Using the document-level check to gate a per-page
// ordering decision conflates two unrelated questions and was the root
// cause of a real bug: a page with genuinely reliable marked-content
// ordering was silently forced into visual sort because an unrelated page
// elsewhere in the same document happened to be structurally tagged.
func StructTreeCoversPage(doc *Document, pageRef Ref) bool {
	idx := doc.structIndex()
	return idx.covered[pageRef] || idx.orphanCovered
}

// structIndex is the lazily-built, whole-document structure-tree index:
// for every page reference actually seen in the tree, its MCID→ActualText
// map (mirroring BuildMCIDMap's old per-page return value) and whether it
// has any structure-tree coverage at all (mirroring StructTreeCoversPage).
// orphanMCIDs/orphanCovered hold entries whose page couldn't be determined
// from /Pg anywhere in their ancestor chain — see BuildMCIDMap's doc comment.
type structIndex struct {
	parentTree  Object // for page-local discretionary hyphen checks
	mcidMaps    map[Ref]map[int]string
	covered     map[Ref]bool
	orphanMCIDs map[int]string

	// order/orphanOrder mirror mcidMaps/orphanMCIDs but record each MCID's
	// rank — its 0-based position in the order MCRs (or bare-integer /K
	// entries) for that page were encountered while walking the tree —
	// rather than ActualText. This is what lets BuildMCIDOrder answer "in
	// what sequence does the structure tree intend these MCIDs to be
	// read?", independent of both visual position and content-stream
	// order. nextOrder/nextOrphanOrder are the running counters used only
	// while building the index; harmless to leave populated afterward.
	order           map[Ref]map[int]int
	nextOrder       map[Ref]int
	orphanOrder     map[int]int
	nextOrphanOrder int
	orphanCovered   bool
}

// structIndex returns the document's structure-tree index, building it on
// first call and caching the result for the lifetime of the Document.
func (d *Document) structIndex() *structIndex {
	d.structIndexOnce.Do(func() {
		d.structIndexCache = buildStructIndex(d)
	})
	return d.structIndexCache
}

func buildStructIndex(doc *Document) *structIndex {
	catalog, err := doc.Catalog()
	if err != nil || catalog["StructTreeRoot"] == nil {
		return &structIndex{}
	}
	w := newStructWalker(doc)
	root, _ := doc.readStructureObject(catalog["StructTreeRoot"], structureRead{root: true}).(Dict)
	return w.indexRoot(root)
}

// Bound work separately from index growth. A shared subtree can be reached
// exponentially often even at modest depth. Only track the current path so
// a legitimately shared reference can inherit a different page or text.
type structWalker struct {
	doc       *Document
	idx       *structIndex
	active    map[int]bool
	scratch   Dict
	nodesLeft int
	mcidsLeft int
	textLeft  int
}

func newStructWalker(doc *Document) *structWalker {
	return &structWalker{
		doc:       doc,
		active:    make(map[int]bool),
		nodesLeft: 4 << 20,
		mcidsLeft: 1 << 20,
		textLeft:  16 << 20,
	}
}

func (w *structWalker) indexRoot(root Dict) *structIndex {
	w.idx = &structIndex{
		mcidMaps:    make(map[Ref]map[int]string),
		covered:     make(map[Ref]bool),
		orphanMCIDs: make(map[int]string),
		order:       make(map[Ref]map[int]int),
		nextOrder:   make(map[Ref]int),
		orphanOrder: make(map[int]int),
	}
	if !w.walk(root["K"], Ref{}, "", 0) {
		// A partial index could suppress glyphs or reorder only part of a page.
		// Fall back to the same behavior as an unindexed document.
		return &structIndex{}
	}
	w.idx.parentTree = root["ParentTree"]
	return w.idx
}

// Walk /K once, carrying /Pg and /ActualText down the tree. A zero Ref
// means no page was established by an ancestor. Return false on exhaustion
// so the caller can discard all partial results.
func (w *structWalker) walk(obj Object, inheritedPage Ref, inheritedActualText string, depth int) bool {
	if w.nodesLeft <= 0 || depth > 256 {
		return false
	}
	w.nodesLeft--
	if ref, ok := obj.(Ref); ok {
		if w.active[ref.Num] {
			return true
		}
		w.active[ref.Num] = true
		defer delete(w.active, ref.Num)
		// Extract all parent fields before descending into /K. Only the
		// outer map is reused. Cached and nested dictionaries stay intact.
		if w.scratch == nil || len(w.scratch) > maxScratchDictEntries {
			w.scratch = make(Dict, 8)
		}
		obj = w.doc.readStructureObject(ref, structureRead{scratch: w.scratch})
	}

	switch v := obj.(type) {

	case Array:
		for _, item := range v {
			if !w.walk(item, inheritedPage, inheritedActualText, depth+1) {
				return false
			}
		}

	case Dict:
		switch asName(dictGet(v, Name("Type"))) {

		case "MCR":
			page := inheritedPage
			if pgRef, ok := v[Name("Pg")].(Ref); ok {
				page = pgRef
			}
			mcid := int(asInt(v[Name("MCID")]))
			return w.record(page, mcid, inheritedActualText)

		case "OBJR":
			// Object Reference (e.g. annotation) — no MCIDs here.

		default:
			// Structure element (or the root itself, which has no /Type).
			// Track /Pg inheritance and /ActualText inheritance together,
			// then recurse into /K (kids).
			page := inheritedPage
			if pgRef, ok := v[Name("Pg")].(Ref); ok {
				page = pgRef
			}
			actualText := inheritedActualText
			if at, ok := v[Name("ActualText")]; ok {
				if s := pdfStringToUnicode(at); s != "" {
					w.textLeft -= len(s)
					if w.textLeft < 0 {
						return false
					}
					actualText = s
				}
			}
			if kObj, ok := v[Name("K")]; ok {
				return w.walk(kObj, page, actualText, depth+1)
			}
		}

	case Integer:
		// A bare integer under /K is a direct MCID belonging to the
		// *current* structure element — its page and ActualText both come
		// from the ancestor chain already threaded through inheritedPage/
		// inheritedActualText, exactly like an MCR's, just without an MCR
		// wrapper dict of its own (a common shorthand for a leaf structure
		// element with exactly one associated marked-content sequence).
		// Previously a no-op — meaning such MCIDs got neither an
		// ActualText mapping nor an order rank at all; both are now
		// recorded via the same path the MCR case above uses.
		return w.record(inheritedPage, int(v), inheritedActualText)
	}
	return true
}

func (w *structWalker) record(page Ref, mcid int, text string) bool {
	// Each distinct page needs its own maps. Bound spurious /Pg references
	// independently of the total MCID count.
	if w.mcidsLeft <= 0 || (page != (Ref{}) && len(w.idx.covered) >= 1<<16 && !w.idx.covered[page]) {
		return false
	}
	w.mcidsLeft--
	w.idx.recordMCID(page, mcid, text)
	return true
}

// recordMCID registers mcid's page coverage, order rank, and (if any)
// ActualText mapping in idx. Shared by the walker's MCR and
// bare-Integer cases, which reach the same registration logic via two
// different tree shapes (an MCR dict's /MCID, or a raw integer under /K).
//
// The zero Ref (page == Ref{}) means no /Pg was found anywhere in the
// ancestor chain; such entries are bucketed as orphans, applied to every
// page as a fallback (see BuildMCIDMap/BuildMCIDOrder's doc comments).
// First-seen wins for both ActualText and order rank — an MCID re-visited
// (e.g. a malformed tree referencing it twice) keeps its original mapping
// and position rather than being overwritten.
func (idx *structIndex) recordMCID(page Ref, mcid int, actualText string) {
	if page == (Ref{}) {
		idx.orphanCovered = true
		if _, exists := idx.orphanOrder[mcid]; !exists {
			idx.orphanOrder[mcid] = idx.nextOrphanOrder
			idx.nextOrphanOrder++
		}
		if actualText != "" {
			if _, exists := idx.orphanMCIDs[mcid]; !exists {
				idx.orphanMCIDs[mcid] = actualText
			}
		}
		return
	}

	idx.covered[page] = true
	if _, exists := idx.order[page][mcid]; !exists {
		if idx.order[page] == nil {
			idx.order[page] = make(map[int]int)
		}
		idx.order[page][mcid] = idx.nextOrder[page]
		idx.nextOrder[page]++
	}
	if actualText == "" {
		return
	}
	m := idx.mcidMaps[page]
	if m == nil {
		m = make(map[int]string)
		idx.mcidMaps[page] = m
	}
	if _, exists := m[mcid]; !exists {
		m[mcid] = actualText
	}
}
