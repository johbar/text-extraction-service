package pdf

import (
	"strings"
	"testing"
)

func hyphenPage(content string) (*Page, Dict) {
	pg := buildMinimalPage()
	pg.ref = Ref{Num: 2}
	pg.dict = Dict{"StructParents": Integer(17)}
	pg.loaded = true
	pg.content = []byte("BT /F1 12 Tf 70 700 Td " + content + " ET")
	elem := Dict{"Pg": pg.ref, "K": Integer(0), "ActualText": String("\xfe\xff\x00\xad")}
	leaf := Dict{"Limits": Array{Integer(17), Integer(17)}, "Nums": Array{Integer(17), Ref{Num: 3}}}
	root := Dict{"K": Ref{Num: 4}, "ParentTree": Dict{"Kids": Array{leaf}}}
	pg.doc.trailer = Dict{"Root": Ref{Num: 1}}
	pg.doc.objCache = map[int]Object{
		1: Dict{"StructTreeRoot": root},
		3: Array{Ref{Num: 4}},
		4: elem,
	}
	return pg, elem
}

func checkHyphenText(t *testing.T, pg *Page, want string) {
	t.Helper()
	got, err := pg.ExtractString()
	if err != nil || got != want {
		t.Errorf("ExtractString = %q, %v, want %q", got, err, want)
	}
	var b strings.Builder
	n, err := pg.WriteText(&b)
	if err != nil || n != int64(len(want)) || b.String() != want {
		t.Errorf("WriteText = %q (%d bytes), %v, want %q", b.String(), n, err, want)
	}
	spans, err := pg.ExtractText()
	if err != nil {
		t.Fatal(err)
	}
	if got := SpansToString(spans, true); got != want {
		t.Errorf("SpansToString = %q, want %q", got, want)
	}
}

const taggedHyphen = "/Span << /MCID 0 >> BDC (-) Tj EMC "

func TestSoftHyphenWrap(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"word", "(mobilisie) Tj " + taggedHyphen + "0 -14 Td (ren) Tj", "mobilisieren"},
		{"inline", "(well) Tj /Span << /ActualText <FEFF00AD> >> BDC (-) Tj EMC 0 -14 Td (known) Tj", "wellknown"},
		{"inline uppercase", "(Kramp) Tj /Span << /ActualText <FEFF00AD> >> BDC (-) Tj EMC 0 -14 Td (Karrenbauer) Tj", "Kramp-\nKarrenbauer"},
		{"ordinary", "(well-) Tj 0 -14 Td (known) Tj", "well-\nknown"},
		{"uppercase", "(Euro) Tj " + taggedHyphen + "0 -14 Td (Gruppe) Tj", "Euro-\nGruppe"},
		{"number", "(123) Tj " + taggedHyphen + "0 -14 Td (abc) Tj", "123-\nabc"},
		{"same line", "(well) Tj " + taggedHyphen + "(known) Tj", "well-known"},
		{"large gap", "(well) Tj " + taggedHyphen + "0 -80 Td (known) Tj", "well-\nknown"},
		{"right", "(well) Tj " + taggedHyphen + "50 -14 Td (known) Tj", "well-\nknown"},
		{"size change", "(well) Tj " + taggedHyphen + "0 -14 Td /F1 8 Tf (known) Tj", "well-\nknown"},
		{"multi glyph", "(wel) Tj /Span << /MCID 0 >> BDC (l-) Tj EMC 0 -14 Td (known) Tj", "well-\nknown"},
		{"multi run", "(wel) Tj /Span << /MCID 0 >> BDC [(l) (-)] TJ EMC 0 -14 Td (known) Tj", "well-\nknown"},
		{"inline override", "(well) Tj /Span << /MCID 0 /ActualText (-) >> BDC (-) Tj EMC 0 -14 Td (known) Tj", "well-\nknown"},
		{"nested", "(well) Tj /Span << /MCID 0 >> BDC /P BMC (-) Tj EMC EMC 0 -14 Td (known) Tj", "well-\nknown"},
		{"reused", "(well) Tj " + taggedHyphen + "0 -14 Td (known) Tj /Span << /MCID 0 >> BDC (.) Tj EMC", "well-\nknown."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pg, _ := hyphenPage(tc.content)
			checkHyphenText(t, pg, tc.want)
		})
	}
}

func TestSoftHyphenRequiresDirectParent(t *testing.T) {
	for name, change := range map[string]func(*Page, Dict){
		"wrong key":           func(pg *Page, _ Dict) { pg.dict["StructParents"] = Integer(18) },
		"wrong page":          func(_ *Page, d Dict) { d["Pg"] = Ref{Num: 5} },
		"wrong id":            func(_ *Page, d Dict) { d["K"] = Integer(1) },
		"indirect descendant": func(_ *Page, d Dict) { d["K"] = Array{Integer(0)} },
		"visible hyphen":      func(_ *Page, d Dict) { d["ActualText"] = String("-") },
	} {
		t.Run(name, func(t *testing.T) {
			pg, elem := hyphenPage("(well) Tj " + taggedHyphen + "0 -14 Td (known) Tj")
			change(pg, elem)
			checkHyphenText(t, pg, "well-\nknown")
		})
	}
}

func TestSoftHyphenRejectsNewNeighboursAfterOrdering(t *testing.T) {
	pg, _ := hyphenPage("(well) Tj " + taggedHyphen +
		"0 -28 Td /P << /MCID 2 >> BDC (other) Tj EMC " +
		"0 14 Td /P << /MCID 1 >> BDC (known) Tj EMC")
	root := pg.doc.objCache[1].(Dict)["StructTreeRoot"].(Dict)
	root["K"] = Array{Ref{Num: 4}, Dict{"Pg": pg.ref, "K": Array{Integer(1), Integer(2)}}}
	checkHyphenText(t, pg, "well-\nknown\nother")
}
