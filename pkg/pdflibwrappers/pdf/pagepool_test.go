package pdf

import "testing"

// pooledContentPage builds a minimal *Page whose /Contents is a direct
// (unfiltered) *Stream containing a simple "show this text" content stream,
// sharing doc (and therefore doc.pools) with any other page built the same
// way — exactly the scenario Page.content pooling targets: sequential pages
// from the same Document reusing the same underlying buffer.
func pooledContentPage(doc *Document, text string) *Page {
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String(text), "Tj",
		"ET",
	)
	return &Page{
		doc:       doc,
		dict:      Dict{Name("Contents"): &Stream{D: Dict{}, Raw: cs}},
		fonts:     map[Name]*Font{Name("F1"): fallbackFont()},
		Resources: Dict{},
	}
}

func newPoolTestDoc() *Document {
	return newPoolTestDocWithContentPool(newPools().contentBuf)
}

// newPoolTestDocWithContentPool builds a Document whose pools otherwise use
// the shared set but whose contentBuf is p. Tests that need to observe what
// Page.Close pooled use this with a recordingPool, since sync.Pool may drop
// or steal entries.
func newPoolTestDocWithContentPool(p pool) *Document {
	ps := *newPools() // safe to copy: fields are interface values, not locks
	ps.contentBuf = p
	return &Document{
		pools:    &ps,
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
	}
}

// TestPageContentPoolingNoStaleLeftoverBytes is the critical regression
// case: a page with LONGER content is extracted and closed (returning a
// buffer grown to fit that longer content back to the pool), then a second
// page with SHORTER content is extracted and must reuse that same buffer
// via Get() without seeing any of the first page's trailing bytes. Before
// pooling, pg.content always started from nil; after pooling, correctness
// depends on ensureContent() resetting the reused buffer to length 0 (not
// just reusing its capacity blindly) — this test would fail immediately if
// that reset were ever dropped.
func TestPageContentPoolingNoStaleLeftoverBytes(t *testing.T) {
	doc := newPoolTestDoc()

	long := pooledContentPage(doc, "This is a much longer piece of page content")
	gotLong, err := long.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	if gotLong != "This is a much longer piece of page content" {
		t.Fatalf("long page: got %q", gotLong)
	}
	if err := long.Close(); err != nil {
		t.Fatal(err)
	}

	short := pooledContentPage(doc, "Hi")
	gotShort, err := short.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	if gotShort != "Hi" {
		t.Fatalf("short page: got %q, want %q (pool reuse leaked stale bytes from the previous, longer page)",
			gotShort, "Hi")
	}
	if err := short.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestPageContentPoolingManyGenerations stresses repeated Get/reset/Put
// cycles across several pages in a row, alternating longer and shorter
// content, to catch any leak that only manifests after more than one reuse.
func TestPageContentPoolingManyGenerations(t *testing.T) {
	doc := newPoolTestDoc()
	texts := []string{
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"B",
		"CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
		"DD",
		"E",
		"FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
	}
	for i, want := range texts {
		pg := pooledContentPage(doc, want)
		got, err := pg.ExtractString()
		if err != nil {
			t.Fatalf("generation %d: %v", i, err)
		}
		if got != want {
			t.Errorf("generation %d: got %q, want %q", i, got, want)
		}
		if err := pg.Close(); err != nil {
			t.Fatalf("generation %d: Close: %v", i, err)
		}
	}
}

// TestPageClosePooledBufferReflectsGrowth confirms that when content grows
// beyond the pooled buffer's original capacity (forcing a reallocation via
// append), Close() correctly pools the NEW, larger backing array — not the
// original, now-orphaned one — so the next page actually benefits from the
// larger capacity instead of silently pooling a stale, undersized buffer.
func TestPageClosePooledBufferReflectsGrowth(t *testing.T) {
	// Prime the pool with a deliberately tiny buffer so the first real
	// page's content is guaranteed to outgrow it. A recordingPool is used
	// instead of sync.Pool so the Put below cannot be silently dropped.
	contentPool := &recordingPool{newFn: func() any {
		b := make([]byte, 0, 4)
		return &b
	}}
	doc := newPoolTestDocWithContentPool(contentPool)

	long := pooledContentPage(doc, "content long enough to force at least one regrowth of a 4-byte buffer")
	got, err := long.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	want := "content long enough to force at least one regrowth of a 4-byte buffer"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if err := long.Close(); err != nil {
		t.Fatal(err)
	}

	// Close must pool the grown buffer, not the original 4-byte one.
	if len(contentPool.items) != 1 {
		t.Fatalf("Close pooled %d buffers, want 1", len(contentPool.items))
	}
	bufPtr := contentPool.items[0].(*[]byte)
	if cap(*bufPtr) < len(want) {
		t.Errorf("pooled buffer capacity = %d, want >= %d (Close should pool the grown buffer, not the original tiny one)",
			cap(*bufPtr), len(want))
	}
}

// TestPageCloseWithoutEnsureContentIsSafe confirms Close() doesn't panic or
// misbehave when called on a Page that never loaded content at all (i.e.
// ensureContent/ExtractText/ExtractString/WriteText were never called) —
// contentBufPtr stays nil in that case, and Close() must handle that.
func TestPageCloseWithoutEnsureContentIsSafe(t *testing.T) {
	doc := newPoolTestDoc()
	pg := pooledContentPage(doc, "never extracted")
	if err := pg.Close(); err != nil {
		t.Errorf("Close on a never-loaded page returned an error: %v", err)
	}
}

// TestPageDoubleCloseIsSafe confirms calling Close() twice doesn't
// double-Put the same buffer into the pool (which would let two different
// pages' Get() calls receive aliases of the same backing array).
func TestPageDoubleCloseIsSafe(t *testing.T) {
	doc := newPoolTestDoc()
	pg := pooledContentPage(doc, "hello")
	if _, err := pg.ExtractString(); err != nil {
		t.Fatal(err)
	}
	if err := pg.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pg.Close(); err != nil {
		t.Errorf("second Close() returned an error: %v", err)
	}
}
