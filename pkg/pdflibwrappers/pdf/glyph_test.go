package pdf

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"testing"

	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

func notoSubset(t *testing.T) ([]byte, *sfnt.Font) {
	t.Helper()
	data, err := os.ReadFile("testdata/NotoSans-subset.ttf")
	if err != nil {
		t.Fatal(err)
	}
	p := parseTrueType(data)
	if p == nil {
		t.Fatal("invalid fixture")
	}
	return data, p
}

func glyphIndex(t *testing.T, p *sfnt.Font, r rune) uint16 {
	t.Helper()
	gid, err := p.GlyphIndex(nil, r)
	if err != nil || gid == 0 {
		t.Fatalf("missing fixture glyph %c: %v", r, err)
	}
	return uint16(gid)
}

func cidFont(data []byte) Dict {
	return Dict{"Subtype": Name("Type0"), "Encoding": Name("Identity-H"), "DescendantFonts": Array{
		Dict{"Subtype": Name("CIDFontType2"), "FontDescriptor": Dict{"FontFile2": &Stream{Raw: data}}},
	}}
}

func checkGlyphExtraction(t *testing.T, pg *Page, want string) {
	t.Helper()
	spans, err := pg.ExtractText()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(SpansToString(spans, false)); got != want {
		t.Errorf("spans %q, want %q (%+v)", got, want, spans)
	}
	got, err := pg.ExtractString()
	if err != nil || strings.TrimSpace(got) != want {
		t.Errorf("stream %q, %v, want %q", got, err, want)
	}
}

func TestSubsetWithoutUnicodeTables(t *testing.T) {
	data, p := notoSubset(t)
	const want = "ĂöÖÁÀÂÃĀÄüÜéèêëžŽřňŇńŃźŹżŻėőŐűŰñÑõÕôÔóÓúÚÍùÙûÛĎÅí"
	var raw []byte
	for _, r := range want {
		raw = binary.BigEndian.AppendUint16(raw, glyphIndex(t, p, r))
	}
	// Remove cmap and post from the table directory as in PDFBox CID subsets.
	for i := range int(binary.BigEndian.Uint16(data[4:])) {
		tag := data[12+i*16 : 16+i*16]
		if string(tag) == "cmap" || string(tag) == "post" {
			tag[0] = '_'
		}
	}
	original := bytes.Clone(data)
	pg := pooledContentPage(newPoolTestDoc(), string(raw))
	defer pg.Close()
	dict := cidFont(data)
	delete(pg.fonts, "F1")
	pg.Resources = Dict{"Font": Dict{"F1": dict}}
	checkGlyphExtraction(t, pg, want)
	if !bytes.Equal(data, original) {
		t.Fatal("modified PDF data")
	}
	// A new wrapper for the same document/font should use cached results.
	f, err := loadFont(pg.doc, dict)
	if err != nil {
		t.Fatal(err)
	}
	if f.ToUnicode(uint32(binary.BigEndian.Uint16(raw))) != 'Ă' || f.outlines.loaded {
		t.Fatal("did not reuse document match")
	}
}

func TestCIDsAndMappingPrecedence(t *testing.T) {
	data, p := notoSubset(t)
	dict := cidFont(data)
	desc := dict["DescendantFonts"].(Array)[0].(Dict)
	desc["W"] = Array{Integer(1), Array{Integer(530), Integer(600)}}
	mapping := make([]byte, 6)
	binary.BigEndian.PutUint16(mapping[2:], glyphIndex(t, p, 'ő'))
	binary.BigEndian.PutUint16(mapping[4:], glyphIndex(t, p, 'ü'))
	desc["CIDToGIDMap"] = &Stream{Raw: mapping}
	dict["Encoding"] = &Stream{Raw: []byte("1 begincodespacerange <00> <ff> endcodespacerange 1 begincidrange <41> <42> 1 endcidrange 1 begincidchar <43> 2 endcidchar")}
	dict["ToUnicode"] = &Stream{Raw: []byte("1 beginbfchar <41> <00660069> endbfchar")}
	pg := buildMinimalPage()
	f, err := loadFont(pg.doc, dict)
	if err != nil {
		t.Fatal(err)
	}
	if f.ToUnicodeString('A') != "fi" || f.outlines.loaded {
		t.Fatal("ToUnicode must take priority")
	}
	if f.GlyphWidth('B') != 600 {
		t.Fatal("CID width")
	}
	pg.fonts["F1"] = f
	pg.dict = Dict{"Contents": &Stream{Raw: []byte("BT /F1 12 Tf (ABC) Tj /Span << /ActualText (X) >> BDC (D) Tj EMC ET")}}
	defer pg.Close()
	checkGlyphExtraction(t, pg, "fiüüX")
	if len(pg.doc.glyphs.results) != 2 {
		t.Fatal("explicitly mapped or suppressed glyph was classified")
	}
	if f.ToUnicode('D') != '\uFFFD' {
		t.Fatal("unmapped CID emitted as Unicode")
	}
}

func TestSimpleGlyphRecovery(t *testing.T) {
	data, _ := notoSubset(t)
	d := newPoolTestDoc()
	dict := Dict{"Subtype": Name("TrueType"), "FontDescriptor": Dict{"FontFile2": &Stream{Raw: data}},
		"Encoding": Dict{"Differences": Array{Integer('A'), Name("C252"), Name("C128512"), Integer('ü'), Name("unknown")}}}
	f, err := loadFont(d, dict)
	if err != nil {
		t.Fatal(err)
	}
	if f.ToUnicode('A') != 'ü' || f.ToUnicode('B') != '😀' || f.outlines.loaded {
		t.Fatal("decimal recovery")
	}
	if got := f.ToUnicode('ü'); got != 'ü' {
		t.Errorf("simple outline: %c", got)
	}
	for _, name := range []string{"c252", "gid123", "C+252", "C252.alt", "C31", "C127", "C159", "C55296", "C57343", "C1114112", "C4294967548"} {
		if v := glyphNameToRune(name); v != 0 {
			t.Errorf("%s decoded as %U", name, v)
		}
	}
}

func TestUncertainOutlines(t *testing.T) {
	data, p := notoSubset(t)
	f, _ := loadFont(newPoolTestDoc(), cidFont(data))
	for _, r := range "çÇşŞțȚșȘąĄęĘạẠẹẸọỌụỤğĞăčČáàâãåāäÉÈÊËšŠŘćĆĖ" {
		got := f.ToUnicode(uint32(glyphIndex(t, p, r)))
		if got != '\uFFFD' && got != r {
			t.Errorf("%c misread as %c", r, got)
		}
	}
}

func TestGlyphBudgetAndUnsupportedFonts(t *testing.T) {
	data, p := notoSubset(t)
	d := newPoolTestDoc()
	dict := cidFont(data)
	dict["Encoding"] = Name("Identity-V")
	vertical, _ := loadFont(d, dict)
	if vertical.outlines != nil {
		t.Fatal("vertical font enabled")
	}
	broken, _ := loadFont(d, cidFont([]byte("broken")))
	broken.ToUnicode(42)
	if len(d.glyphs.results) != 0 {
		t.Fatal("unsupported font consumed budget")
	}
	f, _ := loadFont(d, cidFont(data))
	code := uint32(glyphIndex(t, p, 'ü'))
	for range 2 {
		if f.ToUnicode(code) != 'ü' {
			t.Fatal("missing ü")
		}
	}
	for i := range maxGlyphAttempts {
		f.ToUnicode(uint32(i + 1000))
	}
	if len(d.glyphs.results) != maxGlyphAttempts || f.ToUnicode(code) != 'ü' || f.ToUnicode(uint32(glyphIndex(t, p, 'ä'))) != '\uFFFD' {
		t.Fatal("budget or cache")
	}
}

func TestGlyphContextAcrossStrings(t *testing.T) {
	for _, tc := range []struct{ commands, want string }{
		{"[(p)(i)(a)] TJ", "pla"},
		{"(u) Tj (l) Tj", "ul"},
		{"(i) Tj (i:) Tj", "II:"},
		{"(1) Tj (,) Tj (2) Tj", "1,2"},
		{"(e,) Tj", "e,"},
		{"(A) Tj (i) Tj (B) Tj", "A B"},
		{"(p) Tj (i) Tj 20 0 Td (a) Tj", "p a"},
	} {
		t.Run(tc.commands, func(t *testing.T) {
			pg := buildMinimalPage()
			f := pg.fonts["F1"]
			f.outlines = newOutlineFont(pg.doc, Dict{}, Dict{"FontFile2": &Stream{}}, nil)
			pg.doc.glyphs.results = map[glyphKey]recognition{}
			for code, candidate := range map[uint32]string{'i': "I", 'l': "l", ',': ","} {
				f.encoding[code] = 0
				pg.doc.glyphs.results[glyphKey{f.outlines.dict, code}] = recognition{candidate: candidate}
			}
			pg.dict = Dict{"Contents": &Stream{Raw: []byte("BT /F1 12 Tf " + tc.commands + " ET")}}
			defer pg.Close()
			checkGlyphExtraction(t, pg, tc.want)
		})
	}
}

func TestGlyphSpaceMetrics(t *testing.T) {
	for _, tc := range []struct {
		gid     sfnt.GlyphIndex
		code    uint32
		width   float64
		advance int
		space   float64
		want    bool
	}{
		{3, 3, 278, 278, 1000, true},
		{0, 31, 277, 277, 277, true},
		{0, 42, 277, 277, 277, false},
		{0, 31, 277, 277, 1000, false},
		{3, 3, 0, 0, 0, false},
		{3, 3, 278, 500, 278, false},
		{3, 3, 500, 500, 1000, false},
	} {
		if isSpace(tc.gid, tc.code, tc.width, tc.advance, tc.space) != tc.want {
			t.Errorf("space metrics %+v", tc)
		}
	}
}

func TestGeometricPunctuation(t *testing.T) {
	for _, tc := range []struct {
		w, h, bottom, skew, advance int
		want                        string
	}{
		{90, 90, 0, 0, 278, "."},
		{730, 85, 260, 0, 708, "–"},
		{900, 85, 260, 0, 1000, "—"},
		{730, 85, -80, 0, 708, ""},
		{108, 720, 0, 170, 278, "/"},
		{108, 720, 0, -170, 278, ""},
	} {
		var path sfnt.Segments
		for i, x := range []int{0, tc.skew, tc.skew + tc.w, tc.w, 0} {
			s := sfnt.Segment{Op: sfnt.SegmentOpLineTo}
			if i == 0 {
				s.Op = sfnt.SegmentOpMoveTo
			}
			y := tc.bottom
			if i == 1 || i == 2 {
				y += tc.h
			}
			s.Args[0] = fixed.P(x, -y)
			path = append(path, s)
		}
		f, ok := describeGlyph(path, tc.advance)
		if got := punctuation(f, glyphMatch{best: ".", distance: .24}); !ok || got.text != tc.want {
			t.Errorf("shape %+v: got %+v", tc, got)
		}
	}
}

func TestContextAcrossSubsets(t *testing.T) {
	a, b := fallbackFont(), fallbackFont()
	left := glyphPosition{font: a, text: "e", endX: 5, em: 10, dx: 1}
	candidate := glyphPosition{font: b, text: ",", x: 5, endX: 10, em: 10, dx: 1}
	right := glyphPosition{font: b, text: " ", x: 10, em: 10, dx: 1}
	if contextualGlyph(left, candidate, right) != "," {
		t.Fatal("comma at subset boundary")
	}
	candidate.text = "l"
	right.text = "a"
	if contextualGlyph(left, candidate, right) != "" {
		t.Fatal("letter across font change")
	}
	candidate.text = ","
	left.em = 8
	right.text = " "
	if contextualGlyph(left, candidate, right) != "" {
		t.Fatal("comma across scale change")
	}
}
