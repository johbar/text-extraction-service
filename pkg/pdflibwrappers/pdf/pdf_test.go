package pdf

import (
	"strings"
	"testing"
)

// ─── Lexer ───────────────────────────────────────────────────────────────────

func TestLexerBasic(t *testing.T) {
	cases := []struct {
		input string
		kind  TokenKind
	}{
		{"42", TokInteger},
		{"-7", TokInteger},
		{"3.14", TokReal},
		{"true", TokBool},
		{"false", TokBool},
		{"null", TokNull},
		{"/Name", TokName},
		{"(hello)", TokString},
		{"<48656C6C6F>", TokString},
		{"<<", TokDictOpen},
		{">>", TokDictClose},
		{"[", TokArrayOpen},
		{"]", TokArrayClose},
	}
	for _, c := range cases {
		l := NewLexer([]byte(c.input), 0)
		tok := l.Next()
		if tok.Kind != c.kind {
			t.Errorf("input %q: got kind %d, want %d", c.input, tok.Kind, c.kind)
		}
	}
}

func TestLexerName(t *testing.T) {
	l := NewLexer([]byte("/Hello#20World"), 0)
	tok := l.Next()
	if tok.Kind != TokName {
		t.Fatalf("expected TokName, got %d", tok.Kind)
	}
	if string(tok.Bytes) != "Hello World" {
		t.Errorf("got %q, want %q", tok.Bytes, "Hello World")
	}
}

func TestLexerLiteralString(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"(hello)", "hello"},
		{"(hel\\nlo)", "hel\nlo"},
		{"(a(b)c)", "a(b)c"},
		{"(a\\051b)", "a)b"},
		{"(a\\\nb)", "ab"}, // line continuation
	}
	for _, c := range cases {
		l := NewLexer([]byte(c.input), 0)
		tok := l.Next()
		if tok.Kind != TokString {
			t.Errorf("input %q: expected TokString", c.input)
			continue
		}
		if string(tok.Bytes) != c.want {
			t.Errorf("input %q: got %q, want %q", c.input, tok.Bytes, c.want)
		}
	}
}

func TestLexerHexString(t *testing.T) {
	l := NewLexer([]byte("<48656C6C6F>"), 0)
	tok := l.Next()
	if tok.Kind != TokString {
		t.Fatalf("expected TokString")
	}
	if string(tok.Bytes) != "Hello" {
		t.Errorf("got %q, want %q", tok.Bytes, "Hello")
	}
}

func TestLexerComment(t *testing.T) {
	l := NewLexer([]byte("% a comment\n42"), 0)
	tok := l.Next()
	if tok.Kind != TokInteger || tok.Integer != 42 {
		t.Errorf("expected integer 42, got kind=%d val=%d", tok.Kind, tok.Integer)
	}
}

// ─── Parser ──────────────────────────────────────────────────────────────────

func TestParserIndirectRef(t *testing.T) {
	p := NewParser([]byte("1 0 R"), 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	ref, ok := obj.(Ref)
	if !ok {
		t.Fatalf("expected Ref, got %T", obj)
	}
	if ref.Num != 1 || ref.Gen != 0 {
		t.Errorf("got %+v, want {1 0}", ref)
	}
}

func TestParserIntegerLookahead(t *testing.T) {
	// Each leading integer forces the parser to push two tokens back.
	// The last pair must still be recognized as an indirect reference.
	p := NewParser([]byte("10 20 30 4 R /Next"), 0, nil)
	for i, want := range []Object{Integer(10), Integer(20), Ref{Num: 30, Gen: 4}, Name("Next")} {
		got, err := p.ParseObject(false)
		if err != nil || got != want {
			t.Fatalf("object %d: got %v, %v, want %v", i, got, err, want)
		}
	}
}

func TestParserDict(t *testing.T) {
	src := "<< /Type /Page /MediaBox [ 0 0 612 792 ] >>"
	p := NewParser([]byte(src), 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := obj.(Dict)
	if !ok {
		t.Fatalf("expected Dict, got %T", obj)
	}
	if asName(d[Name("Type")]) != "Page" {
		t.Errorf("wrong /Type: %v", d[Name("Type")])
	}
	mb, ok := d[Name("MediaBox")].(Array)
	if !ok || len(mb) != 4 {
		t.Errorf("wrong /MediaBox: %v", d[Name("MediaBox")])
	}
}

func TestParserStream(t *testing.T) {
	src := "<< /Length 5 >>\nstream\nhello\nendstream"
	p := NewParser([]byte(src), 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := obj.(*Stream)
	if !ok {
		t.Fatalf("expected *Stream, got %T", obj)
	}
	if string(st.Raw) != "hello" {
		t.Errorf("raw = %q, want %q", st.Raw, "hello")
	}
}

func TestParserArray(t *testing.T) {
	p := NewParser([]byte("[ 1 2.5 /Foo (bar) true null ]"), 0, nil)
	obj, err := p.ParseObject(false)
	if err != nil {
		t.Fatal(err)
	}
	arr, ok := obj.(Array)
	if !ok {
		t.Fatalf("expected Array, got %T", obj)
	}
	if len(arr) != 6 {
		t.Errorf("len=%d, want 6", len(arr))
	}
}

// ─── Stream filters ──────────────────────────────────────────────────────────

func TestAsciiHexDecode(t *testing.T) {
	data, err := asciiHexDecode([]byte("48 65 6C 6C 6F>"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "Hello" {
		t.Errorf("got %q, want %q", data, "Hello")
	}
}

func TestAsciiHexDecodeOddNibble(t *testing.T) {
	// Odd number of hex digits: last nibble padded with 0.
	data, err := asciiHexDecode([]byte("4>"))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 1 || data[0] != 0x40 {
		t.Errorf("got %x, want 0x40", data)
	}
}

func TestRunLengthDecode(t *testing.T) {
	// Literal run of 3 bytes (0x02 → 3 bytes follow) + EOD (0x80).
	data, err := runLengthDecode([]byte{0x02, 'A', 'B', 'C', 0x80})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "ABC" {
		t.Errorf("got %q, want %q", data, "ABC")
	}
}

func TestRunLengthDecodeRepeat(t *testing.T) {
	// Repeat run: 0xFE = 257-254 = 3 repetitions of next byte.
	data, err := runLengthDecode([]byte{0xFE, 'X', 0x80})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "XXX" {
		t.Errorf("got %q, want %q", data, "XXX")
	}
}

func TestAscii85Decode(t *testing.T) {
	// "Man " encoded in ASCII85 is "9jqo^~>"
	out, err := ascii85Decode([]byte("9jqo^~>"))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "Man " {
		t.Errorf("got %q, want %q", out, "Man ")
	}
}

// ─── CMap ────────────────────────────────────────────────────────────────────

func TestCMapBFChar(t *testing.T) {
	src := `begincmap
3 beginbfchar
<20> <0020>
<41> <0041>
<61> <0061>
endbfchar
endcmap`
	cm := parseCMap([]byte(src))
	cases := []struct {
		code uint32
		want rune
	}{
		{0x20, 0x0020},
		{0x41, 0x0041},
		{0x61, 0x0061},
	}
	for _, c := range cases {
		r, ok := cm.lookup(c.code)
		if !ok || r != c.want {
			t.Errorf("code 0x%02X: got %U ok=%v, want %U", c.code, r, ok, c.want)
		}
	}
}

func TestCMapBFRange(t *testing.T) {
	src := `begincmap
1 beginbfrange
<41> <5A> <0041>
endbfrange
endcmap`
	cm := parseCMap([]byte(src))
	for i := 0; i < 26; i++ {
		code := uint32(0x41 + i)
		r, ok := cm.lookup(code)
		if !ok {
			t.Errorf("code 0x%02X: not found", code)
			continue
		}
		want := rune(0x0041 + i)
		if r != want {
			t.Errorf("code 0x%02X: got %U, want %U", code, r, want)
		}
	}
}

func TestCMapBFRangeArray(t *testing.T) {
	src := `begincmap
1 beginbfrange
<00> <02> [<0041> <0042> <0043>]
endbfrange
endcmap`
	cm := parseCMap([]byte(src))
	for i, want := range []rune{'A', 'B', 'C'} {
		r, ok := cm.lookup(uint32(i))
		if !ok || r != want {
			t.Errorf("code %d: got %U ok=%v, want %U", i, r, ok, want)
		}
	}
}

// ─── Encoding tables ─────────────────────────────────────────────────────────

func TestWinAnsiEncoding(t *testing.T) {
	// Spot-check a few entries.
	if winAnsiEncoding[0x41] != 'A' {
		t.Errorf("winAnsi[0x41] = %U, want U+0041", winAnsiEncoding[0x41])
	}
	if winAnsiEncoding[0x80] != 0x20AC {
		t.Errorf("winAnsi[0x80] = %U, want U+20AC (€)", winAnsiEncoding[0x80])
	}
}

func TestStandardEncoding(t *testing.T) {
	if standardEncoding[0x60] != 0x2018 {
		t.Errorf("stdEnc[0x60] = %U, want U+2018 (\u2018)", standardEncoding[0x60])
	}
}

// ─── Glyph name resolution ───────────────────────────────────────────────────

func TestGlyphNameToRune(t *testing.T) {
	cases := []struct {
		name string
		want rune
	}{
		{"A", 'A'},
		{"space", 0x0020},
		{"endash", 0x2013},
		{"fi", 0xFB01},
		{"uni0041", 'A'},
		{"u0042", 'B'},
	}
	for _, c := range cases {
		got := glyphNameToRune(c.name)
		if got != c.want {
			t.Errorf("glyphNameToRune(%q) = %U, want %U", c.name, got, c.want)
		}
	}
}

// ─── Number helpers ──────────────────────────────────────────────────────────

func TestParseIntBytes(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"0", 0}, {"42", 42}, {"-7", -7}, {"+3", 3}, {"1234567890", 1234567890},
	}
	for _, c := range cases {
		got := parseIntBytes([]byte(c.in))
		if got != c.want {
			t.Errorf("parseInt(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestParseFloat(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{
		{"3.14", 3.14}, {"-2.5", -2.5}, {"0.0", 0.0}, {"1.", 1.0},
	}
	for _, c := range cases {
		got := parseFloat([]byte(c.in))
		diff := got - c.want
		if diff < -0.0001 || diff > 0.0001 {
			t.Errorf("parseFloat(%q) = %f, want %f", c.in, got, c.want)
		}
	}
}

// ─── XRef helpers ─────────────────────────────────────────────────────────────

func TestFindStartXRef(t *testing.T) {
	src := []byte("%PDF-1.7\n%%EOF\nstartxref\n1234\n%%EOF\n")
	off, err := findStartXRef(src)
	if err != nil {
		t.Fatal(err)
	}
	if off != 1234 {
		t.Errorf("got %d, want 1234", off)
	}
}

func TestReadBE(t *testing.T) {
	cases := []struct {
		b    []byte
		want uint64
	}{
		{[]byte{0x00, 0x01}, 1},
		{[]byte{0x01, 0x00}, 256},
		{[]byte{0x01, 0x02, 0x03}, 0x010203},
	}
	for _, c := range cases {
		got := readBE(c.b)
		if got != c.want {
			t.Errorf("readBE(%v) = %d, want %d", c.b, got, c.want)
		}
	}
}

// ─── Matrix helpers ──────────────────────────────────────────────────────────

func TestMatMulIdentity(t *testing.T) {
	id := identMatrix()
	m := [6]float64{2, 0, 0, 3, 10, 20}
	got := matMul(m, id)
	if got != m {
		t.Errorf("matMul(m, id) != m: %v", got)
	}
}

func TestMatMulTranslation(t *testing.T) {
	t1 := [6]float64{1, 0, 0, 1, 10, 0}
	t2 := [6]float64{1, 0, 0, 1, 0, 20}
	got := matMul(t1, t2)
	want := [6]float64{1, 0, 0, 1, 10, 20}
	if got != want {
		t.Errorf("matMul = %v, want %v", got, want)
	}
}

// ─── Font fallback ────────────────────────────────────────────────────────────

func TestFallbackFont(t *testing.T) {
	f := fallbackFont()
	code, _, n := f.NextCode([]byte{0x41})
	if n != 1 || code != 0x41 {
		t.Errorf("NextCode: got code=%d n=%d", code, n)
	}
	r := f.ToUnicode(0x41)
	if r != 'A' {
		t.Errorf("ToUnicode(0x41) = %U, want U+0041", r)
	}
}

// ─── spansToString ────────────────────────────────────────────────────────────

func TestSpansToString(t *testing.T) {
	spans := []TextSpan{
		{Text: "Hello", X: 72, Y: 720, FontSize: 12},
		{Text: "World", X: 120, Y: 720, FontSize: 12},
		{Text: "Second line", X: 72, Y: 700, FontSize: 12},
	}
	s := spansToString(spans, false)
	if !strings.Contains(s, "Hello") || !strings.Contains(s, "World") {
		t.Errorf("missing content: %q", s)
	}
	if !strings.Contains(s, "\n") {
		t.Errorf("expected newline for second line: %q", s)
	}
}

func TestCMapRuneStrings(t *testing.T) {
	cm := &cmap{
		singles: map[uint32]rune{0: 0, 1: 'ä', 2: '€', 3: '𐐀', 4: -1},
		strings: map[uint32]string{5: "ffi"},
		ranges:  []cmapRange{{lo: 6, hi: 8, firstRune: 0xfe}},
	}
	for code, want := range []string{"\x00", "ä", "€", "𐐀", "�", "ffi", "þ", "ÿ", "Ā"} {
		if got, ok := cm.lookupString(uint32(code)); !ok || got != want {
			t.Errorf("code %d = %q, %v, want %q", code, got, ok, want)
		}
	}
}
