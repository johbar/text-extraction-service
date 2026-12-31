package pdf

import (
	"bytes"
	"fmt"
)

// xrefEntry describes where to find an indirect object.
type xrefEntry struct {
	// Type 1 (uncompressed): byte offset in file.
	offset int64
	gen    int

	// Type 2 (compressed in an ObjStm).
	objStmNum int
	objStmIdx int

	compressed bool
	free       bool
}

type xrefTable struct {
	entries map[int]*xrefEntry

	// Keep one large, contiguous classic subsection as a view into the
	// PDF. Later revisions are read first, so entries already in the map
	// take precedence, including free entries that mask older objects.
	firstRow int
	rows     []byte

	// visited records byte offsets of xref sections already parsed during
	// this document's Open, guarding against a /Prev chain that cycles
	// back on itself (e.g. a crafted or corrupted incremental-update chain
	// A -> B -> A -> ...). Without this, parseXRef/parseXRefTable/
	// parseXRefStream recurse on /Prev forever, overflowing the stack.
	// Lazily initialized on first use.
	visited map[int64]bool
}

// maxXRefChainDepth bounds how many /Prev links parseXRef will follow, as a
// belt-and-suspenders limit alongside the visited-set cycle check — a
// pathological but non-cyclic chain (each offset unique but the chain
// absurdly long) would pass the cycle check yet still be worth capping.
const maxXRefChainDepth = 1024

// markVisited records offset as seen and reports whether it had already
// been visited (a cycle) or the chain has grown suspiciously long. Both
// cases mean the caller should stop following /Prev.
func (x *xrefTable) markVisited(offset int64) (repeatOrTooDeep bool) {
	if x.visited == nil {
		x.visited = make(map[int64]bool, 8)
	}
	if x.visited[offset] || len(x.visited) >= maxXRefChainDepth {
		return true
	}
	x.visited[offset] = true
	return false
}

// findStartXRef searches the last ≤1024 bytes of src for 'startxref',
// then reads the following integer offset.
func findStartXRef(src []byte) (int64, error) {
	tail := src
	if len(tail) > 1024 {
		tail = src[len(src)-1024:]
	}
	idx := lastIndex(tail, []byte("startxref"))
	if idx < 0 {
		return 0, fmt.Errorf("pdf/xref: startxref not found")
	}
	offset := len(src) - len(tail) + idx
	lex := NewLexer(src, offset)
	lex.Next() // consume "startxref"
	t := lex.Next()
	if t.Kind != TokInteger {
		return 0, fmt.Errorf("pdf/xref: expected integer after startxref")
	}
	return t.Integer, nil
}

// parseXRef dispatches to table or stream parser based on what it finds at offset.
//
// Every recursive /Prev follow-up (from parseXRefTable and parseXRefStream)
// funnels back through this function, so the cycle/depth guard lives here
// once rather than being duplicated at each call site. A malicious or
// corrupted incremental-update chain that revisits an offset (A -> B -> A
// -> ...), or one that is simply implausibly long, is treated as "no more
// history available" rather than an error: the entries and trailer keys
// already merged from earlier (newer) sections remain valid, so silently
// stopping here is more useful to callers than failing the whole open.
func (d *Document) parseXRef(offset int64) error {
	if offset < 0 || offset >= int64(len(d.data)) {
		return fmt.Errorf("pdf/xref: offset %d out of range", offset)
	}
	if d.xref.markVisited(offset) {
		return nil
	}
	// Skip whitespace to find the first non-WS byte
	pos := int(offset)
	for pos < len(d.data) && isWS(d.data[pos]) {
		pos++
	}
	if bytes.HasPrefix(d.data[pos:], []byte("xref")) {
		return d.parseXRefTable(int64(pos))
	}
	return d.parseXRefStream(int64(pos))
}

// ─── Traditional xref table ──────────────────────────────────────────────────

const (
	xrefRowBytes = 20
	// Small tables cost little to materialize. Reserve the lazy range for
	// a large base table even when small incremental updates precede it.
	minLazyXRefRows = 4096
)

func (x *xrefTable) hasRow(num int) bool {
	return num >= x.firstRow && num-x.firstRow < len(x.rows)/xrefRowBytes
}

func (x *xrefTable) lookup(num int) (xrefEntry, bool) {
	if e := x.entries[num]; e != nil {
		return *e, true
	}
	if !x.hasRow(num) {
		return xrefEntry{}, false
	}
	start := (num - x.firstRow) * xrefRowBytes
	return parseXRefRow(x.rows[start : start+xrefRowBytes]), true
}

func parseXRefRow(line []byte) xrefEntry {
	e := xrefEntry{
		offset: parseIntBytes(trimWSBytes(line[:10])),
		gen:    int(parseIntBytes(trimWSBytes(line[11:16]))),
	}
	for _, c := range line[17:] {
		if c == 'f' || c == 'n' {
			e.free = c == 'f'
			break
		}
	}
	return e
}

func (d *Document) parseXRefTable(offset int64) error {
	lex := NewLexer(d.data, int(offset))

	t := lex.Next()
	if t.Kind != TokKeyword || string(t.Bytes) != "xref" {
		return fmt.Errorf("pdf/xref: expected 'xref' at %d", offset)
	}

	// Read subsections: firstObjNum count, then 20-byte entries.
	for {
		t = lex.Next()
		if t.Kind == TokKeyword && string(t.Bytes) == "trailer" {
			break
		}
		if t.Kind == TokEOF || (t.Kind == TokKeyword && len(t.Bytes) == 0) {
			return fmt.Errorf("pdf/xref: table ended without trailer")
		}
		if t.Kind != TokInteger {
			continue // tolerate junk
		}
		firstObj := int(t.Integer)

		t2 := lex.Next()
		if t2.Kind != TokInteger {
			return fmt.Errorf("pdf/xref: expected count after first-object number")
		}
		count := int(t2.Integer)

		// Entries are fixed-width 20 bytes, including the line ending.
		// Skip one newline that follows the 'count' token.
		pos := lex.Pos()
		if pos < len(d.data) && d.data[pos] == ' ' {
			pos++ // some generators emit an extra space
		}
		if pos < len(d.data) && d.data[pos] == '\r' {
			pos++
		}
		if pos < len(d.data) && d.data[pos] == '\n' {
			pos++
		}

		if firstObj < 0 || count < 0 {
			return fmt.Errorf("pdf/xref: negative subsection start or count")
		}
		// Bound the count before multiplying. Keep complete rows even if a
		// malformed PDF ends partway through the declared subsection.
		n := min(count, (len(d.data)-pos)/xrefRowBytes)
		end := pos + n*xrefRowBytes
		if n >= minLazyXRefRows && d.xref.rows == nil {
			d.xref.firstRow = firstObj
			d.xref.rows = d.data[pos:end]
		} else {
			for i := 0; i < n; i++ {
				num := firstObj + i
				if num < firstObj {
					return fmt.Errorf("pdf/xref: object number overflow")
				}
				if d.xref.entries[num] != nil || d.xref.hasRow(num) {
					continue // newer entry wins
				}
				start := pos + i*xrefRowBytes
				e := parseXRefRow(d.data[start : start+xrefRowBytes])
				d.xref.entries[num] = &e
			}
		}
		if n != count {
			return fmt.Errorf("pdf/xref: truncated subsection")
		}
		lex.SetPos(end)
	}

	// Parse trailer dictionary.
	p := &Parser{lex: lex, doc: nil}
	obj, err := p.ParseObject(false)
	if err != nil {
		return fmt.Errorf("pdf/xref: trailer parse: %w", err)
	}
	trailer, ok := obj.(Dict)
	if !ok {
		return fmt.Errorf("pdf/xref: trailer is not a dict")
	}

	d.mergeTrailer(trailer)

	// Follow /Prev chain (handles incremental updates). prevOff != offset
	// is just a cheap immediate-self-loop early-out; the actual cycle and
	// depth guard against longer /Prev loops lives in parseXRef itself.
	if prev, ok := trailer[Name("Prev")]; ok {
		prevOff := asInt(prev)
		if prevOff > 0 && prevOff != int64(offset) {
			return d.parseXRef(prevOff)
		}
	}
	return nil
}

// ─── XRef stream (PDF 1.5+) ──────────────────────────────────────────────────

func (d *Document) parseXRefStream(offset int64) error {
	p := NewParser(d.data, int(offset), nil)

	// Expect: objNum gen obj << ... >> stream
	t1 := p.next()
	if t1.Kind != TokInteger {
		return fmt.Errorf("pdf/xref stream: expected obj number at %d", offset)
	}
	_ = p.next() // gen
	t3 := p.next()
	if t3.Kind != TokKeyword || string(t3.Bytes) != "obj" {
		return fmt.Errorf("pdf/xref stream: expected 'obj'")
	}

	obj, err := p.ParseObject(false)
	if err != nil {
		return fmt.Errorf("pdf/xref stream: %w", err)
	}
	st, ok := obj.(*Stream)
	if !ok {
		return fmt.Errorf("pdf/xref stream: expected stream, got %T", obj)
	}

	decoded, err := decodeStream(st, d.pools)
	if err != nil {
		return fmt.Errorf("pdf/xref stream decode: %w", err)
	}

	d.mergeTrailer(st.D)

	// /W field widths [type offset/stmNum index/stmIdx]
	wArr, _ := st.D[Name("W")].(Array)
	if len(wArr) < 3 {
		return fmt.Errorf("pdf/xref stream: /W must have 3 elements")
	}
	w := [3]int{int(asInt(wArr[0])), int(asInt(wArr[1])), int(asInt(wArr[2]))}
	rowSize, err := validateXRefWidths(w)
	if err != nil {
		return err
	}

	// /Index pairs [firstObj count ...]
	var index []int
	if idxArr, ok := st.D[Name("Index")].(Array); ok {
		for _, v := range idxArr {
			index = append(index, int(asInt(v)))
		}
	} else {
		size := int(asInt(st.D[Name("Size")]))
		index = []int{0, size}
	}

	row := 0
	for i := 0; i+1 < len(index); i += 2 {
		firstObj := index[i]
		count := index[i+1]
		if firstObj < 0 || count < 0 {
			continue
		}
		for j := 0; j < count; j++ {
			base := row * rowSize
			if base+rowSize > len(decoded) {
				break
			}
			entry := decoded[base : base+rowSize]
			row++

			objNum := firstObj + j
			if objNum < firstObj { // integer overflow
				break
			}
			if d.xref.entries[objNum] != nil || d.xref.hasRow(objNum) {
				continue // first seen wins (newest xref processed first)
			}

			// Default type is 1 when w[0]==0.
			typ := 1
			off := 0
			off2 := 0
			if w[0] > 0 {
				typ = int(readBE(entry[0:w[0]]))
				off = int(readBE(entry[w[0] : w[0]+w[1]]))
				off2 = int(readBE(entry[w[0]+w[1] : w[0]+w[1]+w[2]]))
			} else {
				off = int(readBE(entry[0:w[1]]))
				off2 = int(readBE(entry[w[1] : w[1]+w[2]]))
			}

			switch typ {
			case 0:
				d.xref.entries[objNum] = &xrefEntry{free: true, gen: off2}
			case 1:
				d.xref.entries[objNum] = &xrefEntry{offset: int64(off), gen: off2}
			case 2:
				d.xref.entries[objNum] = &xrefEntry{
					compressed: true,
					objStmNum:  off,
					objStmIdx:  off2,
				}
			}
		}
	}

	// Follow /Prev chain. As above, prev != offset is only a cheap
	// self-loop early-out; parseXRef enforces the real cycle/depth guard.
	if prev := asInt(st.D[Name("Prev")]); prev > 0 && prev != offset {
		return d.parseXRef(prev)
	}
	return nil
}

// mergeTrailer merges src into d.trailer without overwriting existing keys.
// The newest trailer (parsed first) wins.
func (d *Document) mergeTrailer(src Dict) {
	for k, v := range src {
		if _, exists := d.trailer[k]; !exists {
			d.trailer[k] = v
		}
	}
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// validateXRefWidths checks /W before any slicing of decoded rows. Widths are
// byte counts, so negative values are invalid and values above 8 would overflow
// readBE's uint64 accumulator. Keeping each width <= 8 also keeps rowSize <= 24,
// so downstream offset arithmetic cannot overflow.
func validateXRefWidths(w [3]int) (int, error) {
	rowSize := 0
	for _, width := range w {
		if width < 0 || width > 8 {
			return 0, fmt.Errorf("pdf/xref stream: invalid /W width %d", width)
		}
		rowSize += width
	}
	if rowSize == 0 {
		return 0, fmt.Errorf("pdf/xref stream: zero row size")
	}
	return rowSize, nil
}

// readBE interprets b as a big-endian unsigned integer of len(b) bytes.
func readBE(b []byte) uint64 {
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v
}

func trimWSBytes(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && isWS(b[start]) {
		start++
	}
	for end > start && isWS(b[end-1]) {
		end--
	}
	return b[start:end]
}

// lastIndex returns the index of the last occurrence of sep in b,
// or -1 if not present.
func lastIndex(b, sep []byte) int {
	if len(sep) == 0 {
		return len(b)
	}
	result := -1
	for i := 0; i <= len(b)-len(sep); i++ {
		if bytes.Equal(b[i:i+len(sep)], sep) {
			result = i
		}
	}
	return result
}
