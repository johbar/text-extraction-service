package pdf

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// buildMinimalPDF constructs a small, valid, single-page PDF entirely in
// memory, computing exact xref byte offsets programmatically rather than
// hand-calculating them (fragile and easy to get subtly wrong). Used to
// exercise OpenBytes' full bootstrap path — findStartXRef, xref table
// parsing, page tree construction, and text extraction — rather than the
// struct-construction shortcuts most other tests in this package use.
func buildMinimalPDF(t *testing.T, text string) []byte {
	t.Helper()

	content := fmt.Sprintf("BT /F1 12 Tf 20 100 Td (%s) Tj ET", text)
	return buildPDFWithXMP(t, content, "")
}

func buildPDFWithXMP(t *testing.T, content, xmp string) []byte {
	t.Helper()
	var buf strings.Builder
	offsets := make([]int, 0, 6)

	writeObj := func(n int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", n, body)
	}

	buf.WriteString("%PDF-1.4\n")

	metadata := ""
	if xmp != "" {
		metadata = "/Metadata 6 0 R "
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R "+metadata+">>")
	writeObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] "+
		"/Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>")
	writeObj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")

	writeObj(5, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content))
	if xmp != "" {
		writeObj(6, fmt.Sprintf("<< /Type /Metadata /Subtype /XML /Length %d >>\nstream\n%s\nendstream", len(xmp), xmp))
	}

	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(offsets)+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n",
		len(offsets)+1, xrefOffset)

	return []byte(buf.String())
}

// ─── OpenBytes: happy path ─────────────────────────────────────────────────────

func TestOpenBytesBasic(t *testing.T) {
	data := buildMinimalPDF(t, "Hello World")
	doc, err := OpenBytes(data)
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer doc.close()

	if doc.PageCount() != 1 {
		t.Fatalf("PageCount = %d, want 1", doc.PageCount())
	}
	page, err := doc.Page(0)
	if err != nil {
		t.Fatalf("Page(0): %v", err)
	}
	defer page.Close()

	got, err := page.ExtractString()
	if err != nil {
		t.Fatalf("ExtractString: %v", err)
	}
	if got != "Hello World" {
		t.Errorf("ExtractString = %q, want %q", got, "Hello World")
	}
}

func TestOpenBytesUsesSliceDirectly(t *testing.T) {
	// OpenBytes must use the provided slice directly (zero-copy), not a
	// defensive copy — verified by confirming a page's extracted content
	// still matches after the ORIGINAL data slice's backing array is the
	// one being read from (implicitly exercised by every OpenBytes test,
	// but this test's real purpose is documentation: see OpenBytes' doc
	// comment on why callers must treat data as read-only after passing it
	// in).
	data := buildMinimalPDF(t, "Zero Copy")
	doc, err := OpenBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	defer doc.close()

	page, err := doc.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	defer page.Close()

	got, err := page.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	if got != "Zero Copy" {
		t.Errorf("got %q, want %q", got, "Zero Copy")
	}
}

func TestOpenBytesMetadata(t *testing.T) {
	// Confirm downstream features (already covered against Open elsewhere)
	// work identically against an OpenBytes-sourced Document — e.g. that
	// Catalog()/trailer parsing isn't accidentally coupled to the mmap path.
	data := buildMinimalPDF(t, "Meta")
	doc, err := OpenBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	defer doc.close()

	cat, err := doc.Catalog()
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if asName(cat[Name("Type")]) != "Catalog" {
		t.Errorf("Catalog /Type = %v, want Catalog", cat[Name("Type")])
	}
}

// ─── OpenBytes: error handling ────────────────────────────────────────────────

func TestOpenBytesTooSmall(t *testing.T) {
	_, err := OpenBytes([]byte("short"))
	if err == nil {
		t.Error("expected an error for data shorter than 8 bytes")
	}
}

func TestOpenBytesEmpty(t *testing.T) {
	_, err := OpenBytes(nil)
	if err == nil {
		t.Error("expected an error for nil/empty data")
	}
}

func TestOpenBytesGarbage(t *testing.T) {
	// Not a PDF at all, but long enough to pass the size check — must
	// return an error, not panic, matching Open's tolerance philosophy for
	// malformed input.
	_, err := OpenBytes([]byte("this is not a pdf file at all, just text"))
	if err == nil {
		t.Error("expected an error for non-PDF data")
	}
}

// ─── OpenBytes: Close() semantics ────────────────────────────────────────────

// TestOpenBytesCloseDoesNotMunmap is the critical safety test: Close() on an
// OpenBytes-sourced Document must not call syscall.Munmap on the caller's
// slice — doing so would be undefined behavior (the slice was never mapped
// via mmap in the first place). Verified indirectly: if Close() incorrectly
// tried to munmap a non-mmap'd address, this would typically panic or
// return a syscall error on most platforms; a clean, error-free Close(),
// combined with the data slice remaining perfectly readable afterward
// (confirming no memory corruption occurred), is the observable proxy for
// "Close() correctly took the OpenBytes path, not the Open/mmap path."
func TestOpenBytesCloseDoesNotMunmap(t *testing.T) {
	data := buildMinimalPDF(t, "Close Safety")
	original := append([]byte(nil), data...) // independent copy to compare against

	doc, err := OpenBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.close(); err != nil {
		t.Errorf("Close returned an error: %v", err)
	}

	// The original slice must be untouched — if Close() had incorrectly
	// attempted to unmap or otherwise release this memory at the OS level,
	// reading it afterward would be undefined behavior (best case: garbage
	// bytes; worst case: a crash). A clean, matching read confirms Close()
	// correctly recognized this as a non-mmap'd Document.
	if string(data) != string(original) {
		t.Error("data slice was modified by Close() — OpenBytes Document should never touch caller-owned memory")
	}
}

func TestOpenBytesDoubleCloseIsSafe(t *testing.T) {
	data := buildMinimalPDF(t, "Double Close")
	doc, err := OpenBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := doc.close(); err != nil {
		t.Errorf("second Close returned an error: %v", err)
	}
}

// ─── OpenBytes: multiple documents, pool interaction ─────────────────────────

// TestOpenBytesMultipleDocumentsIsolated confirms two OpenBytes-sourced
// Documents (sharing the same package-level pools) don't leak content into
// each other — the same property already verified for Open-sourced
// Documents in docpool_test.go, re-checked here since OpenBytes takes a
// different bootstrap path (no file, no mmap) that could in principle have
// diverged in how it seeds pooled maps.
func TestOpenBytesMultipleDocumentsIsolated(t *testing.T) {
	dataA := buildMinimalPDF(t, "Document A content")
	dataB := buildMinimalPDF(t, "Document B content")

	docA, err := OpenBytes(dataA)
	if err != nil {
		t.Fatal(err)
	}
	pageA, err := docA.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	gotA, err := pageA.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	if gotA != "Document A content" {
		t.Fatalf("docA text = %q", gotA)
	}
	pageA.Close()
	docA.close()

	docB, err := OpenBytes(dataB)
	if err != nil {
		t.Fatal(err)
	}
	defer docB.close()
	pageB, err := docB.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	defer pageB.Close()
	gotB, err := pageB.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	if gotB != "Document B content" {
		t.Errorf("docB text = %q, want %q (pool reuse should not leak docA's content)", gotB, "Document B content")
	}
}

// TestOpenAndOpenBytesProduceEquivalentResults cross-checks that OpenBytes
// and Open (via a temp file) agree on the same underlying bytes, so the
// shared bootstrap() path is confirmed to behave identically regardless of
// how the data arrived.
func TestOpenAndOpenBytesProduceEquivalentResults(t *testing.T) {
	data := buildMinimalPDF(t, "Consistency Check")

	tmpFile := t.TempDir() + "/test.pdf"
	if err := os.WriteFile(tmpFile, data, 0644); err != nil {
		t.Fatal(err)
	}

	docFile, err := Open(tmpFile)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer docFile.close()

	docBytes, err := OpenBytes(data)
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	defer docBytes.close()

	if docFile.PageCount() != docBytes.PageCount() {
		t.Fatalf("page count mismatch: Open=%d OpenBytes=%d", docFile.PageCount(), docBytes.PageCount())
	}

	pgFile, err := docFile.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	defer pgFile.Close()
	pgBytes, err := docBytes.Page(0)
	if err != nil {
		t.Fatal(err)
	}
	defer pgBytes.Close()

	textFile, err := pgFile.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	textBytes, err := pgBytes.ExtractString()
	if err != nil {
		t.Fatal(err)
	}
	if textFile != textBytes {
		t.Errorf("Open extracted %q, OpenBytes extracted %q — should match", textFile, textBytes)
	}
}
