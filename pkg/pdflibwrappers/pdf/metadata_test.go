package pdf

import (
	"testing"
	"time"
)

// ─── parsePDFDate ─────────────────────────────────────────────────────────────

func TestParsePDFDateFull(t *testing.T) {
	got, ok := parsePDFDate("D:20231004153000+02'00'")
	if !ok {
		t.Fatal("expected ok=true")
	}
	want := time.Date(2023, 10, 4, 15, 30, 0, 0, time.FixedZone("", 2*3600))
	if !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParsePDFDateNegativeOffset(t *testing.T) {
	got, ok := parsePDFDate("D:20200101000000-05'30'")
	if !ok {
		t.Fatal("expected ok=true")
	}
	_, offset := got.Zone()
	wantOffset := -(5*3600 + 30*60)
	if offset != wantOffset {
		t.Errorf("offset = %d, want %d", offset, wantOffset)
	}
}

func TestParsePDFDateUTCZulu(t *testing.T) {
	got, ok := parsePDFDate("D:20230601120000Z")
	if !ok {
		t.Fatal("expected ok=true")
	}
	if got.Location() != time.UTC {
		t.Errorf("expected UTC, got %v", got.Location())
	}
	if got.Hour() != 12 {
		t.Errorf("hour = %d, want 12", got.Hour())
	}
}

func TestParsePDFDateNoTimezone(t *testing.T) {
	// Spec: relationship to UT "unknown" if omitted; we default to UTC.
	got, ok := parsePDFDate("D:20230601120000")
	if !ok {
		t.Fatal("expected ok=true")
	}
	if got.Location() != time.UTC {
		t.Errorf("expected UTC fallback, got %v", got.Location())
	}
}

func TestParsePDFDateDateOnly(t *testing.T) {
	got, ok := parsePDFDate("D:20230601")
	if !ok {
		t.Fatal("expected ok=true")
	}
	want := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParsePDFDateYearOnly(t *testing.T) {
	got, ok := parsePDFDate("D:2023")
	if !ok {
		t.Fatal("expected ok=true")
	}
	want := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParsePDFDateMissingPrefix(t *testing.T) {
	// Some non-conformant writers omit the "D:" prefix entirely.
	got, ok := parsePDFDate("20230601120000")
	if !ok {
		t.Fatal("expected ok=true even without D: prefix")
	}
	if got.Year() != 2023 || got.Month() != 6 {
		t.Errorf("got %v", got)
	}
}

func TestParsePDFDateMissingTrailingQuote(t *testing.T) {
	// Missing the closing apostrophe after timezone minutes — common in
	// real-world files. Should still parse the offset correctly.
	got, ok := parsePDFDate("D:20230601120000+02'00")
	if !ok {
		t.Fatal("expected ok=true")
	}
	_, offset := got.Zone()
	if offset != 2*3600 {
		t.Errorf("offset = %d, want %d", offset, 2*3600)
	}
}

func TestParsePDFDateOffsetHourOnly(t *testing.T) {
	// Offset with hours but no minutes component at all.
	got, ok := parsePDFDate("D:20230601120000+02")
	if !ok {
		t.Fatal("expected ok=true")
	}
	_, offset := got.Zone()
	if offset != 2*3600 {
		t.Errorf("offset = %d, want %d", offset, 2*3600)
	}
}

func TestParsePDFDateEmpty(t *testing.T) {
	_, ok := parsePDFDate("")
	if ok {
		t.Error("expected ok=false for empty string")
	}
}

func TestParsePDFDateGarbage(t *testing.T) {
	_, ok := parsePDFDate("not a date")
	if ok {
		t.Error("expected ok=false for non-date garbage")
	}
}

func TestParsePDFDateTooShort(t *testing.T) {
	_, ok := parsePDFDate("D:20")
	if ok {
		t.Error("expected ok=false for a truncated year")
	}
}

func TestParsePDFDateInvalidMonth(t *testing.T) {
	_, ok := parsePDFDate("D:20231301000000") // month 13
	if ok {
		t.Error("expected ok=false for out-of-range month")
	}
}

func TestParsePDFDateInvalidHour(t *testing.T) {
	_, ok := parsePDFDate("D:20230601250000") // hour 25
	if ok {
		t.Error("expected ok=false for out-of-range hour")
	}
}

// ─── Document.Metadata ────────────────────────────────────────────────────────

// buildDocWithInfo constructs a minimal Document whose trailer /Info points
// at the given dict (stored directly in objCache so no parsing is needed).
func buildDocWithInfo(info Dict) *Document {
	d := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
		trailer:  Dict{Name("Info"): Ref{Num: 1, Gen: 0}},
	}
	d.objCache[1] = info
	return d
}

func TestMetadataPDFVersion(t *testing.T) {
	for _, tc := range []struct {
		header, want string
	}{
		{"%PDF-1.4\n", "1.4"},
		{"%PDF-1.7\r", "1.7"},
		{"%PDF-2.0\n", "2.0"},
		{"%PDF-1.70", ""},
		{"%PDF-bad\n", ""},
		{"%XXX-1.4\n", ""},
	} {
		t.Run(tc.header[:8], func(t *testing.T) {
			data := buildMinimalPDF(t, "Body")
			copy(data, tc.header)
			d, err := OpenBytes(data)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if got := d.Metadata().PDFVersion; got != tc.want {
				t.Errorf("PDFVersion = %q, want %q", got, tc.want)
			}
			got, ok := d.MetadataMap()["x-document-version"]
			if tc.want == "" {
				if ok {
					t.Errorf("unexpected version header %q", got)
				}
			} else if got != "PDF-"+tc.want {
				t.Errorf("version header = %q, want PDF-%s", got, tc.want)
			}
		})
	}
}

func TestMetadataAllStandardFields(t *testing.T) {
	d := buildDocWithInfo(Dict{
		Name("Title"):        String("Annual Report"),
		Name("Author"):       String("Jane Doe"),
		Name("Subject"):      String("Finance"),
		Name("Keywords"):     String("budget, forecast"),
		Name("Creator"):      String("Microsoft Word"),
		Name("Producer"):     String("Acrobat Distiller"),
		Name("CreationDate"): String("D:20230601120000+02'00'"),
		Name("ModDate"):      String("D:20230615093000Z"),
	})
	m := d.Metadata()

	if m.Title != "Annual Report" {
		t.Errorf("Title = %q", m.Title)
	}
	if m.Author != "Jane Doe" {
		t.Errorf("Author = %q", m.Author)
	}
	if m.Subject != "Finance" {
		t.Errorf("Subject = %q", m.Subject)
	}
	if m.Keywords != "budget, forecast" {
		t.Errorf("Keywords = %q", m.Keywords)
	}
	if m.Creator != "Microsoft Word" {
		t.Errorf("Creator = %q", m.Creator)
	}
	if m.Producer != "Acrobat Distiller" {
		t.Errorf("Producer = %q", m.Producer)
	}
	if m.CreationDate.IsZero() {
		t.Error("CreationDate should be parsed, not zero")
	}
	if m.ModDate.IsZero() {
		t.Error("ModDate should be parsed, not zero")
	}
	if m.RawCreationDate != "D:20230601120000+02'00'" {
		t.Errorf("RawCreationDate = %q", m.RawCreationDate)
	}
}

func TestMetadataNoInfoDict(t *testing.T) {
	d := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
		trailer:  Dict{}, // no /Info entry at all
	}
	m := d.Metadata()
	if m.Title != "" || m.Author != "" {
		t.Errorf("expected zero Metadata, got %+v", m)
	}
	if !m.CreationDate.IsZero() {
		t.Error("expected zero CreationDate")
	}
	if m.Custom != nil {
		t.Errorf("expected nil Custom, got %v", m.Custom)
	}
}

func TestMetadataPartialFields(t *testing.T) {
	d := buildDocWithInfo(Dict{
		Name("Title"): String("Only A Title"),
	})
	m := d.Metadata()
	if m.Title != "Only A Title" {
		t.Errorf("Title = %q", m.Title)
	}
	if m.Author != "" {
		t.Errorf("expected empty Author, got %q", m.Author)
	}
}

func TestMetadataMalformedDateDoesNotError(t *testing.T) {
	d := buildDocWithInfo(Dict{
		Name("CreationDate"): String("not-a-real-date"),
	})
	m := d.Metadata()
	if !m.CreationDate.IsZero() {
		t.Error("expected zero CreationDate for unparseable input")
	}
	if m.RawCreationDate != "not-a-real-date" {
		t.Errorf("RawCreationDate should preserve the original string, got %q", m.RawCreationDate)
	}
}

func TestMetadataCustomKeys(t *testing.T) {
	d := buildDocWithInfo(Dict{
		Name("Title"):           String("Doc"),
		Name("SourceModified"):  String("D:20230101000000"),
		Name("CustomCompanyID"): Name("ACME-123"),
	})
	m := d.Metadata()
	if m.Custom == nil {
		t.Fatal("expected non-nil Custom")
	}
	if m.Custom["SourceModified"] != "D:20230101000000" {
		t.Errorf("Custom[SourceModified] = %q", m.Custom["SourceModified"])
	}
	if m.Custom["CustomCompanyID"] != "ACME-123" {
		t.Errorf("Custom[CustomCompanyID] = %q", m.Custom["CustomCompanyID"])
	}
	// Standard keys must never leak into Custom.
	if _, ok := m.Custom["Title"]; ok {
		t.Error("Title should not appear in Custom")
	}
}

func TestMetadataTrappedExcluded(t *testing.T) {
	d := buildDocWithInfo(Dict{
		Name("Title"):   String("Doc"),
		Name("Trapped"): Name("True"),
	})
	m := d.Metadata()
	if m.Custom != nil {
		if _, ok := m.Custom["Trapped"]; ok {
			t.Error("Trapped should not appear in Custom (deliberately excluded)")
		}
	}
}

func TestMetadataCustomSkipsNonStringValues(t *testing.T) {
	d := buildDocWithInfo(Dict{
		Name("Title"):     String("Doc"),
		Name("SomeCount"): Integer(42), // non-string-like; should be skipped
	})
	m := d.Metadata()
	if m.Custom != nil {
		if _, ok := m.Custom["SomeCount"]; ok {
			t.Error("non-string-like values should not appear in Custom")
		}
	}
}

func TestMetadataUTF16Title(t *testing.T) {
	// "Café" encoded as UTF-16BE with BOM.
	b := []byte{0xFE, 0xFF, 0x00, 'C', 0x00, 'a', 0x00, 'f', 0x00, 0xE9}
	d := buildDocWithInfo(Dict{
		Name("Title"): String(b),
	})
	m := d.Metadata()
	if m.Title != "Café" {
		t.Errorf("Title = %q, want %q", m.Title, "Café")
	}
}

func TestMetadataIndirectReference(t *testing.T) {
	// Info dictionary values that are themselves indirect references should
	// be resolved transparently.
	d := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
		trailer:  Dict{Name("Info"): Ref{Num: 1, Gen: 0}},
	}
	d.objCache[1] = Dict{Name("Title"): Ref{Num: 2, Gen: 0}}
	d.objCache[2] = String("Indirect Title")

	m := d.Metadata()
	if m.Title != "Indirect Title" {
		t.Errorf("Title = %q, want %q (indirect ref should resolve)", m.Title, "Indirect Title")
	}
}
