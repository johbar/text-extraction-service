package pdf

import "math"

// csKind identifies which variant a csValue holds.
type csKind uint8

const (
	csInteger csKind = iota
	csReal
	csString
	csName
	csArray
	csDict
)

// csValue is a tagged-union representation for content-stream operands, used
// only within the extractor's operator-dispatch hot path (Tj/TJ/Tf/Td/Tm/cm
// and friends) — it is deliberately NOT a replacement for the general
// Object interface used everywhere else in the library (dict values, xref
// entries, font descriptors, and so on). Those still need full polymorphism
// over many coexisting concrete types and aren't nearly as
// allocation-sensitive as this specific per-glyph, per-kerning-adjustment
// loop, which can run many thousands of times per page in densely-kerned
// real-world PDFs (see the Bundestag fixture).
//
// Every variant's payload is packed into one 8-byte field, selected by kind,
// instead of using an interface — boxing a value into an interface requires
// a separate heap allocation per value (confirmed by direct benchmark: 24
// B/op, 1 alloc/op for a boxed Integer or Real). csValue costs zero
// allocations for the scalar cases (csInteger/csReal), which dominate a
// kerning-heavy TJ array's operand volume.
//
// Strings and names reference a shared scratch arena by (offset, length),
// packed into the same 8-byte field as the scalar payload (a manual union,
// selected by kind — a value is only ever one or the other, never both).
// Arrays (only ever produced for TJ; no other text-relevant operator takes
// an array operand) reference a shared scratch element buffer the same way.
// Both scratch buffers are extractor-owned (csStrArena, csArrayElems) and
// reset after each operator's operands are consumed by dispatch — they only
// ever need to hold one operator's worth of data at a time, unlike the
// page-lifetime arena used by streaming text extraction (see spanMeta),
// which must survive until final page assembly.
//
// csDict is a narrow exception: BDC's optional inline properties dictionary
// (e.g. "<< /MCID 5 >> BDC") is the one content-stream operand shape that
// doesn't fit a packed scalar or an arena range. It's rare — at most a
// handful of times per page, never inside the per-glyph loop — so a csDict
// value is just a marker; the actual Dict lives in the extractor's
// csPendingDict field, populated by falling back to the general,
// Object-based Parser for that one operand. This keeps the fast path fast
// without needing a tagged union big enough to inline an arbitrary map.
type csValue struct {
	kind csKind
	bits uint64
}

func csValInt(v int64) csValue    { return csValue{kind: csInteger, bits: uint64(v)} }
func csValReal(v float64) csValue { return csValue{kind: csReal, bits: math.Float64bits(v)} }

// AsFloat returns v's numeric value, or 0 if v is not csInteger/csReal —
// mirroring the tolerant behavior of the Object-based asFloat helper used
// elsewhere in the library (wrong-typed operands are ignored, not errors).
func (v csValue) AsFloat() float64 {
	switch v.kind {
	case csInteger:
		return float64(int64(v.bits))
	case csReal:
		return math.Float64frombits(v.bits)
	}
	return 0
}

// packRange packs an (offset, length) pair into a single uint64, used for
// both csString/csName (offset+length into csStrArena) and csArray
// (offset+count into csArrayElems). Limited to 32 bits each (4 billion),
// which is inexhaustibly larger than any real content-stream string, name,
// or array literal.
func packRange(off, length int) uint64 {
	return uint64(uint32(off))<<32 | uint64(uint32(length))
}

func unpackRange(bits uint64) (off, length int) {
	return int(bits >> 32), int(uint32(bits))
}

// csString returns the bytes referenced by a csString/csName value as a
// slice of the extractor's scratch arena. The returned slice is only valid
// until the arena is next reset (after the current operator's dispatch
// returns) — callers that need the data to outlive that point (none do
// today; showString consumes it synchronously) would need to copy it.
func (e *extractor) csString(v csValue) []byte {
	off, length := unpackRange(v.bits)
	return e.csStrArena[off : off+length]
}

// csName is csString's Name-typed counterpart. Converting []byte to a
// string-backed type always copies (Go strings are immutable), so this is
// not free — but it's only called for Tf/BMC/BDC/Do, at most a handful of
// times per page, nowhere near the per-glyph hot loop.
func (e *extractor) csName(v csValue) Name {
	return Name(e.csString(v))
}

// csArrayRange returns the elements referenced by a csArray value as a
// slice of the extractor's scratch element buffer, with the same validity
// window as csString.
func (e *extractor) csArrayRange(v csValue) []csValue {
	off, count := unpackRange(v.bits)
	return e.csArrayElems[off : off+count]
}
