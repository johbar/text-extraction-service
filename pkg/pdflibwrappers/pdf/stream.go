package pdf

import (
	"bytes"
	"compress/zlib"
	"encoding/ascii85"
	"fmt"
	"io"
	"sync"
)

// pools holds shared allocators used during parsing, stream decoding, and
// text extraction.
//
// This is a single, package-level pool set (see sharedPools below), not
// scoped per-Document — deliberately, to benefit batch workloads: a service
// opening and closing many PDFs over its lifetime gets cross-document reuse
// (a just-closed document's warmed-up buffers and maps are immediately
// available to the next one opened) instead of every new Document starting
// cold. sync.Pool is explicitly designed for this kind of cross-owner
// sharing — it's the same pattern the standard library uses internally for
// its own buffer pools — and is safe for concurrent use by multiple
// goroutines processing different documents at once.
//
// The one risk this introduces beyond per-Document pools: an unusually
// large document can leave an oversized buffer or map in the shared pool,
// which a much smaller document processed afterward might then receive,
// temporarily inflating its footprint. The putXxxCapped helpers below bound
// this by simply not returning anything larger than a generous threshold to
// the pool — it's just GC'd normally instead, and New() builds a fresh,
// modestly-sized replacement next time a Get() misses.

// pool is the Get/Put subset of sync.Pool used by pools. Fields are typed as
// this interface rather than sync.Pool directly so tests can substitute a
// deterministic implementation: sync.Pool may discard entries at any time
// (and under -race drops roughly a quarter of Put calls), which makes
// "did Close pool the grown buffer?" assertions flaky.
type pool interface {
	Get() any
	Put(x any)
}

type pools struct {
	// zlibReader pools decoders together with their reusable input readers.
	zlibReader pool
	// zlibBuf pools *bytes.Buffer used as the zlib output target.
	zlibBuf pool
	// rowBuf pools []byte rows for PNG predictor un-filtering.
	rowBuf pool
	// textBuf pools []byte scratch buffers used by showString (non-streaming
	// mode, i.e. ExtractText) to accumulate a single span's UTF-8 text.
	textBuf pool
	// pageBuf pools *bytes.Buffer used to assemble a full page's text (by
	// ExtractString, SpansToString, and WriteText). Reusing this across
	// repeated calls (e.g. batch-processing many pages or documents) avoids
	// re-growing a page-sized buffer from zero every time.
	pageBuf pool
	// arenaBuf pools []byte used as the shared text arena in streaming mode
	// (ExtractString, WriteText): every span's decoded UTF-8 bytes are
	// appended directly to this one buffer instead of each becoming an
	// independent string allocation. Reused across pages/documents.
	arenaBuf pool
	// metaBuf pools []spanMeta, the streaming-mode parallel array of
	// position/length records (one per span) that accompanies arenaBuf.
	metaBuf pool
	// contentBuf pools []byte used as Page.content — the decoded,
	// concatenated content stream a page's operators are tokenized from.
	// Reused across pages within a document (and across documents, now that
	// pools are package-level): Page.Close() returns the buffer here
	// instead of dropping it for GC, so the next page's ensureContent()
	// starts from an already-warmed capacity instead of growing from nil.
	// Safe to reuse because nothing downstream ever retains a slice
	// aliasing Page.content itself — the lexer copies string/keyword bytes
	// into independently-owned buffers before they reach dispatch, and
	// everything that survives past one process() call (TextSpan.Text, the
	// streaming arena, csStrArena) is already an owned copy by that point.
	contentBuf pool

	// objCacheBuf pools map[int]Object — Document.objCache, the memoized
	// table of resolved indirect objects.
	objCacheBuf pool
	// stmCacheBuf pools map[int]*objStream — Document.stmCache, the
	// memoized table of decoded ObjStm (compressed object stream) contents.
	stmCacheBuf pool
	// xrefEntriesBuf pools map[int]*xrefEntry — Document.xref.entries, the
	// object-number-to-file-offset table built once when a document is
	// opened. Document.Close() clears and returns all three maps here.
	xrefEntriesBuf pool

	// fontMapBuf pools map[Name]*Font — Page.fonts, the page-local cache
	// mapping a content stream's font resource name (e.g. "F1") to its
	// loaded *Font. Cleared and returned by Page.Close(), and also used for
	// the temporary, page-local font map that doXObject swaps in while
	// processing a Form XObject with its own /Font resources.
	fontMapBuf pool
}

// maxPooledBufBytes bounds how large a []byte or *bytes.Buffer can be and
// still be returned to a pool via the putXxxCapped helpers below; see
// pools' doc comment for why.
const maxPooledBufBytes = 8 << 20 // 8 MiB

// maxPooledSpanMetaCount is maxPooledBufBytes' equivalent for []spanMeta,
// expressed as an element count rather than a byte budget (spanMeta's exact
// size is an implementation detail of content.go, not worth coupling this
// threshold to).
const maxPooledSpanMetaCount = 200_000

// maxPooledMapEntries bounds how many entries a map can hold and still be
// returned to a pool.
const maxPooledMapEntries = 100_000

// sharedPools is the process-wide pool set every Document draws from.
var sharedPools = newPoolSet()

func newPoolSet() *pools {
	return &pools{
		zlibReader:     &sync.Pool{New: func() any { return new(zlibDecoder) }},
		zlibBuf:        &sync.Pool{New: func() any { return new(bytes.Buffer) }},
		rowBuf:         &sync.Pool{New: func() any { b := make([]byte, 0, 4096); return &b }},
		textBuf:        &sync.Pool{New: func() any { b := make([]byte, 0, 64); return &b }},
		pageBuf:        &sync.Pool{New: func() any { return new(bytes.Buffer) }},
		arenaBuf:       &sync.Pool{New: func() any { b := make([]byte, 0, 8192); return &b }},
		metaBuf:        &sync.Pool{New: func() any { m := make([]spanMeta, 0, 512); return &m }},
		contentBuf:     &sync.Pool{New: func() any { b := make([]byte, 0, 8192); return &b }},
		objCacheBuf:    &sync.Pool{New: func() any { return make(map[int]Object, 256) }},
		stmCacheBuf:    &sync.Pool{New: func() any { return make(map[int]*objStream, 32) }},
		xrefEntriesBuf: &sync.Pool{New: func() any { return make(map[int]*xrefEntry, 512) }},
		fontMapBuf:     &sync.Pool{New: func() any { return make(map[Name]*Font, 8) }},
	}
}

// newPools returns the process-wide shared pool set. Kept as a function
// (rather than having callers reference sharedPools directly) so Document
// construction code reads the same regardless of pool scoping.
func newPools() *pools { return sharedPools }

// poolPutter is the subset of *sync.Pool the capped put helpers need. It is
// an interface only so tests can observe puts deterministically: sync.Pool
// deliberately drops entries (and, under -race, drops roughly a quarter of
// Put calls), so asserting "this value was pooled" directly against a real
// sync.Pool is inherently flaky.
type poolPutter interface {
	Put(x any)
}

// putBytesCapped returns ptr to pool unless its capacity exceeds
// maxPooledBufBytes, in which case it's left for the GC instead.
func putBytesCapped(pool poolPutter, ptr *[]byte) {
	if cap(*ptr) > maxPooledBufBytes {
		return
	}
	pool.Put(ptr)
}

// putBufferCapped is putBytesCapped's *bytes.Buffer counterpart.
func putBufferCapped(pool poolPutter, buf *bytes.Buffer) {
	if buf.Cap() > maxPooledBufBytes {
		return
	}
	pool.Put(buf)
}

// putSpanMetaCapped is putBytesCapped's []spanMeta counterpart.
func putSpanMetaCapped(pool poolPutter, ptr *[]spanMeta) {
	if cap(*ptr) > maxPooledSpanMetaCount {
		return
	}
	pool.Put(ptr)
}

// putMapCapped clears m (so no entries from the current owner leak to the
// next Get() caller) and returns it to pool, unless it grew larger than
// maxPooledMapEntries — in which case it's left for the GC instead of
// potentially handing an oversized map to an unrelated, much smaller
// document later. Generic over the map's key/value types since the clear-
// cap-put logic is identical for all three map pools (objCacheBuf,
// stmCacheBuf, xrefEntriesBuf) despite their different concrete types —
// exactly the kind of homogeneous, single-type-parameter reuse generics are
// well suited for, as opposed to the heterogeneous Object interface model
// (see the earlier design discussion on why generics can't help there).
func putMapCapped[K comparable, V any](pool poolPutter, m map[K]V) {
	if len(m) > maxPooledMapEntries {
		return
	}
	clear(m)
	pool.Put(m)
}

// decodeStream applies all filters listed in the stream dictionary and returns
// the fully decoded bytes. The result is always a heap-owned slice — safe to
// keep after the Document is closed.
func decodeStream(st *Stream, p *pools) ([]byte, error) {
	if st == nil {
		return nil, fmt.Errorf("pdf/stream: nil stream")
	}
	filters, parms, err := streamFilters(st.D)
	if err != nil {
		return nil, err
	}

	data := st.Raw
	for i, filter := range filters {
		if i >= 4 {
			return data, fmt.Errorf("pdf/stream: too many filters (%d)", len(filters))
		}
		var parm Dict
		if i < len(parms) {
			parm = parms[i]
		}
		data, err = applyFilter(filter, data, parm, p)
		if err != nil {
			// Non-fatal: return what we have so far with the error.
			return data, fmt.Errorf("pdf/stream: filter %s: %w", filter, err)
		}
	}
	return data, nil
}

// streamFilters extracts and normalises /Filter and /DecodeParms.
// Both can be a single value or an array.
func streamFilters(d Dict) ([]Name, []Dict, error) {
	raw := d[Name("Filter")]
	dp := d[Name("DecodeParms")]

	if raw == nil {
		return nil, nil, nil
	}

	var filters []Name
	switch v := raw.(type) {
	case Name:
		filters = []Name{v}
	case Array:
		filters = make([]Name, len(v))
		for i, item := range v {
			n, ok := item.(Name)
			if !ok {
				return nil, nil, fmt.Errorf("pdf/stream: Filter[%d] is not a Name", i)
			}
			filters[i] = n
		}
	default:
		return nil, nil, fmt.Errorf("pdf/stream: unexpected Filter type %T", raw)
	}

	parms := make([]Dict, len(filters))
	switch v := dp.(type) {
	case nil:
		// parms stays as zero-value slice
	case Dict:
		if len(filters) == 1 {
			parms[0] = v
		}
	case Array:
		for i := 0; i < len(parms) && i < len(v); i++ {
			if dict, ok := v[i].(Dict); ok {
				parms[i] = dict
			}
		}
	}
	return filters, parms, nil
}

func applyFilter(name Name, data []byte, parm Dict, p *pools) ([]byte, error) {
	switch name {
	// FlateDecode is by far the most common.
	case "FlateDecode", "Fl":
		return flateDecode(data, parm, p)
	case "ASCIIHexDecode", "AHx":
		return asciiHexDecode(data)
	case "ASCII85Decode", "A85":
		return ascii85Decode(data)
	case "RunLengthDecode", "RL":
		return runLengthDecode(data)
	case "LZWDecode", "LZW":
		return lzwDecode(data, parm)
	// Image-only filters: pass through raw for content streams that somehow
	// reference them, return raw bytes.
	case "CCITTFaxDecode", "CCF",
		"DCTDecode", "DCT",
		"JBIG2Decode",
		"JPXDecode":
		out := make([]byte, len(data))
		copy(out, data)
		return out, nil
	// Crypt filter — no encryption support yet, return raw.
	case "Crypt":
		out := make([]byte, len(data))
		copy(out, data)
		return out, nil
	default:
		return nil, fmt.Errorf("unknown filter %q", name)
	}
}

// ─── FlateDecode ─────────────────────────────────────────────────────────────

const maxFlateOutputBytes = 256 * 1024 * 1024

func flateDecode(data []byte, parm Dict, p *pools) ([]byte, error) {
	return flateDecodeLimited(data, parm, p, maxFlateOutputBytes)
}

type zlibDecoder struct {
	src    bytes.Reader
	reader io.ReadCloser
}

func (d *zlibDecoder) reset(data []byte) error {
	d.src.Reset(data)
	if d.reader != nil {
		return d.reader.(zlib.Resetter).Reset(&d.src, nil)
	}
	var err error
	d.reader, err = zlib.NewReader(&d.src)
	return err
}

func flateDecodeLimited(data []byte, parm Dict, p *pools, limit int64) ([]byte, error) {
	dec := p.zlibReader.Get().(*zlibDecoder)
	err := dec.reset(data)
	if err != nil {
		return nil, fmt.Errorf("zlib.NewReader: %w", err)
	}
	// Read one byte past the cap so truncation is detectable: silently
	// returning truncated data as if it were the whole stream produces
	// wrong text with no error at all.
	lr := io.LimitReader(dec.reader, limit+1)
	buf := p.zlibBuf.Get().(*bytes.Buffer)
	buf.Reset()
	_, copyErr := io.Copy(buf, lr)
	closeErr := dec.reader.Close()
	// The input may be a slice of the entire PDF. Only reuse readers that
	// reached a clean end of stream, with no reference to that input.
	dec.src.Reset(nil)
	if copyErr == nil && closeErr == nil && int64(buf.Len()) <= limit {
		p.zlibReader.Put(dec)
	}

	// io.ErrUnexpectedEOF is common in real-world PDFs with truncated streams;
	// treat it as a soft error — return whatever we decoded.
	if copyErr != nil && copyErr != io.ErrUnexpectedEOF {
		putBufferCapped(p.zlibBuf, buf)
		return nil, fmt.Errorf("inflate: %w", copyErr)
	}
	if int64(buf.Len()) > limit {
		putBufferCapped(p.zlibBuf, buf)
		return nil, fmt.Errorf("inflate: output exceeds %d bytes", limit)
	}

	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	putBufferCapped(p.zlibBuf, buf)

	// Apply PNG predictor if requested.
	if parm != nil {
		pred := int(asInt(parm[Name("Predictor")]))
		if pred >= 10 {
			out, err = pngPredictor(out, parm, p)
			if err != nil {
				return out, err
			}
		} else if pred == 2 {
			out, err = tiffPredictor(out, parm)
			if err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

const maxPredictorOutputBytes = 256 * 1024 * 1024

// pngPredictor undoes the PNG row-filter encoding applied by FlateDecode
// with Predictor ≥ 10.
func pngPredictor(data []byte, parm Dict, p *pools) ([]byte, error) {
	columns := int(asInt(parm[Name("Columns")]))
	if columns <= 0 {
		columns = 1
	}
	colors := int(asInt(parm[Name("Colors")]))
	if colors <= 0 {
		colors = 1
	}
	bpc := int(asInt(parm[Name("BitsPerComponent")]))
	if bpc <= 0 {
		bpc = 8
	}

	// Validate before multiplying. Valid PDFs use tiny values here
	// (typically 1-4 colors, 1/2/4/8/16 bits); large values are either
	// malformed or an attempt to overflow int arithmetic into a bad slice.
	if colors > 64 || bpc > 64 || columns > maxPredictorOutputBytes {
		return nil, fmt.Errorf("pdf/stream: invalid PNG predictor parameters (Columns=%d Colors=%d BitsPerComponent=%d)",
			columns, colors, bpc)
	}
	bpp := (colors*bpc + 7) / 8             // bytes per pixel
	rowLen := int64(columns)*int64(bpp) + 1 // +1 for filter byte
	if rowLen > int64(len(data)) {
		return data, nil
	}

	rows := int64(len(data)) / rowLen
	rowBytes := int64(columns) * int64(bpp)
	total := rows * rowBytes
	if total > maxPredictorOutputBytes {
		return nil, fmt.Errorf("pdf/stream: suspiciously large allocation (%d rows * %d columns * %d bpp)",
			rows, columns, bpp)
	}
	out := make([]byte, int(total))

	// Pool a previous-row buffer.
	rowLenInt := int(rowLen)
	rowBytesInt := int(rowBytes)
	prevPtr := p.rowBuf.Get().(*[]byte)
	if cap(*prevPtr) < rowBytesInt {
		*prevPtr = make([]byte, rowBytesInt)
	}
	prev := (*prevPtr)[:rowBytesInt]
	for i := range prev {
		prev[i] = 0
	}

	for r := 0; r < int(rows); r++ {
		rowBase := r * rowLenInt
		filter := data[rowBase]
		cur := data[rowBase+1 : rowBase+rowLenInt]
		dst := out[r*rowBytesInt : (r+1)*rowBytesInt]

		switch filter {
		case 0: // None
			copy(dst, cur)
		case 1: // Sub
			copy(dst, cur)
			for i := bpp; i < len(dst); i++ {
				dst[i] += dst[i-bpp]
			}
		case 2: // Up
			for i := range dst {
				dst[i] = cur[i] + prev[i]
			}
		case 3: // Average
			for i := range dst {
				var a byte
				if i >= bpp {
					a = dst[i-bpp]
				}
				dst[i] = cur[i] + byte((int(a)+int(prev[i]))/2)
			}
		case 4: // Paeth
			for i := range dst {
				var a, c byte
				b := prev[i]
				if i >= bpp {
					a = dst[i-bpp]
					c = prev[i-bpp]
				}
				dst[i] = cur[i] + paethPredictor(a, b, c)
			}
		default:
			copy(dst, cur)
		}
		copy(prev, dst)
	}

	putBytesCapped(p.rowBuf, prevPtr)
	return out, nil
}

func paethPredictor(a, b, c byte) byte {
	ia, ib, ic := int(a), int(b), int(c)
	p := ia + ib - ic
	pa, pb, pc := iabs(p-ia), iabs(p-ib), iabs(p-ic)
	if pa <= pb && pa <= pc {
		return a
	}
	if pb <= pc {
		return b
	}
	return c
}

func iabs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// tiffPredictor undoes TIFF predictor 2 (horizontal differencing).
func tiffPredictor(data []byte, parm Dict) ([]byte, error) {
	columns := int(asInt(parm[Name("Columns")]))
	if columns <= 0 {
		columns = 1
	}
	colors := int(asInt(parm[Name("Colors")]))
	if colors <= 0 {
		colors = 1
	}
	bpc := int(asInt(parm[Name("BitsPerComponent")]))
	if bpc <= 0 {
		bpc = 8
	}
	if bpc != 8 {
		// Only handle 8-bit for now.
		return data, nil
	}
	rowBytes := columns * colors
	if rowBytes == 0 {
		return data, nil
	}
	out := make([]byte, len(data))
	copy(out, data)
	for row := 0; row*rowBytes < len(out); row++ {
		base := row * rowBytes
		if base+rowBytes > len(out) {
			break
		}
		for col := colors; col < rowBytes; col++ {
			out[base+col] += out[base+col-colors]
		}
	}
	return out, nil
}

// ─── ASCIIHexDecode ──────────────────────────────────────────────────────────

func asciiHexDecode(data []byte) ([]byte, error) {
	out := make([]byte, 0, len(data)/2)
	hi := -1
	for _, b := range data {
		if b == '>' {
			break
		}
		if isWS(b) {
			continue
		}
		v := unhex(b)
		if v < 0 {
			continue
		}
		if hi < 0 {
			hi = v
		} else {
			out = append(out, byte(hi<<4|v))
			hi = -1
		}
	}
	if hi >= 0 {
		out = append(out, byte(hi<<4))
	}
	return out, nil
}

// ─── ASCII85Decode ───────────────────────────────────────────────────────────

func ascii85Decode(data []byte) ([]byte, error) {
	// Strip the ~> EOD marker. Go's streaming decoder (NewDecoder) treats '~'
	// as a CorruptInputError if it can't confirm '>' follows in the same read
	// call. Stripping it lets the decoder reach EOF cleanly, which it handles
	// as a valid end of a partial group (equivalent to flush=true).
	if idx := bytes.Index(data, []byte("~>")); idx >= 0 {
		data = data[:idx]
	}
	r := ascii85.NewDecoder(bytes.NewReader(data))
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ─── RunLengthDecode ─────────────────────────────────────────────────────────

func runLengthDecode(data []byte) ([]byte, error) {
	const maxOutput = 256 * 1024 * 1024
	out := make([]byte, 0, len(data))
	i := 0
	for i < len(data) {
		run := int(data[i])
		i++
		switch {
		case run == 128:
			return out, nil // EOD
		case run < 128:
			// Literal run of (run+1) bytes
			n := run + 1
			if i+n > len(data) {
				n = len(data) - i
			}
			if len(out)+n > maxOutput {
				return nil, fmt.Errorf("pdf/stream: RunLengthDecode output exceeds %d bytes", maxOutput)
			}
			out = append(out, data[i:i+n]...)
			i += n
		default:
			// Repeat next byte (257-run) times
			n := 257 - run
			if i >= len(data) {
				return out, nil
			}
			if len(out)+n > maxOutput {
				return nil, fmt.Errorf("pdf/stream: RunLengthDecode output exceeds %d bytes", maxOutput)
			}
			b := data[i]
			i++
			for j := 0; j < n; j++ {
				out = append(out, b)
			}
		}
	}
	return out, nil
}

// ─── LZWDecode ───────────────────────────────────────────────────────────────

// lzwDecode implements PDF-flavoured LZW (TIFF bit order, MSB first,
// optional EarlyChange).
// NOTE: Go's compress/lzw uses GIF bit order (LSB). We'd need a custom
// decoder for full compliance; this is a stub that returns raw data and
// signals the limitation.
func lzwDecode(data []byte, parm Dict) ([]byte, error) {
	// TODO: implement TIFF-compatible LZW decoder (MSB, EarlyChange).
	// LZW is rare in modern PDFs (superseded by FlateDecode); most
	// real-world files won't hit this path.
	out := make([]byte, len(data))
	copy(out, data)
	return out, fmt.Errorf("LZWDecode not yet implemented")
}
