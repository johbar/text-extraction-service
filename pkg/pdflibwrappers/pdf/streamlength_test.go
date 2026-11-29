package pdf

import "testing"

// ─── Stream /Length validation and recovery ──────────────────────────────────

func TestStreamLengthCorrect(t *testing.T) {
	src := []byte("<< /Length 10 >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := obj.(*Stream)
	if !ok {
		t.Fatalf("expected *Stream, got %T", obj)
	}
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthTooShort(t *testing.T) {
	// Declared length (5) is shorter than the actual content (10 bytes) —
	// the classic "stale Length after an incremental edit" case.
	src := []byte("<< /Length 5 >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q (should recover full content)", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthTooLong(t *testing.T) {
	// Declared length (20) overruns into what would be the next object's
	// bytes if taken at face value, but is still within the file overall.
	src := []byte("<< /Length 20 >>\nstream\nHelloWorld\nendstream\n5 0 obj\n<< >>\nendobj")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q (should not overrun into next object)", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthOutOfBounds(t *testing.T) {
	// Declared length extends past the end of the file entirely.
	src := []byte("<< /Length 999999 >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthMissing(t *testing.T) {
	// No /Length key at all.
	src := []byte("<< >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthZeroButContentPresent(t *testing.T) {
	// /Length explicitly 0, but the stream actually has content — should be
	// detected as wrong (0 bytes at pos would not immediately be "endstream")
	// and recovered via the fallback scan.
	src := []byte("<< /Length 0 >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthGenuinelyEmpty(t *testing.T) {
	// A genuinely empty stream: /Length 0 is correct, no recovery needed.
	src := []byte("<< /Length 0 >>\nstream\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if len(st.Raw) != 0 {
		t.Errorf("Raw = %q, want empty", st.Raw)
	}
}

func TestStreamLengthIndirectReferenceCorrect(t *testing.T) {
	// /Length as an indirect reference to a correct value, resolved via the
	// Document's object table.
	doc := &Document{
		pools:    newPools(),
		objCache: map[int]Object{2: Integer(10)},
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
	}
	src := []byte("<< /Length 2 0 R >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, doc)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthIndirectReferenceWrong(t *testing.T) {
	// /Length as an indirect reference that resolves to a wrong value —
	// must still be caught and recovered, same as a wrong direct value.
	doc := &Document{
		pools:    newPools(),
		objCache: map[int]Object{2: Integer(3)}, // wrong: actual content is 10 bytes
		stmCache: make(map[int]*objStream),
		xref:     xrefTable{entries: make(map[int]*xrefEntry)},
	}
	src := []byte("<< /Length 2 0 R >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, doc)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q (wrong indirect Length should still be recovered)", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthNegative(t *testing.T) {
	// A malformed/negative Length should not panic or produce a negative-size slice.
	src := []byte("<< /Length -5 >>\nstream\nHelloWorld\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthCRLFFraming(t *testing.T) {
	// CRLF before "endstream" instead of a bare LF — the trailing EOL marker
	// must be stripped from the recovered content in both the correct-length
	// and recovery paths.
	src := []byte("<< /Length 10 >>\r\nstream\r\nHelloWorld\r\nendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

func TestStreamLengthNoEOLBeforeEndstream(t *testing.T) {
	// Non-conformant: no end-of-line marker at all between the data and
	// "endstream" (spec requires one, but real files sometimes omit it).
	// With a wrong Length, recovery must still find the real boundary.
	src := []byte("<< /Length 3 >>\nstream\nHelloWorldendstream")
	p := NewParser(src, 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st := obj.(*Stream)
	if string(st.Raw) != "HelloWorld" {
		t.Errorf("Raw = %q, want %q", st.Raw, "HelloWorld")
	}
}

// ─── verifyEndstreamAt ────────────────────────────────────────────────────────

func TestVerifyEndstreamAtExact(t *testing.T) {
	src := []byte("XXXendstream")
	if !verifyEndstreamAt(src, 3) {
		t.Error("expected true when endstream starts exactly at pos")
	}
}

func TestVerifyEndstreamAtWithWhitespace(t *testing.T) {
	src := []byte("XXX\r\nendstream")
	if !verifyEndstreamAt(src, 3) {
		t.Error("expected true when endstream follows a small amount of whitespace")
	}
}

func TestVerifyEndstreamAtTooMuchWhitespace(t *testing.T) {
	// More whitespace than the tolerance allows — should not match, so that
	// a wildly wrong length doesn't get rubber-stamped just because there
	// happens to be a long run of whitespace before the next occurrence.
	src := []byte("XXX          endstream") // 10 spaces, cap is 4
	if verifyEndstreamAt(src, 3) {
		t.Error("expected false when whitespace exceeds the tolerance")
	}
}

func TestVerifyEndstreamAtMismatch(t *testing.T) {
	src := []byte("XXXsomethingelse")
	if verifyEndstreamAt(src, 3) {
		t.Error("expected false when endstream does not follow")
	}
}

func TestVerifyEndstreamAtOutOfRange(t *testing.T) {
	src := []byte("XXX")
	if verifyEndstreamAt(src, 100) {
		t.Error("expected false for an out-of-range position")
	}
	if verifyEndstreamAt(src, -1) {
		t.Error("expected false for a negative position")
	}
}

// ─── findEndStream ────────────────────────────────────────────────────────────

func TestFindEndStreamBasic(t *testing.T) {
	p := &Parser{}
	src := []byte("HelloWorld\nendstream")
	got := p.findEndStream(src, 0)
	want := 10 // position right after "HelloWorld", before the \n
	if got != want {
		t.Errorf("got %d, want %d", got, want)
	}
}

func TestFindEndStreamCRLF(t *testing.T) {
	p := &Parser{}
	src := []byte("HelloWorld\r\nendstream")
	got := p.findEndStream(src, 0)
	want := 10
	if got != want {
		t.Errorf("got %d, want %d", got, want)
	}
}

func TestFindEndStreamNotFound(t *testing.T) {
	p := &Parser{}
	src := []byte("this text has no such marker at all")
	got := p.findEndStream(src, 0)
	if got != len(src) {
		t.Errorf("got %d, want %d (len(src))", got, len(src))
	}
}

func TestFindEndStreamFromMidway(t *testing.T) {
	p := &Parser{}
	src := []byte("endstream is a fake one\nrealcontent\nendstream")
	// Searching from 0 should find the FIRST occurrence, even though it's
	// a coincidental match rather than the real keyword — this is the known,
	// accepted limitation of scan-based recovery (see doc comment).
	got := p.findEndStream(src, 0)
	if got != 0 {
		t.Errorf("got %d, want 0 (first occurrence, by design)", got)
	}
	// Searching from a later offset skips the false match. The real
	// "endstream" is preceded by a newline, which findEndStream correctly
	// strips as framing (not stream content), so the expected position is
	// one less than the raw byte offset of the "endstream" keyword itself.
	got2 := p.findEndStream(src, 25)
	want2 := len(src) - len("endstream") - 1
	if got2 != want2 {
		t.Errorf("got %d, want %d", got2, want2)
	}
}
