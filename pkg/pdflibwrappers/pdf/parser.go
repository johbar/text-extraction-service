package pdf

import (
	"bytes"
	"fmt"
)

// maxParserDepth bounds nested arrays/dictionaries. PDFs with hundreds of
// nesting levels are not realistic; the limit prevents a small malicious
// file from exhausting the goroutine stack.
const maxParserDepth = 256

// A single unusually large dictionary should not grow the scratch map
// for the rest of the walk or page.
const maxScratchDictEntries = 8

// Parser reads PDF objects from a byte slice.
// It wraps a Lexer and holds a small look-ahead stack (max 2 tokens deep).
// Two tokens of look-ahead are needed to disambiguate "N G R" indirect
// references from plain integers without consuming too far ahead.
type Parser struct {
	lex Lexer
	// doc is used to resolve indirect references during parsing.
	// It may be nil during bootstrap (xref parsing).
	doc    *Document
	ahead  [2]Token
	nAhead int
	depth  int
}

// NewParser creates a Parser starting at byte offset pos within src.
func NewParser(src []byte, pos int, doc *Document) *Parser {
	return &Parser{lex: Lexer{src: src, pos: pos}, doc: doc}
}

// Pos returns the current read position in the source slice.
func (p *Parser) Pos() int { return p.lex.Pos() }

func (p *Parser) next() Token {
	if p.nAhead > 0 {
		p.nAhead--
		return p.ahead[p.nAhead]
	}
	return p.lex.Next()
}

// unget pushes t back onto the look-ahead stack.
// At most 2 tokens may be unget at one time.
func (p *Parser) unget(t Token) {
	p.ahead[p.nAhead] = t
	p.nAhead++
}

// ParseObject parses the next PDF object.
// If resolve is true, Ref values are immediately dereferenced via p.doc.
// Returns (Null{}, nil) for the 'null' keyword.
func (p *Parser) ParseObject(resolve bool) (Object, error) {
	t := p.next()
	return p.parseFromToken(t, resolve)
}

func (p *Parser) parseFromToken(t Token, resolve bool) (Object, error) {
	switch t.Kind {
	case TokEOF:
		return nil, fmt.Errorf("pdf/parser: unexpected EOF")

	case TokNull:
		return Null{}, nil

	case TokBool:
		return Boolean(t.Integer != 0), nil

	case TokReal:
		return Real(t.Real), nil

	case TokName:
		// Name tokens point into src (zero-copy); copy for long-lived use.
		n := make([]byte, len(t.Bytes))
		copy(n, t.Bytes)
		return Name(n), nil

	case TokString:
		// t.Bytes is already a freshly-allocated, independently-owned buffer
		// for TokString (see the Token.Bytes doc comment in lexer.go — unlike
		// TokName/TokKeyword, which may be zero-copy views into the source,
		// lexLiteralString/lexHexString always build TokString's bytes into a
		// buffer they own, to decode escapes/hex digits). No copy needed here.
		return String(t.Bytes), nil

	case TokArrayOpen:
		return p.parseArray(resolve)

	case TokDictOpen:
		return p.parseDictOrStream(resolve, nil)

	case TokInteger:
		// Could be the start of an indirect reference: N G R
		t2 := p.next()
		if t2.Kind == TokInteger {
			t3 := p.next()
			if t3.Kind == TokKeyword && string(t3.Bytes) == "R" {
				ref := Ref{Num: int(t.Integer), Gen: int(t2.Integer)}
				if resolve && p.doc != nil {
					return p.doc.Resolve(ref)
				}
				return ref, nil
			}
			// Not a ref — put back and return the first integer
			p.unget(t3)
			p.unget(t2)
		} else {
			p.unget(t2)
		}
		return Integer(t.Integer), nil

	case TokKeyword:
		// Keywords (bare words: obj, endobj, stream, BT, Tj, …) return as
		// Keyword — distinct from Name (/foo) — so content stream dispatch
		// can identify operators without mis-treating name operands.
		kw := make([]byte, len(t.Bytes))
		copy(kw, t.Bytes)
		return Keyword(kw), nil

	case TokError:
		return nil, fmt.Errorf("pdf/parser: lex error: %w", p.lex.Err())

	default:
		return nil, fmt.Errorf("pdf/parser: unexpected token kind %d", t.Kind)
	}
}

func (p *Parser) parseArray(resolve bool) (Array, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxParserDepth {
		return nil, fmt.Errorf("pdf/parser: nesting deeper than %d levels", maxParserDepth)
	}

	var arr Array
	for {
		t := p.next()
		if t.Kind == TokArrayClose || t.Kind == TokEOF {
			return arr, nil
		}
		obj, err := p.parseFromToken(t, resolve)
		if err != nil {
			return arr, err
		}
		arr = append(arr, obj)
	}
}

// Only callers that consume the dictionary immediately can supply scratch.
// Nested values always go through ParseObject with independent storage.
func (p *Parser) parseDictOrStream(resolve bool, scratch Dict) (Object, error) {
	d, err := p.parseDict(resolve, scratch)
	if err != nil {
		return nil, err
	}

	// Look ahead: is there a 'stream' keyword?
	t := p.next()
	if t.Kind != TokKeyword || string(t.Bytes) != "stream" {
		p.unget(t)
		return d, nil
	}

	// PDF spec: a single newline (LF or CR+LF) must follow 'stream'.
	pos := p.lex.Pos()
	src := p.lex.src
	if pos < len(src) && src[pos] == '\r' {
		pos++
	}
	if pos < len(src) && src[pos] == '\n' {
		pos++
	}

	// Resolve /Length (may be an indirect reference).
	length := 0
	if lenObj, ok := d[Name("Length")]; ok {
		resolved := p.tryResolve(lenObj)
		length = int(asInt(resolved))
	}

	// Validate the declared length: it's not enough for it to merely be
	// in-bounds — the bytes immediately following it must actually be the
	// "endstream" keyword. A /Length that is wrong but still fits within the
	// file (e.g. stale after an incremental update that appended or edited
	// stream content without recalculating it, or simply miscounted by a
	// buggy generator) is far more common in real-world PDFs than one that
	// overruns the file entirely, and an in-bounds-only check silently
	// accepts it — truncating the stream (Length too short) or feeding the
	// first filter trailing garbage from the next object (Length too long).
	if pos+length > len(src) || !verifyEndstreamAt(src, pos+length) {
		// Recover: scan forward for the real 'endstream'.
		length = p.findEndStream(src, pos) - pos
	}
	if length < 0 {
		length = 0
	}

	// Zero-copy: Raw is a view into the mmap/src buffer.
	raw := src[pos : pos+length]
	p.lex.SetPos(pos + length)

	return &Stream{D: d, Raw: raw}, nil
}

// verifyEndstreamAt reports whether the "endstream" keyword appears at pos,
// tolerating a small amount of leading whitespace (the spec calls for a
// single end-of-line marker between the stream data and "endstream", but
// some non-conformant writers omit it, add extra whitespace, or use a bare
// CR/LF/space in various combinations). The skip is capped at a few bytes so
// that a wildly wrong length doesn't accidentally "find" an unrelated
// endstream keyword much later by skipping through unrelated content —
// that's what the findEndStream forward scan is for, deliberately reached
// via a separate, explicit fallback path rather than silently here.
func verifyEndstreamAt(src []byte, pos int) bool {
	if pos < 0 || pos > len(src) {
		return false
	}
	const maxSkip = 4
	end := pos
	for i := 0; i < maxSkip && end < len(src) && isWS(src[end]); i++ {
		end++
	}
	return bytes.HasPrefix(src[end:], []byte("endstream"))
}

// findEndStream searches forward from pos for the 'endstream' keyword,
// returning the byte offset of the start of 'endstream' (exclusive end of raw
// data). Used as a recovery path when /Length is wrong or unavailable.
func (p *Parser) findEndStream(src []byte, from int) int {
	if from < 0 || from > len(src) {
		return len(src)
	}
	idx := bytes.Index(src[from:], []byte("endstream"))
	if idx < 0 {
		return len(src)
	}
	end := from + idx
	// Back up over any trailing CR/LF before endstream — that EOL marker is
	// part of the stream framing, not the stream's actual data.
	if end > 0 && src[end-1] == '\n' {
		end--
	}
	if end > 0 && src[end-1] == '\r' {
		end--
	}
	return end
}

func (p *Parser) parseDict(resolve bool, d Dict) (Dict, error) {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxParserDepth {
		return nil, fmt.Errorf("pdf/parser: nesting deeper than %d levels", maxParserDepth)
	}

	if d == nil {
		d = make(Dict, 8)
	} else {
		clear(d)
	}
	for {
		t := p.next()
		if t.Kind == TokDictClose || t.Kind == TokEOF {
			return d, nil
		}
		// Keys must be names; tolerate junk by skipping non-name tokens.
		if t.Kind != TokName {
			continue
		}
		key := Name(string(t.Bytes)) // copy — token is zero-copy into src

		val, err := p.ParseObject(resolve)
		if err != nil {
			// Tolerate parse errors inside dicts (common in real PDFs).
			continue
		}
		d[key] = val
	}
}

// tryResolve attempts to resolve a Ref using p.doc; if doc is nil or the
// lookup fails, returns o unchanged.
func (p *Parser) tryResolve(o Object) Object {
	if ref, ok := o.(Ref); ok && p.doc != nil {
		if resolved, err := p.doc.Resolve(ref); err == nil {
			return resolved
		}
	}
	return o
}

// SkipToKeyword advances past tokens until keyword kw is seen (consuming it),
// or EOF is reached. Used for error recovery.
func (p *Parser) SkipToKeyword(kw string) {
	for {
		t := p.next()
		if t.Kind == TokEOF {
			return
		}
		if t.Kind == TokKeyword && string(t.Bytes) == kw {
			return
		}
	}
}
