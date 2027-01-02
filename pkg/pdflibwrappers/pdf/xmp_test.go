package pdf

import (
	"strings"
	"testing"
	"time"
)

const metadataStart = xmpStart + `
	xmlns:d="http://purl.org/dc/elements/1.1/"
	xmlns:p="http://ns.adobe.com/pdf/1.3/"
	xmlns:xmp="http://ns.adobe.com/xap/1.0/"`

func docWithMetadata(t *testing.T, info Dict, packet string) *Document {
	t.Helper()
	d := buildDocWithInfo(info)
	t.Cleanup(d.Close)
	d.trailer["Root"] = Ref{Num: 2}
	d.objCache[2] = Dict{"Metadata": Ref{Num: 3}}
	d.objCache[3] = &Stream{D: Dict{}, Raw: []byte(packet)}
	return d
}

func TestMetadataPrefersXMP(t *testing.T) {
	const packet = metadataStart + ` ua:part="1" p:Producer=" XMP producer " xmp:CreatorTool="Editor">
		<d:title><rdf:Alt>
			<rdf:li xml:lang="de">Titel</rdf:li>
			<rdf:li xml:lang="x-default"> Title &amp; subtitle </rdf:li>
			<rdf:li xml:lang="fr">Titre</rdf:li>
		</rdf:Alt></d:title>
		<d:creator><rdf:Seq>
			<rdf:li> Ada </rdf:li><rdf:li> </rdf:li><rdf:li>René</rdf:li>
		</rdf:Seq></d:creator>
		<d:description><rdf:Alt>
			<rdf:li xml:lang="x-default"> </rdf:li>
			<rdf:li xml:lang="de">Überblick</rdf:li><rdf:li xml:lang="en">Overview</rdf:li>
		</rdf:Alt></d:description>
		<p:Keywords> one, two </p:Keywords>
		<xmp:CreateDate>2020-03-01T22:35+02:00</xmp:CreateDate>
		<xmp:ModifyDate>2021-06-01T12:00:00.123Z</xmp:ModifyDate>` + xmpEnd
	d := docWithMetadata(t, Dict{
		"Title": String("old"), "Subject": String("old"), "Keywords": String("old"),
		"Author": String("old"), "Creator": String("old"), "Producer": String("old"),
		"CreationDate": String("D:20230101"), "ModDate": String("D:20240101"),
		"Source": String("archive"),
	}, packet)
	if !d.ClaimsPDFUA() {
		t.Fatal("missing PDF/UA claim")
	}
	// The first claim query should already have cached the whole packet.
	delete(d.objCache, 3)
	m := d.Metadata()
	if m.Title != "Title & subtitle" || m.Subject != "Überblick" || m.Author != "Ada; René" ||
		m.Keywords != "one, two" || m.Creator != "Editor" || m.Producer != "XMP producer" {
		t.Errorf("unexpected XMP fields %+v", m)
	}
	if m.CreationDate.Format(time.RFC3339) != "2020-03-01T22:35:00+02:00" ||
		m.ModDate.Format(time.RFC3339Nano) != "2021-06-01T12:00:00.123Z" {
		t.Errorf("unexpected dates %v, %v", m.CreationDate, m.ModDate)
	}
	if m.RawCreationDate != "D:20230101" || m.RawModDate != "D:20240101" ||
		m.Custom["Source"] != "archive" || d.infoString(d.Info(), "Title") != "old" {
		t.Errorf("missing /Info data %+v", m)
	}
}

func TestMetadataPerFieldFallback(t *testing.T) {
	const packet = metadataStart + ` ua:part="2" d:title="   " xmp:CreateDate="2023-02-29">
		<d:creator>Author</d:creator>
		<d:subject><rdf:Bag><rdf:li>Tag</rdf:li></rdf:Bag></d:subject>
		<xmp:ModifyDate>2023-09</xmp:ModifyDate>
		<p:Keywords> </p:Keywords>
		<p:extra><rdf:Description p:Producer="nested" /></p:extra>
		<ua:part>1</ua:part>
		<other:Producer xmlns:other="urn:other">wrong namespace</other:Producer>` + xmpEnd
	d := docWithMetadata(t, Dict{
		"Title": String("Report"), "Subject": String("Finance"), "Producer": String("Writer"),
		"Keywords": String("one,\r\ntwo"), "CreationDate": String("D:20160229"),
	}, packet)
	m := d.Metadata()
	if m.PDFUAPart != 0 || m.Title != "Report" || m.Author != "Author" || m.Subject != "Finance" ||
		m.Producer != "Writer" || m.Keywords != "one,\r\ntwo" ||
		m.CreationDate.Format(time.DateOnly) != "2016-02-29" || m.ModDate.Format(time.DateOnly) != "2023-09-01" {
		t.Errorf("unexpected merged metadata %+v", m)
	}
	if got := d.MetadataMap()["x-document-keywords"]; got != "one, two" {
		t.Errorf("keywords header = %q", got)
	}
}

func TestMetadataXMPWithoutInfo(t *testing.T) {
	const packet = metadataStart + ` d:title="Title"></rdf:Description>
		<rdf:Description xmlns:dc="http://purl.org/dc/elements/1.1/">
			<dc:description>First&#10;second</dc:description>` + xmpEnd
	data := buildPDFWithXMP(t, "Body", packet)
	copy(data, "%PDF-2.0")
	d, err := OpenBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if m := d.Metadata(); m.PDFVersion != "2.0" || m.Title != "Title" || m.Subject != "First\nsecond" {
		t.Errorf("unexpected XMP-only metadata %+v", m)
	}
	if got := d.MetadataMap()["x-document-subject"]; got != "First second" {
		t.Errorf("subject header = %q", got)
	}
}

func TestMetadataRejectsUnreadableXMP(t *testing.T) {
	const start = metadataStart + ` ua:part="1" d:title="partial">`
	for _, packet := range []string{
		start + "<d:creator>unfinished",
		start + strings.Repeat("<a>", maxXMPDepth) + strings.Repeat("</a>", maxXMPDepth) + xmpEnd,
		start + strings.Repeat(" ", maxXMPBytes) + xmpEnd,
	} {
		d := docWithMetadata(t, Dict{"Title": String("fallback")}, packet)
		if m := d.Metadata(); m.Title != "fallback" || m.PDFUAPart != 0 {
			t.Errorf("unexpected metadata from unreadable XMP %+v", m)
		}
	}
}
