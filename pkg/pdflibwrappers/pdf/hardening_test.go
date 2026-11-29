package pdf

import (
	"bytes"
	"compress/zlib"
	"testing"
	"time"
)

func TestResolveSelfReferentialLengthDoesNotRecurse(t *testing.T) {
	src := []byte("1 0 obj\n<< /Length 1 0 R >>\nstream\nabc\nendstream\nendobj\n")
	d := &Document{
		data:     src,
		trailer:  make(Dict),
		pools:    newPools(),
		objCache: make(map[int]Object),
		loading:  make(map[int]bool),
		xref: xrefTable{entries: map[int]*xrefEntry{
			1: {offset: 0},
		}},
	}

	done := make(chan struct{})
	go func() {
		obj, err := d.Resolve(Ref{Num: 1})
		if err != nil {
			t.Errorf("Resolve: %v", err)
		} else if _, ok := obj.(*Stream); !ok {
			t.Errorf("Resolve returned %T, want *Stream", obj)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Resolve recursed forever on a self-referential /Length")
	}
}

func TestMalformedTrailerRefsReturnErrors(t *testing.T) {
	d := &Document{trailer: Dict{
		Name("Root"): Dict{Name("Type"): Name("Catalog")},
		Name("Info"): String("not a dict"),
	}}

	if _, err := d.Catalog(); err == nil {
		t.Error("Catalog accepted a direct /Root object")
	}
	if got := d.Info(); got != nil {
		t.Errorf("Info returned %v for a direct /Info string", got)
	}
}

func TestPageTreeCycleDoesNotRecurse(t *testing.T) {
	d := &Document{
		pools:    newPools(),
		trailer:  Dict{Name("Root"): Ref{Num: 1}},
		objCache: make(map[int]Object),
		loading:  make(map[int]bool),
	}
	d.objCache[1] = Dict{
		Name("Type"):  Name("Catalog"),
		Name("Pages"): Ref{Num: 2},
	}
	d.objCache[2] = Dict{
		Name("Type"): Name("Pages"),
		Name("Kids"): Array{Ref{Num: 2}},
	}

	done := make(chan struct{})
	var pt *pageTree
	go func() {
		pt, _ = d.getPageTree()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("page-tree cycle detection did not return")
	}
	if pt == nil {
		t.Fatal("getPageTree returned a nil tree")
	}
	if len(pt.pages) != 0 {
		t.Fatalf("cyclic subtree produced %d pages, want 0", len(pt.pages))
	}
}

func TestXRefWidthValidation(t *testing.T) {
	if _, err := validateXRefWidths([3]int{1, -1, 2}); err == nil {
		t.Error("negative /W width was accepted")
	}
	if _, err := validateXRefWidths([3]int{9, 0, 0}); err == nil {
		t.Error("/W width wider than 8 bytes was accepted")
	}
	if n, err := validateXRefWidths([3]int{1, 2, 4}); err != nil || n != 7 {
		t.Errorf("validateXRefWidths(valid) = (%d, %v), want (7, nil)", n, err)
	}
}

func TestCIDWidthsMalformedRangeTerminates(t *testing.T) {
	f := &Font{}
	done := make(chan struct{})
	go func() {
		loadCIDWidths(&Document{}, f, Dict{
			Name("W"): Array{Integer(0), Integer(-1), Integer(100)},
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("CID /W range loop did not terminate")
	}
	if len(f.widthMap) != 0 {
		t.Errorf("malformed /W produced %d width entries", len(f.widthMap))
	}
}

func TestPNGPredictorInvalidParameters(t *testing.T) {
	parm := Dict{
		Name("Columns"):          Integer(1 << 40),
		Name("Colors"):           Integer(8),
		Name("BitsPerComponent"): Integer(8),
	}
	if _, err := pngPredictor(make([]byte, 16), parm, newPools()); err == nil {
		t.Error("PNG predictor accepted overflowing parameters")
	}
}

func TestToUnicodeMultiRuneMappingAndCodespace(t *testing.T) {
	cm := parseCMap([]byte(`1 begincodespacerange
<00> <FF>
endcodespacerange
1 beginbfchar
<01> <00660069>
endbfchar
`))
	if got, ok := cm.lookupString(0x01); !ok || got != "fi" {
		t.Errorf("lookupString(0x01) = (%q, %v), want (\"fi\", true)", got, ok)
	}
	if n := cm.codeLength([]byte{0x01, 0x02}); n != 1 {
		t.Errorf("codeLength = %d, want 1", n)
	}

	f := &Font{isComposite: true, toUnicodeCMap: cm}
	if got := f.ToUnicodeString(0x01); got != "fi" {
		t.Errorf("ToUnicodeString(0x01) = %q, want %q", got, "fi")
	}
	if code, _, n := f.NextCode([]byte{0x01, 0x02}); n != 1 || code != 0x01 {
		t.Errorf("NextCode = (%d, %d), want (1, 1)", code, n)
	}

	// A Type0 font with a one-byte /Encoding CMap but no ToUnicode must also
	// consume one byte at a time.
	enc := parseCMap([]byte(`1 begincodespacerange
<00> <FF>
endcodespacerange
`))
	f2 := &Font{isComposite: true, encodingCMap: enc}
	if code, _, n := f2.NextCode([]byte{0x41, 0x42}); n != 1 || code != 0x41 {
		t.Errorf("NextCode with /Encoding CMap = (%d, %d), want (65, 1)", code, n)
	}
}

func TestEnsureContentFailureCanRetry(t *testing.T) {
	var good bytes.Buffer
	zw := zlib.NewWriter(&good)
	if _, err := zw.Write([]byte("BT ET")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	st := &Stream{
		D:   Dict{Name("Filter"): Name("FlateDecode")},
		Raw: []byte("not zlib data"),
	}
	d := &Document{pools: newPools(), objCache: map[int]Object{1: st}}
	pg := &Page{
		doc:       d,
		dict:      Dict{Name("Contents"): Ref{Num: 1}},
		Resources: Dict{},
	}

	if err := pg.ensureContent(); err == nil {
		t.Fatal("ensureContent accepted invalid Flate data")
	}
	if pg.loaded || len(pg.content) != 0 {
		t.Fatal("failed ensureContent was cached as a successful load")
	}

	st.Raw = good.Bytes()
	if err := pg.ensureContent(); err != nil {
		t.Fatalf("retry after fixing stream: %v", err)
	}
	if got := string(pg.content); got != "BT ET" {
		t.Errorf("retried content = %q, want %q", got, "BT ET")
	}
	pg.Close()
}

func TestFormXObjectRestoresTextState(t *testing.T) {
	pg := &Page{
		doc: &Document{pools: newPools()},
		Resources: Dict{Name("XObject"): Dict{Name("Fm0"): &Stream{
			D:   Dict{Name("Subtype"): Name("Form")},
			Raw: []byte("BT ET"),
		}}},
	}
	e := newExtractor(pg, nil, ExtractionOptions{})
	e.inText = true
	e.blockStartSpan, e.blockStartMeta, e.blockStartArena = 11, 22, 33
	e.spans = make([]TextSpan, 11)
	e.meta = make([]spanMeta, 22)
	e.arena = make([]byte, 33)

	e.doXObject("Fm0")

	if !e.inText {
		t.Error("Form XObject left inText=false in caller")
	}
	if e.blockStartSpan != 11 || e.blockStartMeta != 22 || e.blockStartArena != 33 {
		t.Errorf("Form XObject corrupted block starts: (%d, %d, %d)",
			e.blockStartSpan, e.blockStartMeta, e.blockStartArena)
	}
}

func TestRecursiveFormXObjectDepthCap(t *testing.T) {
	st := &Stream{
		D:   Dict{Name("Subtype"): Name("Form")},
		Raw: []byte("/Fm0 Do"),
	}
	pg := &Page{
		doc:       &Document{pools: newPools()},
		Resources: Dict{Name("XObject"): Dict{Name("Fm0"): st}},
	}
	e := newExtractor(pg, nil, ExtractionOptions{})

	done := make(chan struct{})
	go func() {
		e.doXObject("Fm0")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("self-referential Form XObject did not hit the depth cap")
	}
}

func TestHasImagesFromXObjectResources(t *testing.T) {
	pg := &Page{
		doc: &Document{pools: newPools()},
		Resources: Dict{Name("XObject"): Dict{Name("Im0"): &Stream{
			D: Dict{Name("Subtype"): Name("Image")},
		}}},
	}
	if !pg.HasImages() {
		t.Error("page with an image XObject reported no images")
	}
}
