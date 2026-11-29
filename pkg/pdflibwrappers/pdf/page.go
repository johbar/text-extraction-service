package pdf

import (
	"bytes"
	"fmt"
	"io"
)

// Page represents a single PDF page. It holds decoded content streams only
// after ExtractText is called. Call Close() to release them.
//
// Pages are NOT safe for concurrent use. To process pages in parallel, obtain
// a separate Page handle per goroutine.
type Page struct {
	doc *Document

	dict Dict // raw page dictionary (NOT resolved)

	// Resources dict — already resolved and merged with inherited.
	Resources Dict

	// contentBufPtr, if non-nil, is the pooled buffer content's backing
	// array came from (see doc.pools.contentBuf). Close() writes the final
	// (possibly grown) slice back through this pointer before returning it
	// to the pool, so the next Get() sees the up-to-date capacity. nil if
	// ensureContent was never called (e.g. a Page opened and closed without
	// ever extracting text) — Close() must not try to pool a buffer that
	// was never taken from the pool in the first place.
	contentBufPtr *[]byte

	// Lazy font cache: resource name → *Font
	fonts map[Name]*Font

	// Lazy content. nil until ensureContent is called.
	//
	// Per PDF spec §7.8.2, when /Contents is an array of stream objects, the
	// streams must be treated as a single logical content stream — operators,
	// strings, and even dictionary literals can legitimately span the
	// boundary between array elements. We therefore concatenate all decoded
	// chunks into one buffer (content) rather than parsing each separately;
	// parsing them independently would break on any token that straddles a
	// chunk boundary, silently dropping the remainder of that chunk's
	// operators (observed in real-world PDFs that split content per text run).
	content []byte
	ref     Ref // indirect reference to this page's dict in the file

	index  int
	loaded bool
}

// Index returns the 0-based page number.
func (pg *Page) Index() int { return pg.index }

// Ref returns the indirect object reference identifying this page's
// dictionary within the source file. Useful as a stable key (e.g. for
// building a custom MCID→ActualText map via BuildMCIDMap) and for cross-
// referencing with external structure-tree tooling.
func (pg *Page) Ref() Ref { return pg.ref }

// Close releases memory held by decoded content streams and font data,
// returning both to their shared pools (see pools' doc comment in
// stream.go) for reuse by the next page. The Page must not be used after
// Close.
//
// Safe to call more than once: contentBufPtr and fonts are nil-guarded and
// cleared after being released, so a second Close() is a no-op rather than
// double-returning the same buffer/map to its pool.
func (pg *Page) Close() error {
	if pg.contentBufPtr != nil {
		*pg.contentBufPtr = pg.content[:0]
		putBytesCapped(&pg.doc.pools.contentBuf, pg.contentBufPtr)
		pg.contentBufPtr = nil
	}
	if pg.fonts != nil {
		putMapCapped(&pg.doc.pools.fontMapBuf, pg.fonts)
		pg.fonts = nil
	}
	pg.content = nil
	pg.loaded = false
	return nil
}

// ─── Content streams ──────────────────────────────────────────────────────────

func (pg *Page) ensureContent() (err error) {
	if pg.loaded {
		return nil
	}

	// Start from a pooled buffer rather than nil, so pages processed after
	// the first one in a document reuse an already-warmed capacity instead
	// of regrowing from zero every time. See Close(), which returns this
	// buffer to the pool, and the contentBuf doc comment in stream.go for
	// why this reuse is safe.
	bufPtr := pg.doc.pools.contentBuf.Get().(*[]byte)
	pg.contentBufPtr = bufPtr
	pg.content = (*bufPtr)[:0]

	defer func() {
		if err == nil {
			pg.loaded = true
			return
		}
		// A failed load must not be cached as success: the next call would
		// otherwise process a partial content buffer and look like it worked.
		*bufPtr = (*bufPtr)[:0]
		putBytesCapped(&pg.doc.pools.contentBuf, bufPtr)
		pg.contentBufPtr = nil
		pg.content = nil
	}()

	cs := pg.dict[Name("Contents")]
	if cs == nil {
		return nil
	}

	switch v := cs.(type) {
	case Ref:
		obj, err := pg.doc.Resolve(v)
		if err != nil {
			return err
		}
		return pg.appendContentObj(obj)
	case Array:
		for _, item := range v {
			ref, ok := item.(Ref)
			if !ok {
				continue
			}
			obj, resolveErr := pg.doc.Resolve(ref)
			if resolveErr != nil {
				continue // tolerate missing contents streams in an array
			}
			if err := pg.appendContentObj(obj); err != nil {
				continue // tolerate per-stream decode errors
			}
		}
	case *Stream:
		// Inline stream (rare).
		return pg.appendContentStream(v)
	}
	return nil
}

func (pg *Page) appendContentObj(obj Object) error {
	st, ok := obj.(*Stream)
	if !ok {
		return fmt.Errorf("pdf: page %d content is not a stream (%T)", pg.index, obj)
	}
	return pg.appendContentStream(st)
}

func (pg *Page) appendContentStream(st *Stream) error {
	decoded, err := decodeStream(st, pg.doc.pools)
	if err != nil {
		return err
	}
	if len(pg.content) > 0 {
		// Separate adjacent chunks with whitespace so that a token at the
		// very end of one chunk can never accidentally fuse with a token at
		// the very start of the next (e.g. a number followed immediately by
		// another number with no original separator). This mirrors the
		// "treat as one logical stream" requirement of PDF spec §7.8.2
		// without risking spurious token merges.
		pg.content = append(pg.content, '\n')
	}
	pg.content = append(pg.content, decoded...)
	return nil
}

// ─── Font access ─────────────────────────────────────────────────────────────

// Font returns the Font for the given resource name (e.g. Name("F1")),
// loading it lazily from Resources/Font.
func (pg *Page) Font(name Name) (*Font, error) {
	if pg.fonts == nil {
		pg.fonts = pg.doc.pools.fontMapBuf.Get().(map[Name]*Font)
	}
	if f, ok := pg.fonts[name]; ok {
		return f, nil
	}

	fontDirObj, err := pg.doc.DictGet(pg.Resources, Name("Font"))
	if err != nil {
		return nil, err
	}
	fontDir := pg.doc.resolveToDict(fontDirObj)
	if fontDir == nil {
		return nil, fmt.Errorf("pdf: page %d has no /Font resource dict", pg.index)
	}

	fontObj, err := pg.doc.DictGet(fontDir, name)
	if err != nil {
		return nil, err
	}
	fontDict := pg.doc.resolveToDict(fontObj)
	if fontDict == nil {
		return nil, fmt.Errorf("pdf: font %s not found", name)
	}

	font, err := loadFont(pg.doc, fontDict)
	if err != nil {
		return nil, err
	}
	pg.fonts[name] = font
	return font, nil
}

// ─── XObject access ──────────────────────────────────────────────────────────

// XObject returns the stream for the named XObject from Resources/XObject,
// or nil if not found.
func (pg *Page) XObject(name Name) (*Stream, error) {
	xobjDirObj, err := pg.doc.DictGet(pg.Resources, Name("XObject"))
	if err != nil {
		return nil, err
	}
	xobjDir := pg.doc.resolveToDict(xobjDirObj)
	if xobjDir == nil {
		return nil, nil
	}
	obj, err := pg.doc.DictGet(xobjDir, name)
	if err != nil {
		return nil, err
	}
	st, _ := obj.(*Stream)
	return st, nil
}

// HasImages reports whether the page's Resources/XObject dictionary contains
// an Image XObject. cache.Document implementations use this signal to decide
// whether OCR should be attempted for a page with little or no extracted text.
func (pg *Page) HasImages() bool {
	xobjDirObj, err := pg.doc.DictGet(pg.Resources, Name("XObject"))
	if err != nil {
		return false
	}
	xobjDir := pg.doc.resolveToDict(xobjDirObj)
	if xobjDir == nil {
		return false
	}
	for _, v := range xobjDir {
		obj := v
		if ref, ok := obj.(Ref); ok {
			resolved, err := pg.doc.Resolve(ref)
			if err != nil {
				continue
			}
			obj = resolved
		}
		st, ok := obj.(*Stream)
		if !ok {
			continue
		}
		if asName(dictGet(st.D, Name("Subtype"))) == "Image" {
			return true
		}
	}
	return false
}

// ─── Text extraction entry point ─────────────────────────────────────────────

// HasStructTree reports whether the document has a /StructTreeRoot in its
// catalog — i.e. it is a "tagged PDF" with logical document structure
// somewhere in it. This is a document-level check only: it says nothing
// about whether the structure tree actually covers this specific page.
//
// For ordering-sensitive decisions (e.g. "should this page's marked content
// be trusted over visual position"), use StructTreeCoversPage instead —
// many real-world tagged documents have a structure tree that covers only
// some pages, leaving others to rely on content-stream order alone.
func (pg *Page) HasStructTree() bool {
	cat, err := pg.doc.Catalog()
	if err != nil {
		return false
	}
	_, ok := cat[Name("StructTreeRoot")]
	return ok
}

// ExtractText decodes the page's content stream and extracts text spans.
//
// Ordering semantics depend on the document type, determined automatically:
//
//   - Pages covered by a /StructTreeRoot (StructTreeCoversPage): spans are
//     reordered into the structure tree's own Marked Content Reference
//     sequence — the tree exists specifically to encode reading order
//     independent of visual position, making it the most authoritative
//     ordering signal available when present. Spans with no resolvable MCID
//     (untagged interstitial content, artifacts) are slotted in next to
//     whichever tagged content they were drawn nearest to, rather than
//     collapsed to the start or end of the page.
//
//   - Marked-content PDFs without structure-tree coverage (BMC/BDC operators
//     present but no /StructTreeRoot reaching this page): spans are returned
//     in content-stream order. In these documents the generator has already
//     encoded logical reading order through its BDC/EMC sequence; resorting
//     by visual position would incorrectly interleave sidebars, footnotes,
//     and multi-column regions.
//
//   - Everything else (untagged PDFs): spans are sorted into visual order
//     (Y descending, then X ascending), with a further attempt to detect a
//     persistent multi-column layout and, if found, assemble column-by-
//     column rather than by raw Y position — see the "Multi-column
//     detection" section in content.go.
//
// Call Page.Close() when done to release the decoded content buffer.
func (pg *Page) ExtractText(opts ...ExtractionOptions) ([]TextSpan, error) {
	if err := pg.ensureContent(); err != nil {
		return nil, err
	}
	o := mergeOptions(opts)
	mcidMap := BuildMCIDMap(pg.doc, pg.ref)
	ex := newExtractor(pg, mcidMap, o)
	if err := ex.process(pg.content); err != nil {
		return nil, err
	}
	pg.applyStructTreeOrder(ex)
	return ex.spans, nil
}

// applyStructTreeOrder reorders ex.spans (or ex.meta, in streaming mode)
// into the structure tree's MCID sequence when this page is struct-tree-
// covered and the tree resolves an order for at least one span — a no-op
// otherwise. Applied once, immediately after ex.process()/
// ex.processStreaming() succeeds, so every downstream consumer (the raw
// spans ExtractText returns, and the string writeAssembledArena/
// writeArenaSpans produce for ExtractString/WriteText) sees the same
// authoritative order without needing to know anything about MCIDs itself.
//
// This is why preserveContentOrder (below) can treat a struct-tree-covered
// page the same as a content-stream-ordered one: by the time
// writeAssembledArena/writeArenaSpans runs, a struct-tree-covered page's
// spans have already been placed in their final order right here, so
// "trust the given order, don't resort" is correct for both cases — just
// for different underlying reasons.
func (pg *Page) applyStructTreeOrder(ex *extractor) {
	if !StructTreeCoversPage(pg.doc, pg.ref) {
		return
	}
	mcidOrder := BuildMCIDOrder(pg.doc, pg.ref)
	if len(mcidOrder) == 0 {
		return
	}
	if ex.streaming {
		ex.meta = orderMetaByStructTree(ex.meta, mcidOrder)
	} else {
		ex.spans = orderSpansByStructTree(ex.spans, mcidOrder)
	}
}

// preserveContentOrder reports whether this page's spans should be treated
// as already in their final, authoritative order — i.e. whether
// writeAssembledArena/writeArenaSpans should use them as-is rather than
// sorting into visual (Y-desc, X-asc) order and attempting column
// detection.
//
// True in two distinct cases, for two different reasons:
//
//   - Struct-tree-covered pages (StructTreeCoversPage): by the time this is
//     consulted, applyStructTreeOrder has already reordered the spans/meta
//     into the structure tree's own MCID sequence — the most authoritative
//     ordering signal available, since the tree exists specifically to
//     encode reading order independent of visual position. "Trust it" here
//     means "trust the reordering just performed," not "leave it
//     untouched" — this page's spans were originally in content-stream
//     order and have since been rewritten in place.
//
//   - Marked-content pages with no structure tree covering them
//     (ex.sawMarkedContent && !StructTreeCoversPage): the spans were never
//     reordered at all; content-stream order, as originally emitted, is
//     itself the authoritative signal via the generator's own BDC/EMC
//     sequence.
//
// See StructTreeCoversPage's doc comment for why struct-tree coverage must
// be checked per-page rather than via the simpler document-level
// Page.HasStructTree(): a document can have a structure tree that covers
// only some of its pages (e.g. a table of contents), leaving other pages'
// marked content — which is often just as reliable an ordering signal —
// incorrectly discarded in favor of visual sort if the check were scoped to
// the whole document instead of this page.
func (pg *Page) preserveContentOrder(ex *extractor) bool {
	return StructTreeCoversPage(pg.doc, pg.ref) || ex.sawMarkedContent
}

// SpansToString assembles a slice of TextSpans into a human-readable string
// using the same line-break and word-gap heuristics as ExtractString.
//
// preserveOrder controls sort behaviour: pass false to sort spans into visual
// order (Y desc, X asc) before assembly, or true to iterate them as-is (i.e.
// in content-stream order). Callers that get spans from ExtractText and want
// the same automatic ordering that ExtractString uses should call
// Page.ContentStreamOrdered() to obtain the correct value.
func SpansToString(spans []TextSpan, preserveOrder bool) string {
	return spansToString(spans, preserveOrder)
}

// ContentStreamOrdered reports whether this page's spans should be treated
// as already in their final, authoritative order (content-stream order, or
// — for struct-tree-covered pages — the order ExtractText/ExtractString/
// WriteText already reorder them into) rather than resorted into visual
// order. Use this when you call ExtractText directly and then assemble the
// spans yourself with SpansToString.
//
// Despite the name, this now also covers struct-tree-covered pages, not
// just literal content-stream order — see preserveContentOrder's doc
// comment for why both cases collapse to the same "trust the given order"
// answer. The name is kept for backward compatibility with existing
// callers.
//
// Note: this method runs the full extraction internally and caches nothing;
// if you have already called ExtractText, it is more efficient to rely on the
// result you already obtained rather than calling this separately.
func (pg *Page) ContentStreamOrdered() (bool, error) {
	if err := pg.ensureContent(); err != nil {
		return false, err
	}
	ex := newExtractor(pg, nil, ExtractionOptions{})
	if err := ex.process(pg.content); err != nil {
		return false, err
	}
	return pg.preserveContentOrder(ex), nil
}

func (pg *Page) ExtractString(opts ...ExtractionOptions) (string, error) {
	if err := pg.ensureContent(); err != nil {
		return "", err
	}
	o := mergeOptions(opts)
	mcidMap := BuildMCIDMap(pg.doc, pg.ref)
	ex := newExtractor(pg, mcidMap, o)

	arenaPtr := pg.doc.pools.arenaBuf.Get().(*[]byte)
	metaPtr := pg.doc.pools.metaBuf.Get().(*[]spanMeta)
	ex.arena = (*arenaPtr)[:0]
	ex.meta = (*metaPtr)[:0]

	if err := ex.processStreaming(pg.content); err != nil {
		*arenaPtr, *metaPtr = ex.arena[:0], ex.meta[:0]
		putBytesCapped(&pg.doc.pools.arenaBuf, arenaPtr)
		putSpanMetaCapped(&pg.doc.pools.metaBuf, metaPtr)
		return "", err
	}
	pg.applyStructTreeOrder(ex)

	buf := pg.doc.pools.pageBuf.Get().(*bytes.Buffer)
	buf.Reset()
	writeAssembledArena(buf, ex.arena, ex.meta, pg.preserveContentOrder(ex))
	s := buf.String() // one copy-out for the whole page — unavoidable given the string return type
	putBufferCapped(&pg.doc.pools.pageBuf, buf)

	*arenaPtr, *metaPtr = ex.arena[:0], ex.meta[:0]
	putBytesCapped(&pg.doc.pools.arenaBuf, arenaPtr)
	putSpanMetaCapped(&pg.doc.pools.metaBuf, metaPtr)
	return s, nil
}

// WriteText decodes the page's content stream, extracts text, and writes the
// assembled result directly to w — without ever materializing the full page
// text as a Go string, and without allocating a single string per span the
// way ExtractText necessarily does.
//
// This is the preferred API for allocation-sensitive callers: streaming
// extracted text straight to a file, hash, network connection, or a
// caller-managed bytes.Buffer avoids both (a) the page-sized string
// allocation ExtractString produces, and (b) the ~1-allocation-per-span cost
// that ExtractText pays to make each span's text independently addressable.
// Internally, span text accumulates in a single pooled arena buffer shared
// across the whole page (and reused across pages/documents via doc.pools),
// so a densely-kerned page with thousands of short TJ-array runs costs a
// small, bounded number of arena regrowths rather than thousands of
// individual allocations.
//
// Ordering and artifact-inclusion semantics are identical to ExtractString;
// see ExtractText for the full explanation. Returns the number of bytes
// written and the first error encountered, matching the io.WriterTo
// convention (though the additional opts parameter means Page does not
// itself implement io.WriterTo).
func (pg *Page) WriteText(w io.Writer, opts ...ExtractionOptions) (int64, error) {
	if err := pg.ensureContent(); err != nil {
		return 0, err
	}
	o := mergeOptions(opts)
	mcidMap := BuildMCIDMap(pg.doc, pg.ref)
	ex := newExtractor(pg, mcidMap, o)

	arenaPtr := pg.doc.pools.arenaBuf.Get().(*[]byte)
	metaPtr := pg.doc.pools.metaBuf.Get().(*[]spanMeta)
	ex.arena = (*arenaPtr)[:0]
	ex.meta = (*metaPtr)[:0]

	defer func() {
		*arenaPtr, *metaPtr = ex.arena[:0], ex.meta[:0]
		putBytesCapped(&pg.doc.pools.arenaBuf, arenaPtr)
		putSpanMetaCapped(&pg.doc.pools.metaBuf, metaPtr)
	}()

	if err := ex.processStreaming(pg.content); err != nil {
		return 0, err
	}
	if len(ex.meta) == 0 {
		return 0, nil
	}
	pg.applyStructTreeOrder(ex)

	buf := pg.doc.pools.pageBuf.Get().(*bytes.Buffer)
	buf.Reset()
	writeAssembledArena(buf, ex.arena, ex.meta, pg.preserveContentOrder(ex))
	n, err := w.Write(buf.Bytes())
	putBufferCapped(&pg.doc.pools.pageBuf, buf)
	return int64(n), err
}
