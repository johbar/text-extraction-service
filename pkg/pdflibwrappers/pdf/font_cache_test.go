package pdf

import (
	"bytes"
	"sync"
	"testing"
)

func fontForResource(t *testing.T, doc *Document, name Name, obj Object) *Font {
	t.Helper()
	pg := &Page{doc: doc, Resources: Dict{"Font": Dict{name: obj}}}
	defer pg.Close()
	f, err := pg.Font(name)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := pg.Font(name); err != nil || again != f {
		t.Fatalf("page-local font changed on second lookup, err = %v", err)
	}
	return f
}

func TestFontCachePageIsolation(t *testing.T) {
	doc := newPoolTestDoc()
	ref := Ref{Num: 7, Gen: 1}
	doc.objCache[7] = Dict{
		"Subtype": Name("TrueType"), "Name": Name("Book"),
		"Widths": Array{Integer(555)}, "FontDescriptor": Dict{"FontFile2": Ref{Num: 8}},
		"ToUnicode": &Stream{Raw: []byte("1 beginbfchar <01> <00FC> endbfchar")},
	}
	first := fontForResource(t, doc, "F1", ref)
	if first.outlines == nil || first.toUnicodeCMap == nil || len(first.widths) != 1 {
		t.Fatal("expected parsed font, widths and outline wrapper")
	}
	first.Name = "changed"
	first.outlines.loaded = true
	for _, name := range []Name{"F2", "F1"} {
		next := fontForResource(t, doc, name, ref)
		if next == first || next.Name != "Book" || next.outlines == first.outlines || next.outlines.loaded {
			t.Fatal("mutable font state leaked across pages")
		}
		if next.toUnicodeCMap != first.toUnicodeCMap || &next.widths[0] != &first.widths[0] || next.ToUnicodeString(1) != "ü" {
			t.Fatal("expected reuse of parsed mapping and widths")
		}
		next.Name = "changed again"
		next.outlines.loaded = true
	}
	if doc.cachedFont(Ref{Num: 7}) != nil {
		t.Fatal("different object generations shared a template")
	}
	doc.Close()
	if doc.cachedFont(ref) != nil {
		t.Fatal("Close retained a font template")
	}
}

func TestFontCacheResourceScopes(t *testing.T) {
	doc := newPoolTestDoc()
	defer doc.Close()
	doc.objCache[1] = Dict{"Subtype": Name("Type1")}
	doc.objCache[2] = Dict{"Subtype": Name("Type1"), "Encoding": Dict{"Differences": Array{Integer(65), Name("B")}}}
	form := &Stream{
		D:   Dict{"Subtype": Name("Form"), "Resources": Dict{"Font": Dict{"F1": Ref{Num: 2}}}},
		Raw: []byte("BT /F1 12 Tf 20 0 Td (A) Tj ET"),
	}
	// Translate the repeated pair so overprint suppression keeps both.
	const pair = "BT /F1 12 Tf (A) Tj ET /Fm Do"
	pg := &Page{doc: doc, loaded: true,
		Resources: Dict{"Font": Dict{"F1": Ref{Num: 1}}, "XObject": Dict{"Fm": form}},
		content:   []byte(pair + " 1 0 0 1 50 0 cm " + pair),
	}
	defer pg.Close()
	spans, err := pg.ExtractText()
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for _, span := range spans {
		text += span.Text
	}
	if text != "ABAB" {
		t.Fatalf("page and form fonts produced %q", text)
	}
	for _, name := range []Name{"Direct1", "Direct2"} {
		if got := fontForResource(t, doc, "F1", Dict{"Name": name}); got.Name != name {
			t.Fatalf("direct font %s resolved to %s", name, got.Name)
		}
	}
}

func TestFontCacheEviction(t *testing.T) {
	doc := newPoolTestDoc()
	defer doc.Close()
	for i := 1; i <= len(doc.fonts.entries)+1; i++ {
		doc.objCache[i] = Dict{"Subtype": Name("Type1")}
		fontForResource(t, doc, "F1", Ref{Num: i})
	}
	if doc.cachedFont(Ref{Num: 1}) != nil || doc.cachedFont(Ref{Num: 2}) == nil {
		t.Fatal("expected only the oldest template to be evicted")
	}
}

func TestFontCacheSkipsPartialAndOversizedFonts(t *testing.T) {
	doc := newPoolTestDoc()
	defer doc.Close()
	ref := Ref{Num: 1}
	for i, dict := range []Dict{
		{"ToUnicode": &Stream{D: Dict{"Filter": Name("FlateDecode")}, Raw: []byte("broken")}},
		{"ToUnicode": &Stream{Raw: bytes.Repeat([]byte(" "), maxCachedCMapBytes+1)}},
		{"Widths": make(Array, 257)},
		{"Widths": Ref{Num: 2}},
	} {
		doc.loading = map[int]bool{2: true}
		doc.objCache[1] = dict
		fontForResource(t, doc, "F1", ref)
		if doc.cachedFont(ref) != nil {
			t.Fatalf("case %d cached a partial or oversized font", i)
		}
	}
	doc.objCache[2] = Array{Integer(450)}
	if got := fontForResource(t, doc, "F1", ref).GlyphWidth(0); got != 450 {
		t.Fatalf("width after retry = %v", got)
	}
}

func TestFontCacheConcurrentPages(t *testing.T) {
	doc := newPoolTestDoc()
	defer doc.Close()
	doc.objCache[1] = Dict{"Name": Name("Original")}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			pg := &Page{doc: doc, Resources: Dict{"Font": Dict{"F": Ref{Num: 1}}}}
			defer pg.Close()
			f, err := pg.Font("F")
			if err != nil {
				t.Error(err)
				return
			}
			if f.Name != "Original" {
				t.Errorf("font changed to %q by another page", f.Name)
			}
			f.Name = "Modified"
		})
	}
	wg.Wait()
	if doc.fonts.next != 1 {
		t.Errorf("expected a single cached template, next = %d", doc.fonts.next)
	}
}
