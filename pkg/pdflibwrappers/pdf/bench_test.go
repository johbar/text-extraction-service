package pdf

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// ─── Synthetic content-stream generators ──────────────────────────────────────

// kerningHeavyCS builds a content stream that mimics the pattern observed in
// real-world densely-kerned documents (e.g. the German Bundestag fixture that
// motivated the deviceFontSize fix): a long run of short TJ arrays, each
// interleaving 1-5 character string literals with small kerning adjustment
// numbers, simulating per-glyph-pair optical kerning within ordinary words.
//
// wordsPerLine and lines control the total volume, letting benchmarks scale
// from "one paragraph" to "one dense page".
func kerningHeavyCS(lines, wordsPerLine int) []byte {
	var buf bytes.Buffer
	buf.WriteString("BT\n/F1 1 Tf\n")
	words := []string{"Bundes", "mit", "einem", "Vertragsvolumen", "von", "bis", "zu",
		"Kreditaufnahme", "Ermächtigung", "Haushaltsjahres", "angerechnet", "zusätzliche"}
	kerns := []float64{-13.7, -12.1, -7.7, -2.6, 13, -17.2, -5.1, -19.8, -12, -24.1}

	for l := 0; l < lines; l++ {
		y := 761 - l*12
		buf.WriteString("9.96 0 0 9.96 70.92 ")
		writeFloat(&buf, float64(y))
		buf.WriteString(" Tm\n[")
		for w := 0; w < wordsPerLine; w++ {
			word := words[(l*wordsPerLine+w)%len(words)]
			// Split each word into 1-3 char chunks with kerning between them,
			// exactly like the real-world TJ arrays we've observed.
			for i := 0; i < len(word); i += 2 {
				end := i + 2
				if end > len(word) {
					end = len(word)
				}
				buf.WriteByte('(')
				buf.WriteString(word[i:end])
				buf.WriteByte(')')
				if end < len(word) {
					writeFloat(&buf, kerns[(i)%len(kerns)])
				}
			}
			buf.WriteString("-11.9( )") // word-space chunk between words
		}
		buf.WriteString("] TJ\n")
	}
	buf.WriteString("ET\n")
	return buf.Bytes()
}

func writeFloat(buf *bytes.Buffer, f float64) {
	buf.WriteString(floatToStr(f))
}

// ─── Benchmarks: showString hot path (via full process()) ────────────────────

// BenchmarkProcessKerningHeavyPage simulates one full page of densely-kerned
// text (~40 lines x 12 words), close in shape to a real Bundestag/tracemonkey
// page, and measures the extractor's process() loop end to end. This is the
// benchmark that motivated pooling the showString scratch buffer.
func BenchmarkProcessKerningHeavyPage(b *testing.B) {
	cs := kerningHeavyCS(40, 12)
	pg := buildMinimalPage()
	b.ReportAllocs()
	b.SetBytes(int64(len(cs)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ex := newExtractor(pg, nil, ExtractionOptions{})
		_ = ex.process(cs)
	}
}

// BenchmarkProcessKerningHeavyParagraph is the same shape at smaller scale
// (~5 lines), useful for isolating per-call fixed overhead from per-page
// scaling effects.
func BenchmarkProcessKerningHeavyParagraph(b *testing.B) {
	cs := kerningHeavyCS(5, 12)
	pg := buildMinimalPage()
	b.ReportAllocs()
	b.SetBytes(int64(len(cs)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ex := newExtractor(pg, nil, ExtractionOptions{})
		_ = ex.process(cs)
	}
}

// ─── Benchmarks: full-page extraction API surface ─────────────────────────────

// BenchmarkExtractString measures the existing ExtractString API (returns a
// single materialized string) on a full synthetic page.
func BenchmarkExtractString(b *testing.B) {
	cs := kerningHeavyCS(40, 12)
	pg := buildMinimalPage()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pg.content = cs
		pg.loaded = true
		_, _ = pg.ExtractString()
	}
}

// BenchmarkWriteTextDiscard measures the writer-based API writing to
// io.Discard — the scenario where the caller never needs a materialized
// string at all (e.g. streaming extracted text straight to a file, hash, or
// network connection).
func BenchmarkWriteTextDiscard(b *testing.B) {
	cs := kerningHeavyCS(40, 12)
	pg := buildMinimalPage()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pg.content = cs
		pg.loaded = true
		_, _ = pg.WriteText(io.Discard)
	}
}

// BenchmarkWriteTextToBuffer measures the writer-based API writing into a
// plain bytes.Buffer, representing a caller who wants bytes rather than a
// string (e.g. to hand off to another []byte-oriented pipeline stage without
// forcing pdflib's internal buffer to be copied into an immutable string
// first).
func BenchmarkWriteTextToBuffer(b *testing.B) {
	cs := kerningHeavyCS(40, 12)
	pg := buildMinimalPage()
	var out bytes.Buffer
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pg.content = cs
		pg.loaded = true
		out.Reset()
		_, _ = pg.WriteText(&out)
	}
}

// BenchmarkSequentialPagesRealPath exercises the realistic multi-page
// workflow — Page struct → ensureContent() → ExtractString() → Close() —
// through the actual code path, unlike the benchmarks above which bypass
// ensureContent() entirely by setting pg.content directly. This is the one
// that demonstrates the content-buffer pooling benefit: each iteration
// simulates moving to the "next page" of a document, and Close() returns
// the buffer to doc.pools.contentBuf for the next iteration's ensureContent()
// to reuse, instead of every page regrowing pg.content from nil.
func BenchmarkSequentialPagesRealPath(b *testing.B) {
	doc := &Document{
		pools:    newPools(),
		objCache: make(map[int]Object),
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
	}
	cs := kerningHeavyCS(40, 12)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pg := &Page{
			doc:       doc,
			dict:      Dict{Name("Contents"): &Stream{D: Dict{}, Raw: cs}},
			fonts:     map[Name]*Font{Name("F1"): fallbackFont()},
			Resources: Dict{},
		}
		_, _ = pg.ExtractString()
		pg.Close()
	}
}

// ─── Correctness: WriteText must match ExtractString byte-for-byte ───────────

// TestWriteTextMatchesExtractString guards against the optimization changing
// output, not just its allocation profile.
func TestWriteTextMatchesExtractString(t *testing.T) {
	cs := kerningHeavyCS(10, 8)
	pg1 := buildMinimalPage()
	pg1.content = cs
	pg1.loaded = true
	want, err := pg1.ExtractString()
	if err != nil {
		t.Fatal(err)
	}

	pg2 := buildMinimalPage()
	pg2.content = cs
	pg2.loaded = true
	var buf bytes.Buffer
	n, err := pg2.WriteText(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if int(n) != buf.Len() {
		t.Errorf("returned byte count %d does not match buffer length %d", n, buf.Len())
	}
	if buf.String() != want {
		t.Errorf("WriteText output differs from ExtractString output:\nExtractString: %q\nWriteText:     %q",
			want, buf.String())
	}
}

// TestWriteTextEmptyPage confirms WriteText handles a page with no
// extractable text (zero spans) cleanly — zero bytes written, no error.
func TestWriteTextEmptyPage(t *testing.T) {
	pg := buildMinimalPage()
	pg.content = []byte("q Q\n") // valid but textless content stream
	pg.loaded = true
	var buf bytes.Buffer
	n, err := pg.WriteText(&buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 0 || buf.Len() != 0 {
		t.Errorf("expected 0 bytes written for textless page, got n=%d buf.Len()=%d", n, buf.Len())
	}
}

// TestWriteTextPropagatesWriterError confirms a failing io.Writer's error is
// surfaced rather than swallowed.
func TestWriteTextPropagatesWriterError(t *testing.T) {
	pg := buildMinimalPage()
	pg.content = kerningHeavyCS(2, 3)
	pg.loaded = true
	_, err := pg.WriteText(failingWriter{})
	if err == nil {
		t.Error("expected an error from a failing writer, got nil")
	}
}

type failingWriter struct{}

func (failingWriter) Write(p []byte) (int, error) {
	return 0, io.ErrClosedPipe
}

// TestWriteTextRespectsExtractionOptions confirms artifact-inclusion options
// are honored identically to ExtractString.
func TestWriteTextRespectsExtractionOptions(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		Name("Artifact"), Dict{Name("Type"): Name("Pagination")}, "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("Header"), "Tj",
		"ET",
		"EMC",
	)
	pg.content = cs
	pg.loaded = true

	var bufDefault bytes.Buffer
	if _, err := pg.WriteText(&bufDefault); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bufDefault.String(), "Header") {
		t.Error("expected artifact suppressed by default")
	}

	pg.loaded = false // force re-extraction with different options
	pg.content = cs
	pg.loaded = true
	var bufIncluded bytes.Buffer
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{ArtifactTypePagination}}
	if _, err := pg.WriteText(&bufIncluded, opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bufIncluded.String(), "Header") {
		t.Error("expected artifact included when requested via ExtractionOptions")
	}
}
