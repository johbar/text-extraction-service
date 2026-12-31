package pdf

import (
	"bytes"
	"unicode/utf16"
)

// cmap keeps ToUnicode mappings separate from the code-to-CID mappings
// in a composite font’s Encoding stream.
type cmap struct {
	vertical bool
	cids     []cidRange
	// Single-code mappings: code → rune (covers 99 % of real-world CMaps).
	singles map[uint32]rune
	// String mappings: code → arbitrary Unicode string (ligatures, etc.).
	strings map[uint32]string
	// Range mappings: for each entry, codes [lo, hi] map to successive runes
	// starting at firstRune.
	ranges []cmapRange
	// codespace records source-code widths declared by begincodespacerange.
	// Type0 fonts use these to know whether a code is one or two bytes.
	codespace []codeSpaceRange
}

type cmapRange struct {
	// If strTable is non-nil, strTable[i] overrides the sequential mapping
	// for code lo+i (used for bfrange with an array of destinations).
	strTable  []string
	lo, hi    uint32
	firstRune rune
}

type codeSpaceRange struct {
	lo, hi uint32
	bytes  int
}

// Reuse the UTF-8 encoding of common glyphs across pages and documents.
var latin1Strings = func() (table [256]string) {
	for i := range table {
		table[i] = string(rune(i))
	}
	return table
}()

func runeString(r rune) string {
	if uint32(r) < uint32(len(latin1Strings)) {
		return latin1Strings[r]
	}
	return string(r)
}

// lookupString returns the full Unicode string mapped to code.
func (c *cmap) lookupString(code uint32) (string, bool) {
	if r, ok := c.singles[code]; ok {
		return runeString(r), true
	}
	if s, ok := c.strings[code]; ok {
		return s, true
	}
	for _, rng := range c.ranges {
		if code >= rng.lo && code <= rng.hi {
			offset := int(code - rng.lo)
			if rng.strTable != nil {
				if offset < len(rng.strTable) {
					return rng.strTable[offset], true
				}
				return "", false
			}
			return runeString(rng.firstRune + rune(offset)), true
		}
	}
	return "", false
}

// lookup returns the first rune of the mapping, for callers that still need
// the legacy single-rune API. New text-extraction callers should use
// lookupString so ligature expansions are preserved.
func (c *cmap) lookup(code uint32) (rune, bool) {
	s, ok := c.lookupString(code)
	if !ok {
		return 0, false
	}
	for _, r := range s {
		return r, true
	}
	return 0, false
}

// codeLength returns the byte width of the code starting at data, using the
// CMap's codespace ranges. It returns 0 when no range matches (the caller then
// falls back to its default width).
func (c *cmap) codeLength(data []byte) int {
	for n := 1; n <= len(data) && n <= 4; n++ {
		var code uint32
		for _, b := range data[:n] {
			code = code<<8 | uint32(b)
		}
		for _, cs := range c.codespace {
			if cs.bytes == n && code >= cs.lo && code <= cs.hi {
				return n
			}
		}
	}
	return 0
}

// ─── CMap stream parser ───────────────────────────────────────────────────────

// A decoded CMap can be much larger than its compressed stream. Use its
// decoded length as a cheap estimate of how large the parsed tables may be.
const maxCachedCMapBytes = 1 << 20

func (f *Font) loadCMap(st *Stream, p *pools) *cmap {
	data, err := decodeStream(st, p)
	if err != nil {
		f.skipCache = true
		return nil
	}
	if len(data) > maxCachedCMapBytes {
		f.skipCache = true
	}
	return parseCMap(data)
}

// parseCMap parses a PDF ToUnicode CMap.
// The CMap syntax is a subset of PostScript; we parse only the operators
// relevant to text extraction.
func parseCMap(data []byte) *cmap {
	cm := &cmap{
		singles: make(map[uint32]rune),
		strings: make(map[uint32]string),
	}

	lex := NewLexer(data, 0)

	for {
		t := lex.Next()
		if t.Kind == TokEOF {
			break
		}
		if t.Kind == TokName && string(t.Bytes) == "WMode" {
			cm.vertical = lex.Next().Integer != 0
			continue
		}
		if t.Kind != TokKeyword {
			continue
		}

		kw := string(t.Bytes)
		switch kw {
		case "begincidchar", "begincidrange":
			cm.parseCIDs(lex, kw == "begincidrange")
		case "beginbfchar":
			cm.parseBFChar(lex)
		case "beginbfrange":
			cm.parseBFRange(lex)
		case "begincodespacerange":
			cm.parseCodespaceRange(lex)
		case "beginnotdefrange", "beginnotdefchar":
			skipToEnd(lex, "end"+kw[5:]) // skip to matching endXxx
		}
	}

	return cm
}

// parseCodespaceRange reads <lo> <hi> pairs until endcodespacerange. Each
// pair declares the source-code byte width for Type0/CID fonts.
func (cm *cmap) parseCodespaceRange(lex *Lexer) {
	for {
		t1 := lex.Next()
		if t1.Kind == TokEOF {
			return
		}
		if t1.Kind == TokKeyword && string(t1.Bytes) == "endcodespacerange" {
			return
		}
		t2 := lex.Next()
		if t2.Kind == TokEOF {
			return
		}
		if t1.Kind != TokString || t2.Kind != TokString {
			continue
		}
		n := len(t1.Bytes)
		if n < 1 || n > 4 || len(t2.Bytes) != n {
			continue
		}
		cm.codespace = append(cm.codespace, codeSpaceRange{
			lo:    hexStringToCode(t1.Bytes),
			hi:    hexStringToCode(t2.Bytes),
			bytes: n,
		})
	}
}

// parseBFChar reads pairs of <srcCode> <dstUnicode> until endbfchar.
func (cm *cmap) parseBFChar(lex *Lexer) {
	for {
		t1 := lex.Next()
		if t1.Kind == TokEOF {
			return
		}
		if t1.Kind == TokKeyword && string(t1.Bytes) == "endbfchar" {
			return
		}
		t2 := lex.Next()
		if t2.Kind == TokEOF {
			return
		}

		if t1.Kind != TokString || t2.Kind != TokString {
			continue
		}
		src := hexStringToCode(t1.Bytes)
		s := utf16StringToString(t2.Bytes)
		if s == "" {
			continue
		}
		if runes := []rune(s); len(runes) == 1 {
			cm.singles[src] = runes[0]
		} else {
			// Multi-rune destinations (ligature expansions) must be kept whole;
			// storing only the first rune silently corrupts extracted text.
			cm.strings[src] = s
		}
	}
}

// parseBFRange reads triples of <lo> <hi> <dst> until endbfrange.
// dst can be a hex string (sequential mapping) or an array of hex strings.
func (cm *cmap) parseBFRange(lex *Lexer) {
	for {
		t1 := lex.Next()
		if t1.Kind == TokEOF {
			return
		}
		if t1.Kind == TokKeyword && string(t1.Bytes) == "endbfrange" {
			return
		}
		t2 := lex.Next()
		t3 := lex.Next()
		if t1.Kind != TokString || t2.Kind != TokString {
			continue
		}

		lo := hexStringToCode(t1.Bytes)
		hi := hexStringToCode(t2.Bytes)

		switch t3.Kind {
		case TokString:
			firstRune := utf16StringToRune(t3.Bytes)
			if firstRune != 0 {
				cm.ranges = append(cm.ranges, cmapRange{
					lo:        lo,
					hi:        hi,
					firstRune: firstRune,
				})
			}
		case TokArrayOpen:
			// Array: each element maps to lo, lo+1, lo+2, ...
			var table []string
			for {
				ta := lex.Next()
				if ta.Kind == TokArrayClose || ta.Kind == TokEOF {
					break
				}
				if ta.Kind == TokString {
					table = append(table, utf16StringToString(ta.Bytes))
				}
			}
			if len(table) > 0 {
				cm.ranges = append(cm.ranges, cmapRange{
					lo:       lo,
					hi:       hi,
					strTable: table,
				})
			}
		}
	}
}

// skipToEnd consumes tokens until the keyword endKw is found.
func skipToEnd(lex *Lexer, endKw string) {
	for {
		t := lex.Next()
		if t.Kind == TokEOF {
			return
		}
		if t.Kind == TokKeyword && string(t.Bytes) == endKw {
			return
		}
	}
}

// ─── Byte string → code helpers ───────────────────────────────────────────────

// hexStringToCode interprets a 1- or 2-byte string as a big-endian code point.
// ToUnicode CMap strings are typically 1 byte (simple font) or 2 bytes (CID).
func hexStringToCode(b []byte) uint32 {
	var code uint32
	for _, x := range b {
		code = code<<8 | uint32(x)
	}
	return code
}

// utf16StringToRune interprets b as a UTF-16BE string and returns the first
// rune. Returns 0 if b encodes a multi-rune sequence or is empty.
func utf16StringToRune(b []byte) rune {
	s := utf16StringToString(b)
	runes := []rune(s)
	if len(runes) == 1 {
		return runes[0]
	}
	return 0
}

// utf16StringToString decodes b as a PDF ToUnicode destination string.
//
// PDF spec §9.10.3: destination strings in a ToUnicode CMap are encoded as
// UTF-16BE (big-endian), optionally prefixed with a BOM (0xFE 0xFF).
// An even-length byte sequence is always treated as UTF-16BE.
// An odd-length sequence falls back to treating each byte as ISO-8859-1.
func utf16StringToString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	// BOM: 0xFE 0xFF → explicit UTF-16BE.
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		return decodeUTF16BE(b[2:])
	}
	// Even length → UTF-16BE (the standard case for ToUnicode CMaps).
	if len(b)%2 == 0 {
		return decodeUTF16BE(b)
	}
	// Odd/single byte: treat as ISO-8859-1 (e.g. a 1-byte source-code string
	// used as a destination in a degenerate CMap).
	runes := make([]rune, len(b))
	for i, x := range b {
		runes[i] = rune(x)
	}
	return string(runes)
}

func decodeUTF16BE(b []byte) string {
	// Strip BOM if present.
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		b = b[2:]
	}
	u16 := make([]uint16, len(b)/2)
	for i := range u16 {
		u16[i] = uint16(b[i*2])<<8 | uint16(b[i*2+1])
	}
	runes := utf16.Decode(u16)
	return string(runes)
}

// ─── CMap stream detection helper ─────────────────────────────────────────────

// isCMapStream returns true if data looks like a CMap stream.
func isCMapStream(data []byte) bool {
	return bytes.Contains(data, []byte("begincmap"))
}

type cidRange struct{ lo, hi, first uint32 }

func (cm *cmap) parseCIDs(lex *Lexer, ranges bool) {
	for {
		lo := lex.Next()
		if lo.Kind != TokString || len(lo.Bytes) == 0 || len(lo.Bytes) > 4 {
			return
		}
		hi := lo
		if ranges {
			hi = lex.Next()
			if hi.Kind != TokString || len(hi.Bytes) != len(lo.Bytes) {
				return
			}
		}
		dst := lex.Next()
		if dst.Kind != TokInteger {
			return
		}
		a, b := hexStringToCode(lo.Bytes), hexStringToCode(hi.Bytes)
		if a <= b && dst.Integer >= 0 && dst.Integer <= maxCID-int64(b-a) {
			cm.cids = append(cm.cids, cidRange{a, b, uint32(dst.Integer)})
		}
	}
}

func (cm *cmap) cid(code uint32) uint32 {
	for _, r := range cm.cids {
		if code >= r.lo && code <= r.hi {
			return r.first + (code - r.lo)
		}
	}
	return 0
}
