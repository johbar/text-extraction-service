package pdf

import (
	"bytes"
	"fmt"
	"os"
	"sync"

	"github.com/edsrzf/mmap-go"
)

// Document is the root handle for a lazily-loaded PDF file.
// It is safe for concurrent reads after Open/OpenBytes returns.
// Call Close() when done to release the underlying memory.
type Document struct {
	glyphs           glyphCache
	fonts            fontCache // parsed indirect fonts, protected by mu
	ptErr            error
	f                *os.File
	objCache         map[int]Object
	pools            *pools
	pt               *pageTree
	stmCache         map[int]*objStream
	structureStreams structureStreams // protected by stmMu
	structIndexCache *structIndex
	trailer          Dict
	xref             xrefTable
	data             []byte // PDF bytes; nil after Close. Either an mmap region (Open) or a caller-provided slice (OpenBytes).
	size             int64
	// Object cache (indirect objects, keyed by object number).
	mu sync.RWMutex
	// Objects currently being loaded. Resolve caches an object only after
	// loadObject returns, so a self-referential /Length (or any object that
	// indirectly references itself while loading) would otherwise recurse
	// forever. The separate mutex keeps this check independent of the cache.
	loadingMu sync.Mutex
	loading   map[int]bool
	// Page tree — built once on first Page() call.
	ptOnce          sync.Once
	structIndexOnce sync.Once
	xmpOnce         sync.Once
	xmp             Metadata
	// ObjStm (compressed object stream) cache.
	stmMu    sync.Mutex
	ownsMmap bool // true if data came from syscall.Mmap and must be Munmap'd on Close
}

// Open memory-maps the PDF at path, locates the xref table/stream, and
// returns a Document ready for lazy page access.
func Open(path string) (*Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	size := info.Size()
	if size < 8 {
		f.Close()
		return nil, fmt.Errorf("pdf: file is too small (%d bytes)", size)
	}

	// data, err := syscall.Mmap(
	// 	int(f.Fd()), 0, int(size),
	// 	syscall.PROT_READ, syscall.MAP_SHARED,
	// )
	data, err := mmap.Map(f, mmap.RDONLY, 0)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("pdf: mmap: %w", err)
	}

	return bootstrap(data, f, true)
}

// OpenBytes builds a Document directly from an in-memory PDF, for callers
// who already have the file's bytes (e.g. received over a network, read
// from an embed.FS, or produced by another step in a pipeline) rather than
// a path on disk to mmap.
//
// data is used directly, not copied: Document and everything derived from
// it (Page, Stream, and the many zero-copy byte-slice views threaded
// through the parser and lexer) hold references into data for as long as
// the Document is open, consistent with how Open's mmap-backed Document
// behaves. The caller must not modify data while the Document — or any
// Page obtained from it — is still in use; treat it as read-only from the
// moment OpenBytes is called until Close returns.
//
// Unlike Open, Close on a Document returned by OpenBytes does not unmap or
// close anything at the OS level: there is no file descriptor or memory
// mapping to release, only the maps/buffers this package already pools
// internally (see pools' doc comment in stream.go). Once Close returns and
// the caller drops its own reference to data, ordinary garbage collection
// reclaims it.
func OpenBytes(data []byte) (*Document, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("pdf: data is too small (%d bytes)", len(data))
	}
	return bootstrap(data, nil, false)
}

// bootstrap builds a Document from already-available PDF bytes, shared by
// Open (mmap-backed) and OpenBytes (caller-provided slice). f is nil and
// ownsMmap is false for OpenBytes, so Close knows not to call Munmap or
// close a file handle that doesn't exist.
func bootstrap(data []byte, f *os.File, ownsMmap bool) (*Document, error) {
	p := newPools()
	d := &Document{
		f:        f,
		data:     data,
		size:     int64(len(data)),
		ownsMmap: ownsMmap,
		xref:     xrefTable{entries: p.xrefEntriesBuf.Get().(map[int]*xrefEntry)},
		trailer:  make(Dict),
		objCache: p.objCacheBuf.Get().(map[int]Object),
		stmCache: p.stmCacheBuf.Get().(map[int]*objStream),
		loading:  make(map[int]bool),
		pools:    p,
	}

	startXRef, err := findStartXRef(data)
	if err != nil {
		// Last-ditch: try common fallback offsets for badly broken files.
		d.close()
		return nil, err
	}

	if err := d.parseXRef(startXRef); err != nil {
		// Partial xref is better than nothing; continue with a warning.
		// A real library might attempt a full linear scan here.
		_ = err
	}

	return d, nil
}

// close releases this Document's resources and returns its object/stream/
// xref maps to their shared pools (see pools' doc comment in stream.go) for
// reuse by the next Document opened in this process. The Document must not
// be used after close.
//
// For a Document from Open, this also unmaps the file and closes its
// handle. For a Document from OpenBytes, there is no OS-level mapping or
// file to release — close only clears pooled maps and internal references;
// the caller-provided byte slice is reclaimed by ordinary garbage
// collection once nothing else references it.
//
// Safe to call more than once: each resource is nil-guarded and cleared
// after being released, so a second close() is a no-op rather than
// double-returning the same map to its pool — which would otherwise let two
// unrelated Documents end up with aliases of the same underlying map,
// silently corrupting both.
func (d *Document) close() error {
	d.glyphs.mu.Lock()
	d.glyphs.results = nil
	d.glyphs.mu.Unlock()
	d.loadingMu.Lock()
	d.loading = nil
	d.loadingMu.Unlock()

	d.mu.Lock()
	defer d.mu.Unlock()
	d.fonts = fontCache{}
	d.xref.rows = nil
	d.structureStreams = structureStreams{}
	if d.structIndexCache != nil {
		*d.structIndexCache = structIndex{}
	}
	if d.data != nil {
		if d.ownsMmap {
			mappedBytes := mmap.MMap(d.data)
			if err := mappedBytes.Unmap(); err != nil {
				return err
			}
		}
		d.data = nil
	}

	if d.objCache != nil {
		putMapCapped(d.pools.objCacheBuf, d.objCache)
		d.objCache = nil
	}
	if d.stmCache != nil {
		putMapCapped(d.pools.stmCacheBuf, d.stmCache)
		d.stmCache = nil
	}
	if d.xref.entries != nil {
		putMapCapped(d.pools.xrefEntriesBuf, d.xref.entries)
		d.xref.entries = nil
	}

	if d.f != nil {
		err := d.f.Close()
		d.f = nil
		return err
	}
	return nil
}

// ─── Page access ─────────────────────────────────────────────────────────────

// PageCount returns the total number of pages in the document.
// The page tree is built lazily on the first call.
func (d *Document) PageCount() int {
	pt, err := d.getPageTree()
	if err != nil {
		return 0
	}
	return len(pt.pages)
}

// Page returns the i-th page (0-indexed).
// The returned *Page must be closed with Page.Close() when no longer needed.
func (d *Document) Page(i int) (*Page, error) {
	pt, err := d.getPageTree()
	if err != nil {
		return nil, err
	}
	if i < 0 || i >= len(pt.pages) {
		return nil, fmt.Errorf("pdf: page index %d out of range [0, %d)", i, len(pt.pages))
	}
	return d.loadPage(pt.pages[i], i)
}

// ─── Object resolution ───────────────────────────────────────────────────────

// Resolve dereferences an indirect reference. Results are cached.
// Returns Null{} (not an error) for free or missing objects.
func (d *Document) Resolve(ref Ref) (Object, error) {
	d.mu.RLock()
	if obj, ok := d.objCache[ref.Num]; ok {
		d.mu.RUnlock()
		return obj, nil
	}
	d.mu.RUnlock()

	d.loadingMu.Lock()
	if d.loading == nil {
		d.loading = make(map[int]bool)
	}
	if d.loading[ref.Num] {
		d.loadingMu.Unlock()
		return Null{}, fmt.Errorf("pdf: recursive resolution of object %d", ref.Num)
	}
	d.loading[ref.Num] = true
	d.loadingMu.Unlock()

	obj, err := d.loadObject(ref.Num)

	d.loadingMu.Lock()
	delete(d.loading, ref.Num)
	d.loadingMu.Unlock()

	if err != nil {
		return Null{}, err
	}
	d.mu.Lock()
	d.objCache[ref.Num] = obj
	d.mu.Unlock()
	return obj, nil
}

// trailerRef returns an indirect-reference-valued trailer entry. /Root and
// /Info are specified to be indirect references, but malformed files are
// common; callers must not panic on a direct object here.
func (d *Document) trailerRef(key Name) (Ref, bool) {
	ref, ok := d.trailer[key].(Ref)
	return ref, ok && ref.Num > 0
}

// DictGet returns d[key], dereferencing indirect references via Resolve.
// Returns Null{} (no error) if the key is absent or the value is null.
func (d *Document) DictGet(dict Dict, key Name) (Object, error) {
	v, ok := dict[key]
	if !ok {
		return Null{}, nil
	}
	if ref, ok := v.(Ref); ok {
		return d.Resolve(ref)
	}
	return v, nil
}

// resolveToDict resolves o to a Dict, following indirect references.
// Returns nil if o is not a Dict (or reference to a Dict).
func (d *Document) resolveToDict(o Object) Dict {
	if ref, ok := o.(Ref); ok {
		resolved, err := d.Resolve(ref)
		if err != nil {
			return nil
		}
		o = resolved
	}
	dict, _ := o.(Dict)
	return dict
}

// ─── Low-level object loading ─────────────────────────────────────────────────

func (d *Document) loadObject(num int) (Object, error) {
	e, ok := d.xref.lookup(num)
	if !ok {
		return Null{}, nil // treat missing as null, not an error
	}
	if e.free {
		return Null{}, nil
	}
	if e.compressed {
		return d.loadCompressedObject(num, &e)
	}

	if e.offset < 0 || e.offset >= int64(len(d.data)) {
		return Null{}, fmt.Errorf("pdf: object %d: offset %d out of range", num, e.offset)
	}
	p := NewParser(d.data, int(e.offset), d)
	p.skipObjectHeader()
	obj, err := p.ParseObject(false)
	if err != nil {
		return Null{}, fmt.Errorf("pdf: object %d: %w", num, err)
	}
	return obj, nil
}

// Some generators point directly at the value instead of the N G obj header.
func (p *Parser) skipObjectHeader() {
	start := p.Pos()
	p.next() // object number
	p.next() // generation
	if t := p.next(); t.Kind != TokKeyword || string(t.Bytes) != "obj" {
		p.lex.SetPos(start)
	}
}

// objStream holds the pre-decoded objects from a single ObjStm.
type objStream struct {
	nums    []int    // object numbers in order
	objects []Object // parallel slice
}

func (d *Document) loadCompressedObject(num int, e *xrefEntry) (Object, error) {
	d.stmMu.Lock()
	stm, ok := d.stmCache[e.objStmNum]
	decoded := d.structureStreams.get(e.objStmNum)
	d.stmMu.Unlock()

	// Page resources sometimes share a stream with structure elements.
	// Resolve still caches the requested object, without decoding the
	// stream again or materializing its unrelated structure dictionaries.
	if !ok && decoded != nil {
		return decoded.object(d, e.objStmIdx, structureRead{})
	}
	if !ok {
		var err error
		stm, err = d.parseObjStm(e.objStmNum)
		if err != nil {
			return Null{}, fmt.Errorf("pdf: ObjStm %d: %w", e.objStmNum, err)
		}
		d.stmMu.Lock()
		d.stmCache[e.objStmNum] = stm
		d.stmMu.Unlock()
	}

	return stm.object(e)
}

func (stm *objStream) object(e *xrefEntry) (Object, error) {
	if e.objStmIdx < 0 || e.objStmIdx >= len(stm.objects) {
		return Null{}, fmt.Errorf("pdf: ObjStm %d: index %d out of range", e.objStmNum, e.objStmIdx)
	}
	return stm.objects[e.objStmIdx], nil
}

// decodedObjStream keeps the header offsets so callers can parse individual
// objects without materializing the entire stream.
type decodedObjStream struct {
	num           int
	data          []byte
	nums, offsets []int
}

func (d *Document) decodeObjStm(stmNum int) (*decodedObjStream, error) {
	// Object streams must themselves be ordinary, uncompressed objects.
	// Following a compressed entry here could recurse through a cycle.
	if entry, ok := d.xref.lookup(stmNum); ok && entry.compressed {
		return nil, fmt.Errorf("object stream %d is itself compressed", stmNum)
	}
	stmObj, err := d.loadObject(stmNum)
	if err != nil {
		return nil, err
	}
	st, ok := stmObj.(*Stream)
	if !ok {
		return nil, fmt.Errorf("object is not a stream")
	}

	decoded, err := decodeStream(st, d.pools)
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	n := int(asInt(st.D[Name("N")]))
	first := int(asInt(st.D[Name("First")]))
	// Each object needs at least two integer tokens in the header. Bounding N
	// by the decoded size stops a tiny stream with a huge /N from allocating
	// gigabytes of slices before the header parse can fail.
	const maxObjStmObjects = 1 << 20
	if n <= 0 || n > maxObjStmObjects || n > len(decoded)/2 || first < 0 || first > len(decoded) {
		return nil, fmt.Errorf("invalid N=%d First=%d", n, first)
	}

	// Header: N pairs of (objNum offset) relative to 'first'.
	hdr := NewParser(decoded, 0, d)
	nums := make([]int, n)
	offsets := make([]int, n)
	for i := 0; i < n; i++ {
		t1 := hdr.next()
		t2 := hdr.next()
		if t1.Kind != TokInteger || t2.Kind != TokInteger {
			break
		}
		nums[i] = int(t1.Integer)
		offsets[i] = int(t2.Integer) + first
	}

	return &decodedObjStream{num: stmNum, data: decoded, nums: nums, offsets: offsets}, nil
}

func (d *Document) parseObjStm(stmNum int) (*objStream, error) {
	stream, err := d.decodeObjStm(stmNum)
	if err != nil {
		return nil, err
	}
	objects := make([]Object, len(stream.offsets))
	for i := range stream.offsets {
		objects[i], _ = stream.object(d, i, structureRead{})
	}
	return &objStream{nums: stream.nums, objects: objects}, nil
}

// ─── Page tree ────────────────────────────────────────────────────────────────

// pageInfo bundles a page's indirect reference with the inherited attributes
// accumulated as we descended the page tree (MediaBox, Resources, Rotate, …).
type pageInfo struct {
	inherited Dict
	ref       Ref
}

type pageTree struct {
	pages []pageInfo
}

func (d *Document) getPageTree() (*pageTree, error) {
	d.ptOnce.Do(func() {
		d.pt, d.ptErr = d.buildPageTree()
	})
	return d.pt, d.ptErr
}

func (d *Document) buildPageTree() (*pageTree, error) {
	// /Root → /Pages
	rootRef, ok := d.trailerRef(Name("Root"))
	if !ok {
		return nil, fmt.Errorf("pdf: missing or invalid /Root in trailer")
	}
	rootObj, err := d.Resolve(rootRef)
	if err != nil {
		return nil, fmt.Errorf("pdf: /Root: %w", err)
	}
	rootDict, ok := rootObj.(Dict)
	if !ok {
		return nil, fmt.Errorf("pdf: /Root is not a dict")
	}

	pagesObj, err := d.DictGet(rootDict, Name("Pages"))
	if err != nil {
		return nil, err
	}
	pagesDict := d.resolveToDict(pagesObj)
	if pagesDict == nil {
		return nil, fmt.Errorf("pdf: /Pages is not a dict")
	}
	pagesRef, _ := rootDict[Name("Pages")].(Ref)

	pt := &pageTree{}
	if err := d.collectPages(pagesRef, pagesDict, nil, pt, make(map[int]bool), 0); err != nil {
		return nil, err
	}
	return pt, nil
}

// maxPageTreeDepth bounds descent through /Kids. Real documents are far
// shallower; the limit is a backstop for cyclic or pathologically deep trees.
const maxPageTreeDepth = 256

// inheritableKeys are the PDF page attributes that flow down from Pages nodes.
var inheritableKeys = []Name{"MediaBox", "CropBox", "Rotate", "Resources", "UserUnit"}

func (d *Document) collectPages(nodeRef Ref, nodeDict Dict, inherited Dict, pt *pageTree, seen map[int]bool, depth int) error {
	if depth > maxPageTreeDepth {
		return fmt.Errorf("pdf: page tree deeper than %d levels", maxPageTreeDepth)
	}
	if nodeRef.Num > 0 {
		if seen[nodeRef.Num] {
			return fmt.Errorf("pdf: cyclic page tree at object %d", nodeRef.Num)
		}
		seen[nodeRef.Num] = true
		defer delete(seen, nodeRef.Num)
	}

	// Merge this node's inheritable attributes into a new inherited dict.
	inh := make(Dict, len(inherited)+4)
	for _, k := range inheritableKeys {
		if v, ok := inherited[k]; ok {
			inh[k] = v
		}
	}
	for _, k := range inheritableKeys {
		if v, ok := nodeDict[k]; ok {
			inh[k] = v
		}
	}

	typ := asName(dictGet(nodeDict, Name("Type")))
	switch typ {
	case "Pages", "": // treat missing Type as Pages (tolerant)
		kids, _ := nodeDict[Name("Kids")].(Array)
		for _, kid := range kids {
			ref, ok := kid.(Ref)
			if !ok {
				continue
			}
			kidObj, err := d.Resolve(ref)
			if err != nil {
				continue
			}
			kidDict, ok := kidObj.(Dict)
			if !ok {
				continue
			}
			if err := d.collectPages(ref, kidDict, inh, pt, seen, depth+1); err != nil {
				continue // tolerate subtree errors
			}
		}
	default: // "Page"
		pt.pages = append(pt.pages, pageInfo{ref: nodeRef, inherited: inh})
	}
	return nil
}

func (d *Document) loadPage(info pageInfo, index int) (*Page, error) {
	// Re-resolve in case the dict was evicted (shouldn't happen with our cache,
	// but defensive coding is good here).
	pageObj, err := d.Resolve(info.ref)
	if err != nil {
		return nil, err
	}
	pageDict, ok := pageObj.(Dict)
	if !ok {
		return nil, fmt.Errorf("pdf: page %d object is not a dict", index)
	}

	// Resources: page-level overrides inherited.
	var resDict Dict
	if r, ok := pageDict[Name("Resources")]; ok {
		resDict = d.resolveToDict(r)
	} else if r, ok := info.inherited[Name("Resources")]; ok {
		resDict = d.resolveToDict(r)
	}
	if resDict == nil {
		resDict = make(Dict)
	}

	return &Page{
		doc:       d,
		index:     index,
		ref:       info.ref,
		dict:      pageDict,
		Resources: resDict,
	}, nil
}

// ─── Catalog helpers ──────────────────────────────────────────────────────────

// Catalog returns the document catalog dictionary.
func (d *Document) Catalog() (Dict, error) {
	rootRef, ok := d.trailerRef(Name("Root"))
	if !ok {
		return nil, fmt.Errorf("pdf: missing or invalid /Root")
	}
	obj, err := d.Resolve(rootRef)
	if err != nil {
		return nil, err
	}
	dict, ok := obj.(Dict)
	if !ok {
		return nil, fmt.Errorf("pdf: /Root is not a dict")
	}
	return dict, nil
}

// Info returns the document information dictionary, or nil if absent.
func (d *Document) Info() Dict {
	infoRef, ok := d.trailerRef(Name("Info"))
	if !ok {
		return nil
	}
	obj, err := d.Resolve(infoRef)
	if err != nil {
		return nil
	}
	dict, _ := obj.(Dict)
	return dict
}

// IsEncrypted reports whether the document has an /Encrypt dictionary.
// Encrypted documents cannot currently be decoded.
func (d *Document) IsEncrypted() bool {
	_, ok := d.trailer[Name("Encrypt")]
	return ok
}

// PDFVersion returns the version from the file header (e.g. "1.7"),
// or an empty string if the header is missing or malformed.
func (d *Document) PDFVersion() string {
	if len(d.data) < 8 || !bytes.HasPrefix(d.data, []byte("%PDF-")) {
		return ""
	}
	// Only expose the version token, even if the first line has no newline.
	v := d.data[5:8]
	if !isDigit(v[0]) || v[1] != '.' || !isDigit(v[2]) || (len(d.data) > 8 && !isWS(d.data[8])) {
		return ""
	}
	return string(v)
}
