package pdf

import "testing"

// TestByteClassifierTablesMatchOriginalLogic checks all 256 byte values
// against classifications derived independently of the production init()
// code (re-stating the original comparison-chain logic here), to catch any
// transcription slip introduced when converting isWS/isDelim/isDigit from
// comparison chains into 256-entry lookup tables.
func TestByteClassifierTablesMatchOriginalLogic(t *testing.T) {
	wantWS := func(b byte) bool {
		return b == 0x00 || b == 0x09 || b == 0x0A || b == 0x0C || b == 0x0D || b == 0x20
	}
	wantDelim := func(b byte) bool {
		return b == '(' || b == ')' || b == '<' || b == '>' ||
			b == '[' || b == ']' || b == '{' || b == '}' ||
			b == '/' || b == '%'
	}
	wantDigit := func(b byte) bool { return b >= '0' && b <= '9' }

	for i := 0; i < 256; i++ {
		b := byte(i)
		if got, want := isWS(b), wantWS(b); got != want {
			t.Errorf("isWS(0x%02X) = %v, want %v", b, got, want)
		}
		if got, want := isDelim(b), wantDelim(b); got != want {
			t.Errorf("isDelim(0x%02X) = %v, want %v", b, got, want)
		}
		if got, want := isWSOrDelim(b), wantWS(b) || wantDelim(b); got != want {
			t.Errorf("isWSOrDelim(0x%02X) = %v, want %v", b, got, want)
		}
		if got, want := isDigit(b), wantDigit(b); got != want {
			t.Errorf("isDigit(0x%02X) = %v, want %v", b, got, want)
		}
	}
}

// TestByteClassifierSpotChecks covers the specific named/printable bytes
// that matter most for PDF syntax, as a readable complement to the
// exhaustive 0-255 sweep above.
func TestByteClassifierSpotChecks(t *testing.T) {
	wsChars := []byte{0x00, '\t', '\n', '\f', '\r', ' '}
	for _, b := range wsChars {
		if !isWS(b) {
			t.Errorf("isWS(%q) = false, want true", b)
		}
		if !isWSOrDelim(b) {
			t.Errorf("isWSOrDelim(%q) = false, want true", b)
		}
	}

	delimChars := []byte{'(', ')', '<', '>', '[', ']', '{', '}', '/', '%'}
	for _, b := range delimChars {
		if !isDelim(b) {
			t.Errorf("isDelim(%q) = false, want true", b)
		}
		if !isWSOrDelim(b) {
			t.Errorf("isWSOrDelim(%q) = false, want true", b)
		}
	}

	// Ordinary printable bytes that are neither whitespace nor delimiters —
	// the common case for the bulk of a name/keyword token.
	ordinary := []byte{'A', 'z', '0', '9', '-', '+', '.', '_', '#', '\''}
	for _, b := range ordinary {
		if isWS(b) {
			t.Errorf("isWS(%q) = true, want false", b)
		}
		if isDelim(b) {
			t.Errorf("isDelim(%q) = true, want false", b)
		}
		if isWSOrDelim(b) {
			t.Errorf("isWSOrDelim(%q) = true, want false", b)
		}
	}

	digits := []byte{'0', '1', '5', '9'}
	for _, b := range digits {
		if !isDigit(b) {
			t.Errorf("isDigit(%q) = false, want true", b)
		}
	}
	nonDigits := []byte{'a', 'A', '/', ' ', ':'}
	for _, b := range nonDigits {
		if isDigit(b) {
			t.Errorf("isDigit(%q) = true, want false", b)
		}
	}
}
