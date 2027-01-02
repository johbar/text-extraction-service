package pdf

import (
	"bytes"
	"compress/zlib"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const xmpStart = `<?xpacket begin=""?><x:xmpmeta xmlns:x="adobe:ns:meta/">
	<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
	<rdf:Description rdf:about="" xmlns:ua="http://www.aiim.org/pdfua/ns/id/"`
const xmpEnd = `</rdf:Description></rdf:RDF></x:xmpmeta><?xpacket end="w"?>`
const ua1XMP = xmpStart + `><ua:part> 1 </ua:part>` + xmpEnd
const ua2XMP = xmpStart + ` ua:part="2" ua:rev="2024">` + xmpEnd

func TestXMPPDFUAPart(t *testing.T) {
	for _, tc := range []struct {
		name, xml string
		want      int
	}{
		{"element", ua1XMP, 1},
		{"attribute", ua2XMP, 2},
		{"future part", xmpStart + ` ua:part="3">` + xmpEnd, 3},
		{"same part twice", xmpStart + ` ua:part="1"><ua:part>1</ua:part>` + xmpEnd, 1},
		{"conflicting parts", xmpStart + ` ua:part="2"><ua:part>1</ua:part>` + xmpEnd, 0},
		{"unrelated namespace", strings.Replace(ua1XMP, "pdfua/ns", "pdfa/ns", 1), 0},
		{"namespace alone", xmpStart + `><!-- <ua:part>1</ua:part> -->` + xmpEnd, 0},
		{"other resource", xmpStart + `><ua:other><rdf:Description ua:part="1"/></ua:other>` + xmpEnd, 0},
		{"malformed packet", strings.TrimSuffix(ua1XMP, xmpEnd), 0},
		{"zero", xmpStart + ` ua:part="0">` + xmpEnd, 0},
		{"invalid", xmpStart + ` ua:part="1x">` + xmpEnd, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseXMP([]byte(tc.xml)).PDFUAPart; got != tc.want {
				t.Fatalf("got part %d, want %d", got, tc.want)
			}
		})
	}
}

func TestPDFUACompressedMetadata(t *testing.T) {
	d := buildDocWithInfo(Dict{"Title": String("PDF/UA-2"), "pdfuaid:part": String("2")})
	defer d.Close()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write([]byte(metadataStart + ` ua:part="1" d:title="XMP">` + xmpEnd)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	d.trailer["Root"] = Ref{Num: 2}
	d.objCache[2] = Dict{"Metadata": Ref{Num: 3}}
	d.objCache[3] = &Stream{D: Dict{"Filter": Name("FlateDecode")}, Raw: buf.Bytes()}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if m := d.Metadata(); m.PDFUAPart != 1 || m.Title != "XMP" {
				t.Errorf("unexpected metadata %+v", m)
			}
		})
	}
	wg.Wait()
}

func TestDocumentArtifactsFollowPDFUAClaim(t *testing.T) {
	const content = `/Artifact << /Type /Pagination >> BDC
		BT /F1 12 Tf 20 160 Td (Header) Tj ET EMC
		/Artifact BMC BT /F1 12 Tf 20 140 Td (Decoration) Tj ET EMC
		BT /F1 12 Tf 20 100 Td (Body) Tj ET`
	for _, tc := range []struct {
		name, xmp string
		part      int
	}{
		{"undeclared", "", 0},
		{"unreadable", "<malformed", 0},
		{"part one", ua1XMP, 1},
		{"part two", ua2XMP, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// This fixture deliberately lacks a structure tree. Only XMP matters.
			d, err := OpenBytes(buildPDFWithXMP(t, content, tc.xmp))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			claimed := tc.part != 0
			if d.ClaimsPDFUA() != claimed || d.Metadata().PDFUAPart != tc.part {
				t.Fatalf("got part %d", d.PDFUAPart())
			}
			if part, ok := d.MetadataMap()["x-document-pdfua-part"]; ok != claimed || (ok && part != strconv.Itoa(tc.part)) {
				t.Fatalf("metadata part %q", part)
			}
			p, err := d.Page(0)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			check := func(api, text string, header, decoration bool) {
				t.Helper()
				if !strings.Contains(text, "Body") || strings.Contains(text, "Header") != header || strings.Contains(text, "Decoration") != decoration {
					t.Errorf("%s returned %q", api, text)
				}
			}
			extract := func(opts ...ExtractionOptions) string {
				t.Helper()
				s, err := p.ExtractString(opts...)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			txt, _ := d.Text(0)
			check("Text", txt, !claimed, !claimed)
			var out strings.Builder
			if err := d.StreamText(&out); err != nil {
				t.Fatal(err)
			}
			if out.String() != txt+"\n" {
				t.Fatalf("StreamText returned %q, want Text plus a newline (%q)", out.String(), txt+"\n")
			}

			// Page callers control filtering independently of the declaration.
			check("page default", extract(), false, false)
			check("all", extract(ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}), true, true)
			check("pagination", extract(ExtractionOptions{IncludeArtifactTypes: []Name{ArtifactTypePagination}}), true, false)
		})
	}
}

func TestNestedArtifactContent(t *testing.T) {
	pg := buildMinimalPage()
	pg.Resources["XObject"] = Dict{"Fm": &Stream{D: Dict{"Subtype": Name("Form")}, Raw: []byte("BT /F1 12 Tf 20 180 Td (FormText) Tj ET")}}
	content := []byte(`/Artifact BMC /Fm Do
		/Span << /ActualText (Replacement) >> BDC BT /F1 12 Tf 20 120 Td (Raw) Tj ET EMC EMC`)
	extract := func(types []Name) string {
		t.Helper()
		e := newExtractor(pg, nil, ExtractionOptions{IncludeArtifactTypes: types})
		if err := e.process(content); err != nil {
			t.Fatal(err)
		}
		return SpansToString(e.spans, true)
	}
	if got := extract(nil); got != "" {
		t.Errorf("expected no artifact text, got %q", got)
	}
	if got := extract(AllArtifactTypes); !strings.Contains(got, "Replacement") || !strings.Contains(got, "FormText") {
		t.Errorf("expected both nested artifacts, got %q", got)
	}
}
