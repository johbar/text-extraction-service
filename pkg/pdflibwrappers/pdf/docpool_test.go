package pdf

import (
	"bytes"
	"testing"
)

// ─── Package-level pool sharing ──────────────────────────────────────────────

// TestNewPoolsReturnsSharedInstance confirms newPools() returns the same
// package-level pool set every time, not a fresh instance per call — this is
// the mechanism that lets one document's warmed-up buffers/maps benefit the
// next document opened in the same process (see pools' doc comment).
func TestNewPoolsReturnsSharedInstance(t *testing.T) {
	a := newPools()
	b := newPools()
	if a != b {
		t.Error("newPools() returned different instances; pools should be a package-level singleton")
	}
}

// ─── Document map pooling: no cross-document leakage ─────────────────────────

// TestDocumentMapPoolingNoLeakage is the critical regression case, mirroring
// TestPageContentPoolingNoStaleLeftoverBytes for Page.content: a document
// populates its objCache/stmCache/xref.entries, is closed (returning those
// maps, cleared, to the shared pool), and a second document must then Get()
// maps with none of the first document's entries still present.
func TestDocumentMapPoolingNoLeakage(t *testing.T) {
	p := newPools()

	docA := &Document{pools: p}
	docA.objCache = p.objCacheBuf.Get().(map[int]Object)
	docA.stmCache = p.stmCacheBuf.Get().(map[int]*objStream)
	docA.xref = xrefTable{entries: p.xrefEntriesBuf.Get().(map[int]*xrefEntry)}

	// Populate docA's maps with distinctive, easy-to-spot entries.
	docA.objCache[999] = String("docA-secret-object")
	docA.stmCache[999] = &objStream{nums: []int{999}}
	docA.xref.entries[999] = &xrefEntry{offset: 123456}

	if err := docA.close(); err != nil {
		t.Fatalf("docA.Close: %v", err)
	}

	// A second document, drawing from the same shared pool.
	docB := &Document{pools: p}
	docB.objCache = p.objCacheBuf.Get().(map[int]Object)
	docB.stmCache = p.stmCacheBuf.Get().(map[int]*objStream)
	docB.xref = xrefTable{entries: p.xrefEntriesBuf.Get().(map[int]*xrefEntry)}

	if _, ok := docB.objCache[999]; ok {
		t.Error("docB.objCache contains a leftover entry from docA — Close() did not clear before pooling")
	}
	if _, ok := docB.stmCache[999]; ok {
		t.Error("docB.stmCache contains a leftover entry from docA")
	}
	if _, ok := docB.xref.entries[999]; ok {
		t.Error("docB.xref.entries contains a leftover entry from docA")
	}
	if len(docB.objCache) != 0 || len(docB.stmCache) != 0 || len(docB.xref.entries) != 0 {
		t.Errorf("docB's maps should be empty at Get() time: objCache=%d stmCache=%d xref.entries=%d",
			len(docB.objCache), len(docB.stmCache), len(docB.xref.entries))
	}

	if err := docB.close(); err != nil {
		t.Fatalf("docB.Close: %v", err)
	}
}

// TestDocumentMapPoolingManyGenerations stresses repeated open/populate/close
// cycles, alternating map sizes, to catch a leak that only manifests after
// more than one reuse.
func TestDocumentMapPoolingManyGenerations(t *testing.T) {
	p := newPools()
	for gen := 0; gen < 5; gen++ {
		d := &Document{pools: p}
		d.objCache = p.objCacheBuf.Get().(map[int]Object)
		d.stmCache = p.stmCacheBuf.Get().(map[int]*objStream)
		d.xref = xrefTable{entries: p.xrefEntriesBuf.Get().(map[int]*xrefEntry)}

		if len(d.objCache) != 0 {
			t.Fatalf("generation %d: objCache not empty at Get(), len=%d", gen, len(d.objCache))
		}
		for i := 0; i < gen*3; i++ { // varying population size across generations
			d.objCache[i] = Integer(i)
		}
		if err := d.close(); err != nil {
			t.Fatalf("generation %d: Close: %v", gen, err)
		}
	}
}

// ─── Document.Close() safety ──────────────────────────────────────────────────

// TestDocumentDoubleCloseIsSafe confirms calling Close() twice doesn't
// double-return the same map to the pool — which would let two unrelated
// Get() callers receive aliases of the same underlying map.
func TestDocumentDoubleCloseIsSafe(t *testing.T) {
	p := newPools()
	d := &Document{pools: p}
	d.objCache = p.objCacheBuf.Get().(map[int]Object)
	d.stmCache = p.stmCacheBuf.Get().(map[int]*objStream)
	d.xref = xrefTable{entries: p.xrefEntriesBuf.Get().(map[int]*xrefEntry)}

	if err := d.close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := d.close(); err != nil {
		t.Errorf("second Close returned an error: %v", err)
	}
	// Confirm the fields were actually nilled, not just harmlessly re-put.
	if d.objCache != nil || d.stmCache != nil || d.xref.entries != nil {
		t.Error("expected maps to be nil after Close()")
	}
}

// TestDocumentCloseWithNilMapsIsSafe confirms Close() tolerates a Document
// whose maps were never populated at all (e.g. a construction path that
// doesn't call the pool Get() helpers, as several other unit tests in this
// package already do for lightweight synthetic documents).
func TestDocumentCloseWithNilMapsIsSafe(t *testing.T) {
	d := &Document{pools: newPools()}
	if err := d.close(); err != nil {
		t.Errorf("Close on a Document with nil maps returned an error: %v", err)
	}
}

// ─── putMapCapped ─────────────────────────────────────────────────────────────

// recordingPool is a deterministic pool: unlike sync.Pool it never discards
// or steals entries, so "was this value pooled?" assertions are reliable even
// under -race. newFn, if set, supplies values on a Get miss like sync.Pool.New.
type recordingPool struct {
	items []any
	newFn func() any
}

func (p *recordingPool) Put(x any) { p.items = append(p.items, x) }

func (p *recordingPool) Get() any {
	if n := len(p.items); n > 0 {
		x := p.items[n-1]
		p.items[n-1] = nil
		p.items = p.items[:n-1]
		return x
	}
	if p.newFn != nil {
		return p.newFn()
	}
	return nil
}

func TestPutMapCappedClearsBeforePooling(t *testing.T) {
	pool := &recordingPool{}
	m := map[int]string{1: "a", 2: "b"}
	putMapCapped(pool, m)

	if len(pool.items) != 1 {
		t.Fatalf("expected map to be pooled, got %d puts", len(pool.items))
	}
	got := pool.items[0].(map[int]string)
	if len(got) != 0 {
		t.Errorf("expected cleared map, got %d entries", len(got))
	}
}

func TestPutMapCappedRespectsThreshold(t *testing.T) {
	pool := &recordingPool{}
	big := make(map[int]int, maxPooledMapEntries+1)
	for i := 0; i < maxPooledMapEntries+1; i++ {
		big[i] = i
	}
	putMapCapped(pool, big)

	if len(pool.items) != 0 {
		t.Error("expected an oversized map to be excluded from pooling")
	}
}

func TestPutMapCappedUnderThresholdIsPooled(t *testing.T) {
	pool := &recordingPool{}
	small := map[int]int{1: 1}
	putMapCapped(pool, small)

	if len(pool.items) != 1 {
		t.Errorf("expected a normally-sized map to be pooled, got %d puts", len(pool.items))
	}
}

// ─── putBytesCapped / putBufferCapped / putSpanMetaCapped ────────────────────

func TestPutBytesCappedRespectsThreshold(t *testing.T) {
	pool := &recordingPool{}
	big := make([]byte, maxPooledBufBytes+1)
	putBytesCapped(pool, &big)
	if len(pool.items) != 0 {
		t.Error("expected an oversized []byte buffer to be excluded from pooling")
	}
}

func TestPutBytesCappedUnderThresholdIsPooled(t *testing.T) {
	pool := &recordingPool{}
	small := make([]byte, 0, 64)
	putBytesCapped(pool, &small)
	if len(pool.items) != 1 {
		t.Error("expected a normally-sized []byte buffer to be pooled")
	}
}

func TestPutBufferCappedRespectsThreshold(t *testing.T) {
	pool := &recordingPool{}
	var buf bytes.Buffer
	buf.Grow(maxPooledBufBytes + 1)
	putBufferCapped(pool, &buf)
	if len(pool.items) != 0 {
		t.Error("expected an oversized bytes.Buffer to be excluded from pooling")
	}
}

func TestPutSpanMetaCappedRespectsThreshold(t *testing.T) {
	pool := &recordingPool{}
	big := make([]spanMeta, 0, maxPooledSpanMetaCount+1)
	putSpanMetaCapped(pool, &big)
	if len(pool.items) != 0 {
		t.Error("expected an oversized []spanMeta buffer to be excluded from pooling")
	}
}
