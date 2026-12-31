package pdf

import (
	"bytes"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

// TextSpan is a contiguous run of characters sharing the same approximate
// baseline position. X and Y are in user space (bottom-left origin).
// EndX/EndY mark the position immediately after the last glyph, computed
// from actual font metrics — used for accurate inter-span gap detection
// during text assembly.
//
// ArtifactType is non-empty when this span originated from a PDF /Artifact
// marked-content sequence. The value is the artifact's /Type property
// ("Pagination", "Layout", "Page", "Background") or the empty string for
// untyped artifacts. Artifact spans are only present when explicitly
// requested via ExtractionOptions.IncludeArtifactTypes.
type TextSpan struct {
	Text         string
	FontName     Name
	ArtifactType Name // empty for normal (non-artifact) spans

	X, Y       float64
	EndX, EndY float64
	FontSize   float64

	// mcid is the MCID of the innermost active marked-content frame at the
	// moment this span was emitted, or -1 if none (0 is a valid MCID, so
	// it can't double as the "none" sentinel). Unexported: used only
	// internally by this package's structure-tree-order assembly (see the
	// "Structure tree ordering" section below) and never part of
	// TextSpan's public contract.
	mcid          int
	discretionary bool // isolated hyphen eligible for joining at a verified wrap
}

// ─── Extractor ────────────────────────────────────────────────────────────────

type extractor struct {
	previous, pending glyphPosition
	mcidMap           map[int]string // MCID → ActualText (from structure tree; may be nil)
	page              *Page
	// csPendingDict holds the most recently parsed inline dict operand (see
	// csDict in csvalue.go) — only ever set and read for BDC's optional
	// properties dictionary.
	csPendingDict Dict
	// Marked content stack (BMC/BDC … EMC).
	mc      mcStack
	hyphens pageHyphens
	// opts controls per-call extraction behaviour (e.g. which artifact
	// types to include). Populated from the ExtractionOptions passed to
	// ExtractText/ExtractString.
	opts  ExtractionOptions
	arena []byte
	// csArgs, csStrArena, and csArrayElems are the fast-path operand-parsing
	// scratch buffers described in csvalue.go — reused across every operator
	// dispatch within one process() call (and reset at the start of each
	// process() call, including recursive calls for Form XObjects, so a
	// nested call never sees stale data from its caller and vice versa).
	csArgs       []csValue
	csArrayElems []csValue
	csStrArena   []byte
	// Graphics state stack (q / Q).
	gsStack []gstate
	meta    []spanMeta
	spans   []TextSpan
	// keptBlocks records the reconstructed text/position of every
	// non-duplicate BT...ET block finished so far on this page, for
	// comparison against later blocks. Page-scoped: a new extractor (and
	// therefore a fresh, empty keptBlocks) is created per page by
	// newExtractor, so this never compares across different pages.
	keptBlocks []textBlockRecord
	ts         textState
	gs         gstate
	// dfsCache/dfsCacheValid cache deviceFontSize()'s result: it depends
	// only on the scale components of Tm and the CTM plus the current font
	// size, none of which change between consecutive Tj/TJ-string-chunk
	// calls within the same text run (only Td/TD/T*/Tj/TJ/'/" fire between
	// Tm settings, and none of those touch scale). In a densely-kerned TJ
	// array with dozens of string chunks per line, recomputing a matrix
	// multiply + determinant + sqrt for every single chunk when only the
	// translation changed is pure waste — see deviceFontSize's doc comment.
	dfsCache float64
	// blockStartSpan/blockStartMeta/blockStartArena record the
	// spans/meta/arena lengths at the most recent BT, so finishTextBlock
	// knows what range a block contributed and can roll it back if it
	// turns out to be a duplicate (see the "Faux-bold / layered-clip-
	// reveal deduplication" section below).
	blockStartSpan  int
	blockStartMeta  int
	blockStartArena int
	dfsCacheValid   bool
	// Text object state (valid between BT … ET).
	inText bool
	// sawMarkedContent is set true the first time a BMC or BDC operator is
	// encountered. Combined with the absence of a structure tree it tells
	// ExtractText to preserve content-stream order rather than re-sorting
	// spans into visual (Y-desc, X-asc) order.
	sawMarkedContent bool
	// xobjDepth bounds recursive Form XObject invocation. A form whose
	// resources point back at itself would otherwise recurse until the
	// goroutine stack overflows.
	xobjDepth int
	// streaming, when true, diverts showString/handleEMC output away from
	// spans (which would cost one string allocation each) into arena/meta:
	// text bytes accumulate in a single shared, growable buffer, and each
	// span records only its [start:start+length] slice plus position data.
	// Used by ExtractString and WriteText, which never expose spans to the
	// caller and so never need each span's text as an independently
	// allocated, individually-addressable string.
	streaming bool
}

// gstate is the subset of the PDF graphics state needed for text extraction.
type gstate struct {
	ctm [6]float64 // current transformation matrix [a b c d e f]
}

// textState tracks all PDF text-state operators.
type textState struct {
	font     *Font
	fontSize float64

	tc float64 // Tc: character spacing
	tw float64 // Tw: word spacing
	th float64 // Tz: horizontal scaling (/100)
	tl float64 // TL: leading
	ts float64 // Ts: text rise

	tm  [6]float64 // text matrix
	tlm [6]float64 // text line matrix
}

func (ts *textState) fontName() Name {
	if ts.font != nil {
		return ts.font.Name
	}
	return ""
}

// currentMCIDOrDefault returns the MCID of the innermost active
// marked-content frame, or -1 if none — the sentinel every
// span-construction site uses to tag its mcid field (see TextSpan.mcid).
func (e *extractor) currentMCIDOrDefault() int {
	if id, ok := e.mc.currentMCID(); ok {
		return id
	}
	return -1
}

// spanMeta is the streaming-mode counterpart to TextSpan: it carries the same
// position/size data needed for line-break and word-gap assembly, but
// references its text as a [start:start+length] slice into a shared
// extractor-owned arena instead of an independent string. Used only by the
// text-only extraction paths (ExtractString, WriteText) which never expose
// spans to the caller and therefore never need an individually-addressable,
// independently-allocated string per span.
type spanMeta struct {
	start, length int
	x, y          float64
	endX, endY    float64
	fontSize      float64
	mcid          int // see TextSpan.mcid
	discretionary bool
}

// processStreaming is process's streaming-mode entry point: it flips the
// extractor into streaming mode (see the extractor.streaming field) before
// running the normal operator dispatch loop, so showString/handleEMC divert
// their output into e.arena/e.meta instead of e.spans.
func (e *extractor) processStreaming(cs []byte) error {
	e.streaming = true
	return e.process(cs)
}

func newExtractor(pg *Page, mcidMap map[int]string, opts ExtractionOptions) *extractor {
	e := &extractor{
		page:    pg,
		mcidMap: mcidMap,
		opts:    opts,
	}
	e.gs.ctm = identMatrix()
	e.ts.th = 1.0
	return e
}

// ─── Content stream processor ─────────────────────────────────────────────────

func (e *extractor) process(cs []byte) error {
	// Reset scratch buffers at entry — necessary for correctness on
	// recursive calls (Form XObjects, via doXObject): by the time a nested
	// process() call starts, the outer call's "Do" operand has already been
	// read and consumed by dispatch, so it's safe for the nested call to
	// reuse these buffers from empty. Resetting here (rather than relying on
	// the caller to have done so) makes that safe regardless of call depth.
	e.csArgs = e.csArgs[:0]
	e.csStrArena = e.csStrArena[:0]
	e.csArrayElems = e.csArrayElems[:0]

	lex := NewLexer(cs, 0)
	for {
		t := lex.Next()
		if done := e.handleCSToken(lex, t); done {
			e.endGlyphContext()
			if e.xobjDepth == 0 {
				e.markStructureHyphens()
			}
			return nil
		}
	}
}

// handleCSToken processes a single token from the content-stream tokenizer,
// returning true when processing should stop (EOF or a lex error).
//
// Factored out of process()'s main loop so the one token of look-ahead that
// the dict-parsing fallback (see TokDictOpen below) can leave behind is fed
// through this exact same logic instead of being silently dropped. That
// look-ahead happens because parseDictOrStream — the general Parser's
// dict-parsing routine, reused here for the rare inline-dict operand — peeks
// one token past the closing '>>' to check whether a 'stream' keyword
// follows, then ungets it if not. Since the temporary Parser used for that
// one call is discarded immediately afterward, any token left in its look-
// ahead buffer would otherwise vanish — which, for a BDC dict operand, is
// the "BDC" keyword itself, silently breaking every subsequent operator
// dispatch on the rest of the content stream.
func (e *extractor) handleCSToken(lex *Lexer, t Token) (done bool) {
	switch t.Kind {
	case TokEOF, TokError:
		if e.inText {
			e.finishTextBlock()
			e.inText = false
		}
		return true

	case TokInteger:
		e.csArgs = append(e.csArgs, csValInt(t.Integer))
	case TokReal:
		e.csArgs = append(e.csArgs, csValReal(t.Real))

	case TokString:
		off := len(e.csStrArena)
		e.csStrArena = append(e.csStrArena, t.Bytes...)
		e.csArgs = append(e.csArgs, csValue{kind: csString, bits: packRange(off, len(t.Bytes))})

	case TokName:
		off := len(e.csStrArena)
		e.csStrArena = append(e.csStrArena, t.Bytes...)
		e.csArgs = append(e.csArgs, csValue{kind: csName, bits: packRange(off, len(t.Bytes))})

	case TokArrayOpen:
		e.readCSArray(lex)

	case TokDictOpen:
		// Rare (BDC's optional inline properties dict) — fall back to the
		// general Object-based Parser for just this one operand, sharing
		// the same underlying Lexer so its position stays in sync with our
		// fast-path loop once it returns. Pushing the already-read
		// TokDictOpen into a fresh look-ahead stack lets Parser.next() see
		// it first, exactly as if the Parser itself had read it.
		p := &Parser{lex: lex, doc: e.page.doc, ahead: []Token{t}}
		if obj, err := p.ParseObject(false); err == nil {
			if d, ok := obj.(Dict); ok {
				e.csPendingDict = d
				e.csArgs = append(e.csArgs, csValue{kind: csDict})
			}
		}
		// Replay any token the temporary Parser peeked-and-ungot (see the
		// doc comment above) through this same handler before returning —
		// otherwise it's lost the moment p goes out of scope.
		for len(p.ahead) > 0 {
			leftover := p.ahead[len(p.ahead)-1]
			p.ahead = p.ahead[:len(p.ahead)-1]
			if e.handleCSToken(lex, leftover) {
				return true
			}
		}

	case TokBool, TokNull:
		// Not read by any dispatch case today; consumed here only so
		// operand positions stay aligned in the (unlikely) event one
		// appears interleaved with meaningful operands.
		e.csArgs = append(e.csArgs, csValue{kind: csInteger})

	case TokKeyword:
		e.dispatch(string(t.Bytes), e.csArgs)
		e.csArgs = e.csArgs[:0]
		e.csStrArena = e.csStrArena[:0]
		e.csArrayElems = e.csArrayElems[:0]

	case TokDictClose, TokArrayClose:
		// Stray/unbalanced closer with nothing open — ignore and continue,
		// consistent with this library's general tolerance for malformed
		// real-world content streams.
	}
	return false
}

// readCSArray reads array elements (until the matching ']') directly from
// lex, appending them to e.csArrayElems, and pushes a single csArray-kind
// csValue referencing that range onto the operand stack. Content-stream
// arrays relevant to text extraction hold only strings and numbers — TJ is
// the only text-relevant operator that takes an array operand, and its
// arrays never nest further arrays or dicts — so those shapes are simply
// skipped if encountered, tolerant of unusual/malformed input rather than
// erroring out.
func (e *extractor) readCSArray(lex *Lexer) {
	start := len(e.csArrayElems)
	for {
		t := lex.Next()
		switch t.Kind {
		case TokArrayClose, TokEOF, TokError:
			count := len(e.csArrayElems) - start
			e.csArgs = append(e.csArgs, csValue{kind: csArray, bits: packRange(start, count)})
			return

		case TokInteger:
			e.csArrayElems = append(e.csArrayElems, csValInt(t.Integer))
		case TokReal:
			e.csArrayElems = append(e.csArrayElems, csValReal(t.Real))

		case TokString:
			off := len(e.csStrArena)
			e.csStrArena = append(e.csStrArena, t.Bytes...)
			e.csArrayElems = append(e.csArrayElems, csValue{kind: csString, bits: packRange(off, len(t.Bytes))})

		case TokName:
			off := len(e.csStrArena)
			e.csStrArena = append(e.csStrArena, t.Bytes...)
			e.csArrayElems = append(e.csArrayElems, csValue{kind: csName, bits: packRange(off, len(t.Bytes))})

			// TokArrayOpen/TokDictOpen/TokBool/TokNull inside a TJ array don't
			// occur in valid content streams for any operator this library
			// interprets — skip silently, matching this loop's general
			// tolerance for unexpected token shapes.
		}
	}
}

// dispatch executes a single PDF operator with its accumulated operand stack.
func (e *extractor) dispatch(op string, args []csValue) { //nolint:cyclop
	switch op {

	// ── Graphics state ─────────────────────────────────────────────────────

	case "q":
		e.gsStack = append(e.gsStack, e.gs)
	case "Q":
		if n := len(e.gsStack); n > 0 {
			e.gs = e.gsStack[n-1]
			e.gsStack = e.gsStack[:n-1]
			e.invalidateDeviceFontSize()
		}
	case "cm":
		if len(args) >= 6 {
			e.gs.ctm = matMul(csArgsToMatrix(args), e.gs.ctm)
			e.invalidateDeviceFontSize()
		}

	// ── Text object ────────────────────────────────────────────────────────

	case "BT":
		e.startTextBlock()
		e.inText = true
		e.ts.tm = identMatrix()
		e.ts.tlm = identMatrix()
		e.invalidateDeviceFontSize()
	case "ET":
		e.finishTextBlock()
		e.inText = false

	// ── Text state ─────────────────────────────────────────────────────────

	case "Tf":
		if len(args) >= 2 {
			name := e.csName(args[0])
			size := args[1].AsFloat()
			if f, err := e.page.Font(name); err == nil {
				e.ts.font = f
			} else {
				e.ts.font = fallbackFont()
			}
			e.ts.fontSize = size
			e.invalidateDeviceFontSize()
		}
	case "Tc":
		if len(args) >= 1 {
			e.ts.tc = args[0].AsFloat()
		}
	case "Tw":
		if len(args) >= 1 {
			e.ts.tw = args[0].AsFloat()
		}
	case "Tz":
		if len(args) >= 1 {
			e.ts.th = args[0].AsFloat() / 100.0
		}
	case "TL":
		if len(args) >= 1 {
			e.ts.tl = args[0].AsFloat()
		}
	case "Ts":
		if len(args) >= 1 {
			e.ts.ts = args[0].AsFloat()
		}

	// ── Text positioning ───────────────────────────────────────────────────
	//
	// Td/TD/T* deliberately do NOT invalidate the device font size cache:
	// they only ever change Tm's translation (tm[4]/tm[5]), never its scale
	// components (tm[0..3]), which is all deviceFontSize reads.

	case "Td":
		if len(args) >= 2 {
			tx, ty := args[0].AsFloat(), args[1].AsFloat()
			e.ts.tlm = matMul([6]float64{1, 0, 0, 1, tx, ty}, e.ts.tlm)
			e.ts.tm = e.ts.tlm
		}
	case "TD":
		if len(args) >= 2 {
			tx, ty := args[0].AsFloat(), args[1].AsFloat()
			e.ts.tl = -ty
			e.ts.tlm = matMul([6]float64{1, 0, 0, 1, tx, ty}, e.ts.tlm)
			e.ts.tm = e.ts.tlm
		}
	case "Tm":
		if len(args) >= 6 {
			m := csArgsToMatrix(args)
			e.ts.tm = m
			e.ts.tlm = m
			e.invalidateDeviceFontSize()
		}
	case "T*":
		e.ts.tlm = matMul([6]float64{1, 0, 0, 1, 0, -e.ts.tl}, e.ts.tlm)
		e.ts.tm = e.ts.tlm

	// ── Text showing ───────────────────────────────────────────────────────

	case "Tj":
		if len(args) >= 1 && args[0].kind == csString {
			e.showString(e.csString(args[0]))
		}
	case "'":
		e.ts.tlm = matMul([6]float64{1, 0, 0, 1, 0, -e.ts.tl}, e.ts.tlm)
		e.ts.tm = e.ts.tlm
		if len(args) >= 1 && args[0].kind == csString {
			e.showString(e.csString(args[0]))
		}
	case `"`:
		if len(args) >= 3 {
			e.ts.tw = args[0].AsFloat()
			e.ts.tc = args[1].AsFloat()
			e.ts.tlm = matMul([6]float64{1, 0, 0, 1, 0, -e.ts.tl}, e.ts.tlm)
			e.ts.tm = e.ts.tlm
			if args[2].kind == csString {
				e.showString(e.csString(args[2]))
			}
		}
	case "TJ":
		if len(args) >= 1 && args[0].kind == csArray {
			e.showTJ(e.csArrayRange(args[0]))
		}

	// ── Marked content ─────────────────────────────────────────────────────

	case "BMC":
		e.endGlyphContext()
		e.hyphens.active = false
		e.sawMarkedContent = true
		tag := csNameArg(e, args, 0)
		e.mc.push(mcFrame{tag: tag, isArtifact: tag == "Artifact"})

	case "BDC":
		e.endGlyphContext()
		e.sawMarkedContent = true
		tag := csNameArg(e, args, 0)
		var props Dict
		if len(args) >= 2 {
			props = e.resolveBDCPropsCS(args[1])
		}
		f := buildMCFrame(tag, props, e.mcidMap)
		e.beginHyphenCandidate(f, props)
		e.mc.push(f)

	case "EMC":
		e.endGlyphContext()
		e.handleEMC()

	case "MP", "DP":
		// Marked-content points — no span to manage.

	// ── XObject ────────────────────────────────────────────────────────────

	case "Do":
		e.endGlyphContext()
		e.hyphens.active = false
		if len(args) >= 1 && args[0].kind == csName {
			e.doXObject(e.csName(args[0]))
		}
	}
	// All other operators (path, colour, images, …) are intentionally ignored.
}

// resolveBDCPropsCS mirrors resolveBDCProps for a csValue operand: a Name
// operand is resolved via the page's Resources/Properties dict, exactly as
// before; a csDict operand (an inline properties dict — see csvalue.go)
// reads the Dict stashed in csPendingDict by process()'s TokDictOpen case.
func (e *extractor) resolveBDCPropsCS(v csValue) Dict {
	switch v.kind {
	case csName:
		return resolveBDCProps(e.csName(v), e.page.Resources, e.page.doc)
	case csDict:
		return e.csPendingDict
	}
	return nil
}

// handleEMC processes the end of a marked-content sequence.
// Artifact frames never emit a span at EMC — their spans were either included
// individually in showString (if allowed) or discarded entirely.
// ActualText frames emit a single span with the override text.
func (e *extractor) handleEMC() {
	f, ok := e.mc.pop()
	if e.hyphens.active {
		e.endHyphenCandidate(f)
	}
	if !ok || f.isArtifact || !f.hasActualText {
		return
	}
	if !f.startCaptured {
		return // no text-showing op ran inside this frame
	}
	text := f.actualText
	if text == "" {
		return
	}
	endX, endY := e.textOrigin()

	// f has already been popped off the stack by e.mc.pop() above, so its
	// own MCID must be read from f directly here — e.currentMCIDOrDefault()
	// at this point would (incorrectly) return the now-exposed parent
	// frame's MCID instead of the frame that's actually closing.
	mcidTag := -1
	if f.hasMCID {
		mcidTag = f.mcid
	}

	if e.streaming {
		start := len(e.arena)
		e.arena = append(e.arena, text...)
		e.meta = append(e.meta, spanMeta{
			start: start, length: len(text),
			x: f.startX, y: f.startY,
			endX: endX, endY: endY,
			fontSize: e.deviceFontSize(),
			mcid:     mcidTag,
		})
		return
	}

	e.spans = append(e.spans, TextSpan{
		Text:     text,
		X:        f.startX,
		Y:        f.startY,
		EndX:     endX,
		EndY:     endY,
		FontSize: e.deviceFontSize(),
		FontName: e.ts.fontName(),
		mcid:     mcidTag,
		// ArtifactType intentionally empty — ActualText spans are never artifacts.
	})
}

// ─── String showing ───────────────────────────────────────────────────────────

// showString renders a PDF string operand (Tj / ' / ").
// When inside a suppressed span the text matrix is still advanced so that
// subsequent text lands in the correct position.
func (e *extractor) showString(data []byte) {
	if e.ts.font == nil || len(data) == 0 {
		return
	}
	f := e.ts.font
	suppressed := e.mc.suppressGlyphs(e.opts)

	// Capture the start position for the innermost ActualText frame (not
	// artifact frames — those emit nothing at EMC time).
	if e.mc.insideActualText() {
		x, y := e.textOrigin()
		e.mc.captureStart(x, y)
	}

	startX, startY := e.textOrigin()

	// A trailing ambiguous glyph needs the next position in drawing order,
	// even across TJ elements or a switch to another font subset.
	if suppressed {
		e.endGlyphContext()
	} else if e.pending.font != nil {
		code, _, _ := f.NextCode(data)
		e.finishCandidate(e.position(f.decodeGlyph(code), 0))
	}
	var bufPtr *[]byte
	buf := e.arena
	if !e.streaming {
		bufPtr = e.page.doc.pools.textBuf.Get().(*[]byte)
		buf = (*bufPtr)[:0]
	}
	start := len(buf)
	glyphs := 0
	for len(data) > 0 {
		glyphs++
		code, _, n := f.NextCode(data)
		data = data[n:]
		width := f.GlyphWidth(code) / 1000 * e.ts.fontSize
		tx := (width + e.ts.tc) * e.ts.th
		if f.IsWordSpace(code) {
			tx += e.ts.tw * e.ts.th
		}
		if !suppressed {
			r := f.decodeGlyph(code)
			// Within a string the next glyph shares the same transform. Track
			// positions only for embedded fonts, pending candidates and run ends.
			if f.outlines != nil || len(data) == 0 || e.pending.font != nil {
				pos := e.position(r, width*e.ts.th)
				if e.pending.font != nil {
					buf = append(buf, e.resolveCandidate(pos)...)
				}
				if r.candidate != "" {
					e.pending = pos
				} else {
					e.previous = pos
				}
			}
			if !strings.HasPrefix(r.text, "\uFFFD") {
				buf = append(buf, r.text...)
			}
		}
		// Always advance Tm, including rejected and suppressed glyphs.
		e.ts.tm[4] += tx * e.ts.tm[0]
		e.ts.tm[5] += tx * e.ts.tm[1]
	}
	// Reserve one byte in this span until the right neighbor is available.
	// All context candidates and replacements are ASCII.
	if e.pending.font != nil {
		buf = append(buf, e.pending.text...)
	}
	length := len(buf) - start
	if e.hyphens.active && (glyphs != 1 || length != 1 || buf[start] != '-') {
		e.hyphens.active = false
	}
	endX, endY := e.textOrigin()
	if e.streaming {
		e.arena = buf
		if length > 0 {
			e.meta = append(e.meta, spanMeta{
				start: start, length: length,
				x: startX, y: startY, endX: endX, endY: endY,
				fontSize: e.deviceFontSize(), mcid: e.currentMCIDOrDefault(),
			})
		}
		return
	}
	text := string(buf)
	*bufPtr = buf[:0]
	putBytesCapped(e.page.doc.pools.textBuf, bufPtr)
	if length == 0 {
		return
	}
	var artifactType Name
	if at, isArtifact := e.mc.activeArtifactType(); isArtifact {
		artifactType = at
	}
	e.spans = append(e.spans, TextSpan{
		Text: text, X: startX, Y: startY, EndX: endX, EndY: endY,
		FontSize: e.deviceFontSize(), FontName: f.Name,
		ArtifactType: artifactType, mcid: e.currentMCIDOrDefault(),
	})
}

// showTJ renders a TJ array. Number elements are kerning adjustments.
func (e *extractor) showTJ(elems []csValue) {
	for _, v := range elems {
		switch v.kind {
		case csString:
			e.showString(e.csString(v))
		case csInteger, csReal:
			e.applyKern(-v.AsFloat())
		}
	}
}

// applyKern shifts the text matrix by a kerning value (in thousandths of a
// text unit). Positive kern = move left; negative kern = move right.
func (e *extractor) applyKern(kern float64) {
	tx := kern / 1000.0 * e.ts.fontSize * e.ts.th
	e.ts.tm[4] += tx * e.ts.tm[0]
	e.ts.tm[5] += tx * e.ts.tm[1]
}

// textOrigin returns the current text position in user space.
func (e *extractor) textOrigin() (x, y float64) {
	// Translation component of Trm = Tm × CTM.
	x = e.ts.tm[4]*e.gs.ctm[0] + e.ts.tm[5]*e.gs.ctm[2] + e.gs.ctm[4]
	y = e.ts.tm[4]*e.gs.ctm[1] + e.ts.tm[5]*e.gs.ctm[3] + e.gs.ctm[5]
	y += e.ts.ts // text rise
	return
}

// deviceFontSize returns the font size as scaled into device space, cached
// across calls until invalidateDeviceFontSize is triggered by an operator
// that actually changes one of its inputs (BT, Tf, Tm, cm, Q — see that
// function). Emitting a span calls this once per Tj/TJ-string-chunk, and a
// densely-kerned TJ array can have dozens of chunks sharing one Tm setting,
// so caching avoids recomputing the same matrix multiply, determinant, and
// sqrt dozens of times over for no change in the answer.
//
// The effective visual scale of rendered text is determined by BOTH the
// text matrix (Tm) and the current transformation matrix (CTM) — per PDF
// spec §9.4.4, the text rendering matrix is Trm = [fontSize scale] × Tm × CTM.
// Many real-world PDF generators always pass a fixed value (often 1) to the
// Tf operator and instead encode the actual point size as the scale
// components of Tm (e.g. "9.96 0 0 9.96 x y Tm" after "/F1 1 Tf"). Computing
// the device scale from CTM alone silently ignores that Tm-encoded size,
// making every FontSize wrong for such documents — and since spansToString's
// word-gap threshold is FontSize-relative, an undersized FontSize causes
// completely normal, tight inter-letter kerning gaps to be misread as word
// boundaries, inserting spurious spaces inside words.
func (e *extractor) deviceFontSize() float64 {
	if e.dfsCacheValid {
		return e.dfsCache
	}
	m := matMul(e.ts.tm, e.gs.ctm)
	det := m[0]*m[3] - m[1]*m[2]
	e.dfsCache = e.ts.fontSize * math.Sqrt(math.Abs(det))
	e.dfsCacheValid = true
	return e.dfsCache
}

// invalidateDeviceFontSize must be called by every operator that changes
// Tm's scale components, the CTM, or the font size — the only inputs
// deviceFontSize depends on. Td/TD/T* deliberately do NOT call this: they
// only change Tm's translation (tm[4]/tm[5]), which deviceFontSize ignores.
func (e *extractor) invalidateDeviceFontSize() {
	e.dfsCacheValid = false
}

// ─── XObject (Form) recursion ─────────────────────────────────────────────────

func (e *extractor) doXObject(name Name) {
	st, err := e.page.XObject(name)
	if err != nil || st == nil {
		return
	}
	if asName(dictGet(st.D, Name("Subtype"))) != "Form" {
		return
	}
	decoded, err := decodeStream(st, e.page.doc.pools)
	if err != nil {
		return
	}
	// Cap nesting after decoding so a self-referential form is stopped, but
	// ordinary nested forms are unaffected.
	const maxXObjectDepth = 16
	if e.xobjDepth >= maxXObjectDepth {
		return
	}
	e.xobjDepth++
	defer func() { e.xobjDepth-- }()

	// Save full extractor state, apply the form's matrix, recurse.
	savedGS := e.gs
	savedTS := e.ts
	savedGSStack := e.gsStack
	savedMC := e.mc
	savedInText := e.inText
	savedBlockSpan := e.blockStartSpan
	savedBlockMeta := e.blockStartMeta
	savedBlockArena := e.blockStartArena
	e.gsStack = nil
	e.mc = mcStack{}

	if matArr, ok := st.D[Name("Matrix")].(Array); ok && len(matArr) >= 6 {
		e.gs.ctm = matMul(objArrayToMatrix(matArr), e.gs.ctm)
		e.invalidateDeviceFontSize()
	}

	savedRes := e.page.Resources
	savedFonts := e.page.fonts
	usingTempFonts := false
	if res := e.page.doc.resolveToDict(st.D[Name("Resources")]); res != nil {
		e.page.Resources = res
		e.page.fonts = nil
		usingTempFonts = true
	}

	_ = e.process(decoded)

	if usingTempFonts && e.page.fonts != nil {
		// Return the Form's temporary font map to the pool instead of just
		// discarding it via reassignment below — otherwise every Form
		// XObject with its own /Font resources leaks one map's worth of
		// capacity to the GC instead of feeding it back for reuse.
		putMapCapped(e.page.doc.pools.fontMapBuf, e.page.fonts)
	}
	e.page.Resources = savedRes
	e.page.fonts = savedFonts
	e.gs = savedGS
	e.ts = savedTS
	e.gsStack = savedGSStack
	e.mc = savedMC
	e.inText = savedInText
	e.blockStartSpan = savedBlockSpan
	e.blockStartMeta = savedBlockMeta
	e.blockStartArena = savedBlockArena
	e.invalidateDeviceFontSize()
}

// ─── Matrix helpers ───────────────────────────────────────────────────────────

func matMul(a, b [6]float64) [6]float64 {
	return [6]float64{
		a[0]*b[0] + a[1]*b[2],
		a[0]*b[1] + a[1]*b[3],
		a[2]*b[0] + a[3]*b[2],
		a[2]*b[1] + a[3]*b[3],
		a[4]*b[0] + a[5]*b[2] + b[4],
		a[4]*b[1] + a[5]*b[3] + b[5],
	}
}

func identMatrix() [6]float64 { return [6]float64{1, 0, 0, 1, 0, 0} }

func csArgsToMatrix(args []csValue) [6]float64 {
	var m [6]float64
	for i := 0; i < 6 && i < len(args); i++ {
		m[i] = args[i].AsFloat()
	}
	return m
}

// objArrayToMatrix converts an Object-typed Array (as found in a stream
// dictionary, e.g. a Form XObject's /Matrix) to a matrix. Distinct from
// csArgsToMatrix: this handles Dict-sourced Array values from the general
// Object model, not content-stream operands from the csValue fast path.
func objArrayToMatrix(arr Array) [6]float64 {
	var m [6]float64
	for i := 0; i < 6 && i < len(arr); i++ {
		m[i] = asFloat(arr[i])
	}
	return m
}

// csNameArg returns the Name at args[i], or "" if out of range or not a
// csName. Standalone function (rather than an extractor method) since it
// only needs the extractor for csName's arena lookup.
func csNameArg(e *extractor, args []csValue, i int) Name {
	if i < len(args) && args[i].kind == csName {
		return e.csName(args[i])
	}
	return ""
}

// ─── Span → string assembly ───────────────────────────────────────────────────

// ─── Faux-bold / layered-clip-reveal deduplication ────────────────────────────
//
// Some PDF producers redraw an entire text run multiple times, each pass
// wrapped in its own clip rectangle (q ... re W n ... Q) that only reveals a
// narrow vertical strip of it — a "sliding window" imaging technique some
// generators use instead of trusting their own glyph-positioning math. Left
// alone, text extraction faithfully reports the fully-drawn text on every
// pass; worse, because the TJ kerning arrays differ slightly between passes,
// each pass's showString calls chop the same text into different-sized
// fragments, so a naive per-span duplicate check (comparing individual
// TextSpan/spanMeta entries) mostly fails to line fragments up across passes
// and lets most of them through.
//
// The fix operates one level up: at whole BT...ET text-object granularity.
// Each pass draws the complete run inside its own BT...ET block — the
// glyph-level fragmentation differs between passes, but the *reconstructed*
// text of the whole block (all its spans' text concatenated in order) does
// not, since kerning adjustments never add or drop characters. Comparing at
// this granularity makes the fragmentation differences irrelevant.
//
// This also naturally covers plain old faux bold via full Y-shifted
// duplication (draw the same line twice, nudged in Y): a duplicated BT...ET
// block reconstructs to the same text at a position within tolerance either
// way, so no separate mechanism is needed for that case.
//
// It does NOT catch faux bold implemented by stroking (Tr 2, "fill+stroke"
// text rendering mode) — that's a single draw with a heavier outline, not a
// duplicated block — nor does it require any clip-path tracking: comparing
// reconstructed block text/position is sufficient without the extractor
// ever having to understand re/W/n clipping operators itself.

// fauxBoldXYTolerance is the fraction of FontSize within which two blocks'
// starting X and Y are considered "the same position" for dedup purposes.
// 0.08 (8% of font size) comfortably covers the sub-point nudges real
// producers use while staying well under lineThresh (50% of font size) and
// the word-gap threshold (15% of font size) used elsewhere in assembly, so
// it can never misfire on genuinely adjacent — as opposed to redrawn —
// text.
const fauxBoldXYTolerance = 0.08

// fbTolerance returns the position-match tolerance for a given font size,
// falling back to a small fixed value for degenerate (zero/negative) sizes.
func fbTolerance(fontSize float64) float64 {
	tol := fontSize * fauxBoldXYTolerance
	if tol <= 0 {
		return 0.5
	}
	return tol
}

// textBlockRecord is one already-kept BT...ET block's reconstructed text and
// position, kept for comparison against later blocks on the same page.
type textBlockRecord struct {
	text     string
	x, y     float64
	fontSize float64
}

// isDuplicateBlock reports whether (text, x, y, fontSize) matches an
// already-kept block closely enough to be considered a redrawn repeat
// rather than distinct content, and if so records nothing (the caller is
// expected to discard the candidate). Otherwise the candidate is appended
// to kept and false is returned.
//
// Linear scan against blocks kept so far on this page — text objects per
// page number in the hundreds to low thousands even for the clip-reveal
// pattern this targets (one BT...ET per redrawn pass, not per glyph), so
// this stays cheap without needing a spatial index.
func isDuplicateBlock(kept *[]textBlockRecord, text string, x, y, fontSize float64) bool {
	if text == "" {
		return false
	}
	tol := fbTolerance(fontSize)
	for i := len(*kept) - 1; i >= 0; i-- {
		k := (*kept)[i]
		if k.fontSize != fontSize {
			continue
		}
		if math.Abs(k.x-x) > tol || math.Abs(k.y-y) > tol {
			continue
		}
		if k.text == text {
			return true
		}
	}
	*kept = append(*kept, textBlockRecord{text: text, x: x, y: y, fontSize: fontSize})
	return false
}

// finishTextBlock closes out the BT...ET block that began at the extractor's
// recorded blockStart* indices, deciding whether it's a duplicate of an
// already-kept block on this page and, if so, rolling back everything the
// block contributed to spans/meta/arena. Safe to call even if the block
// contributed nothing (e.g. a BT...ET with no text-showing operators).
//
// Called from the "ET" dispatch case, from "BT" (to close an abandoned
// block before a malformed nested BT starts a new one), and from the
// top-level EOF/error path (to close a block left open by a truncated or
// malformed content stream) — every path that can end a block, so a
// duplicate is never accidentally left in place just because the stream
// didn't end with a clean ET.
func (e *extractor) finishTextBlock() {
	e.endGlyphContext()
	if e.streaming {
		newMeta := e.meta[e.blockStartMeta:]
		if len(newMeta) == 0 {
			return
		}
		first := newMeta[0]
		blockBytes := e.arena[e.blockStartArena:]
		if isDuplicateBlock(&e.keptBlocks, string(blockBytes), first.x, first.y, first.fontSize) {
			e.arena = e.arena[:e.blockStartArena]
			e.meta = e.meta[:e.blockStartMeta]
		}
		return
	}

	newSpans := e.spans[e.blockStartSpan:]
	if len(newSpans) == 0 {
		return
	}
	first := newSpans[0]
	var b strings.Builder
	for _, sp := range newSpans {
		b.WriteString(sp.Text)
	}
	blockText := b.String()
	if isDuplicateBlock(&e.keptBlocks, blockText, first.X, first.Y, first.FontSize) {
		e.spans = e.spans[:e.blockStartSpan]
	}
}

// startTextBlock records the current spans/meta/arena lengths as the start
// of a new BT...ET block, so finishTextBlock knows what range to inspect or
// roll back. If a block was already open (malformed nested BT, or a stray
// BT with no preceding ET), the abandoned block is finished first using
// whatever it accumulated so far — mirroring what an implicit ET would do.
func (e *extractor) startTextBlock() {
	if e.inText {
		e.finishTextBlock()
	}
	e.blockStartSpan = len(e.spans)
	e.blockStartMeta = len(e.meta)
	e.blockStartArena = len(e.arena)
}

// ─── Multi-column detection (untagged/unmarked content only) ──────────────────
//
// A single global sort by (Y desc, X asc) — the strategy writeAssembledSpans
// and writeAssembledArena otherwise use unconditionally — implicitly assumes
// a single reading column. It breaks down for genuine multi-column layouts
// (e.g. a two-column article): two spans that happen to share a Y
// coordinate purely because they're at the top of two different columns get
// joined onto the same output line, and as the columns' paragraph lengths
// diverge down the page, the sort interleaves lines from column 1 and
// column 2 in a way that matches neither column's actual reading order.
//
// This can't be fixed by tuning the sort's tie-breaking: whether "same Y"
// should mean "join these" (true for a table row) or "these are unrelated"
// (true for two side-by-side columns) depends on page structure that isn't
// present in a single sort key. So instead, before falling back to the
// global sort, both assembly paths first try to detect persistent vertical
// whitespace gutters — X-ranges with essentially no text crossing them
// across most of the rows on the page — and if found, assemble the page
// column-by-column (each column read fully top-to-bottom) instead.
//
// A row whose spans straddle a detected gutter (its content touches more
// than one column band) is treated as a page-wide interruption — typically
// a title, running header, or a figure/caption spanning the full width —
// and forces a flush of everything accumulated for every column so far,
// mirroring how such elements are read in practice: finish the columns down
// to that point, read the interruption, then start a fresh column section
// below it. A large vertical gap followed by a narrow label beside a wide
// text block also starts a new section. This keeps the cells of a separated
// entry together while columns of comparable width retain their reading order.
//
// This heuristic handles straight columns and separate entries. Dense tables
// and interruptions confined to one column can still be ambiguous.
//
// Detection runs once per page (inside writeAssembledSpans/
// writeAssembledArena, only when preserveOrder is false — marked-content
// PDFs already have a trustworthy reading order and skip this entirely) and
// costs an extra O(rows × bucketed-page-width) pass; on the common
// single-column page it correctly finds no gutters and falls straight back
// to the existing global-sort behavior with no output change.

const (
	// minRowsForColumnDetection is the minimum number of text rows a page
	// needs before column detection is attempted at all. Below this, there
	// isn't enough data to distinguish a real recurring gutter from
	// coincidental whitespace, and the risk of a false positive (splitting
	// a short, genuinely single-column page into bogus "columns") outweighs
	// any benefit.
	minRowsForColumnDetection = 8

	// gutterEmptyThreshold is how empty (as a fraction of content rows) an
	// X-bucket must be to count as part of a gutter. 0.80 tolerates the
	// cross-column headings, headers, and footers that occasionally span a
	// gutter in two-column layouts — these typically affect well under a
	// fifth of rows — while still requiring the large majority of rows to
	// respect the column boundary.
	gutterEmptyThreshold = 0.80

	// minGutterWidthFactor sets the minimum accepted gutter width as a
	// multiple of average font size. The existing inter-word gap
	// threshold used elsewhere in assembly (see assembleSpansTo) is 0.15 ×
	// font size; 1.5 is a full order of magnitude larger, so an ordinary
	// word space — or even an unusually wide one — can never be mistaken
	// for a column gutter.
	minGutterWidthFactor = 1.5

	// maxDetectedGutters caps how many gutters a page may have before
	// detection is discarded as unreliable and the page falls back to the
	// single global sort. Real body-text layouts essentially never exceed
	// 3-4 columns; finding more than that is a much stronger signal of
	// noise (e.g. a dense, irregularly-spaced page) than of a genuine
	// many-column layout, and guessing wrong there is worse than not
	// guessing at all.
	maxDetectedGutters = 4

	// maxGutterBuckets bounds the X-axis bucket count regardless of page
	// width or font size, so a pathological input (extremely wide custom
	// page size, or a tiny font producing a tiny bucket width) can't force
	// an unbounded coveredRows/rowCovered allocation.
	maxGutterBuckets = 2000
)

// rowSpans is the minimal per-row information detectColumnGutters and
// rowIsFullWidth need: the start/end X of every span in one Y-clustered
// row. It's deliberately decoupled from whether the underlying data is
// TextSpan or spanMeta, so the column-detection math is written exactly
// once and shared by both the non-streaming and streaming assembly paths,
// the same way the rest of this file keeps streaming/non-streaming logic
// in lock-step rather than letting the two drift apart.
type rowSpans struct {
	xs    []float64
	endXs []float64
}

func rowSpansFromTextSpans(spans []TextSpan) rowSpans {
	r := rowSpans{xs: make([]float64, len(spans)), endXs: make([]float64, len(spans))}
	for i, sp := range spans {
		r.xs[i] = sp.X
		r.endXs[i] = spanEndX(sp)
	}
	return r
}

// spanEndX mirrors assembleSpansTo's own EndX-or-estimate fallback, kept as
// a separate copy (rather than refactoring assembleSpansTo to call it) to
// avoid any risk of changing that already-working function's behavior.
func spanEndX(sp TextSpan) float64 {
	if sp.EndX != 0 || sp.EndY != 0 {
		return sp.EndX
	}
	return sp.X + estimateWidth(sp)
}

func rowSpansFromMeta(arena []byte, meta []spanMeta) rowSpans {
	r := rowSpans{xs: make([]float64, len(meta)), endXs: make([]float64, len(meta))}
	for i, m := range meta {
		r.xs[i] = m.x
		r.endXs[i] = metaEndX(arena, m)
	}
	return r
}

// metaEndX mirrors writeArenaSpans' own EndX-or-estimate fallback; kept
// separate for the same reason as spanEndX above.
func metaEndX(arena []byte, m spanMeta) float64 {
	if m.endX != 0 || m.endY != 0 {
		return m.endX
	}
	n := utf8.RuneCount(arena[m.start : m.start+m.length])
	return m.x + float64(n)*m.fontSize*0.5
}

// colGutter is one detected interior vertical whitespace gap, in user-space
// X coordinates.
type colGutter struct {
	lo, hi float64
}

// detectColumnGutters looks for persistent vertical whitespace gutters
// across rows and returns them left to right, or nil if the page looks
// single-column — which is both the common case and the safe default
// whenever detection is inconclusive, so callers can unconditionally fall
// back to the existing single-pass assembly whenever this returns nil.
func detectColumnGutters(rows []rowSpans, pageMinX, pageMaxX, avgFontSize float64) []colGutter {
	if len(rows) < minRowsForColumnDetection || pageMaxX <= pageMinX {
		return nil
	}

	xBucket := avgFontSize * 0.5
	if xBucket <= 0 {
		xBucket = 3.0
	}
	numBuckets := int((pageMaxX-pageMinX)/xBucket) + 1
	if numBuckets > maxGutterBuckets {
		xBucket = (pageMaxX - pageMinX) / float64(maxGutterBuckets)
		numBuckets = maxGutterBuckets
	}
	if numBuckets < 1 {
		return nil
	}

	// coveredRows[b] counts how many rows have at least one span touching
	// bucket b. rowCovered is per-row scratch, reset and reused across
	// rows rather than reallocated, so a row with several spans touching
	// the same bucket only contributes 1 to coveredRows[b], not one per
	// span.
	coveredRows := make([]int, numBuckets)
	rowCovered := make([]bool, numBuckets)

	for _, row := range rows {
		for i := range rowCovered {
			rowCovered[i] = false
		}
		for i, x := range row.xs {
			loB := bucketOf(x, pageMinX, xBucket, numBuckets)
			hiB := bucketOf(row.endXs[i], pageMinX, xBucket, numBuckets)
			for b := loB; b <= hiB; b++ {
				rowCovered[b] = true
			}
		}
		for b, covered := range rowCovered {
			if covered {
				coveredRows[b]++
			}
		}
	}

	total := len(rows)
	minGutterWidth := avgFontSize * minGutterWidthFactor
	if minGutterWidth <= 0 {
		minGutterWidth = 6.0
	}

	// A qualifying bucket is empty in at least gutterEmptyThreshold of all
	// rows. Buckets 0 and numBuckets-1 are excluded: pageMinX/pageMaxX are
	// derived from the true extremes of actual span ink, so the outermost
	// buckets are the page's own content margin, not an interior gutter.
	qualifies := make([]bool, numBuckets)
	for b := 0; b < numBuckets; b++ {
		score := 1.0 - float64(coveredRows[b])/float64(total)
		qualifies[b] = score >= gutterEmptyThreshold && b != 0 && b != numBuckets-1
	}

	var gutters []colGutter
	for b := 0; b < numBuckets; {
		if !qualifies[b] {
			b++
			continue
		}
		start := b
		for b < numBuckets && qualifies[b] {
			b++
		}
		lo := pageMinX + float64(start)*xBucket
		hi := pageMinX + float64(b)*xBucket
		if hi-lo >= minGutterWidth {
			gutters = append(gutters, colGutter{lo: lo, hi: hi})
		}
	}

	if len(gutters) == 0 || len(gutters) > maxDetectedGutters {
		return nil
	}
	return gutters
}

func bucketOf(x, pageMinX, xBucket float64, numBuckets int) int {
	b := int((x - pageMinX) / xBucket)
	if b < 0 {
		b = 0
	}
	if b >= numBuckets {
		b = numBuckets - 1
	}
	return b
}

// gutterMidpoints converts detected gutters into sorted column-band
// boundary X-coordinates for use with bandIndex — one boundary per gutter,
// at its midpoint, so a span needs to cross fully past the middle of a
// gutter (not just touch its edge) to be considered part of the next
// column.
func gutterMidpoints(gutters []colGutter) []float64 {
	bounds := make([]float64, len(gutters))
	for i, g := range gutters {
		bounds[i] = (g.lo + g.hi) / 2
	}
	return bounds
}

// bandIndex returns which column band (0-based, left to right) x falls
// into, given sorted gutter-midpoint boundaries.
func bandIndex(bounds []float64, x float64) int {
	i := 0
	for i < len(bounds) && x >= bounds[i] {
		i++
	}
	return i
}

// rowIsFullWidth reports whether row's spans touch more than one column
// band — meaning the row crosses a detected gutter and should be treated
// as a page-wide interruption rather than attributed to a single column.
// When it isn't full-width, band is the single column index all of the
// row's spans belong to (classified by each span's own start X only, so a
// single long span whose estimated end merely extends past a gutter — but
// which starts well inside one column — is still attributed entirely to
// that column, a deliberate simplification: see this section's opening
// comment for the layouts it doesn't handle).
//
// A row is "full width" — i.e. a page-wide interruption such as a header,
// footer, or cross-column heading — in either of these cases:
//
//  1. It spans nearly the full page width (from within ~2×avgFontSize of
//     pageMinX to within ~2×avgFontSize of pageMaxX). Internal gaps don't
//     matter; the row is a single line that happens to have wide spacing
//     (e.g. a header with a centered page number).
//
//  2. Its spans form a continuous line across column bands (no gap larger
//     than avgFontSize between the last span of one band and the first
//     span of the next). This catches cross-column headings that don't
//     span the full page width but flow continuously from one column to
//     the next.
//
// If neither applies and the row has spans in different bands separated by
// a significant gap, they are separate column text lines drawn at the same
// Y (e.g. a two-column page where column 1 has a name and column 2 has a
// question on the same line), and the row is attributed to the band of its
// leftmost span. E.g. https://dserver.bundestag.de/btd/16/077/1607707.pdf
func rowIsFullWidth(row rowSpans, bounds []float64, pageMinX, pageMaxX, avgFontSize float64) (fullWidth bool, band int) {
	if len(row.xs) == 0 {
		return false, 0
	}
	band = bandIndex(bounds, row.xs[0])

	// Case 1: the row spans nearly the full page width — a header, footer,
	// or cross-column heading that happens to have internal gaps.
	fullWidthTol := avgFontSize * 2
	if row.xs[0] <= pageMinX+fullWidthTol && row.endXs[len(row.endXs)-1] >= pageMaxX-fullWidthTol {
		return true, 0
	}

	// Case 2: spans form a continuous line across bands. A significant gap
	// between band-crossing spans means they are separate column lines at
	// the same Y, not a page-wide interruption.
	prevEndX := row.endXs[0]
	for i := 1; i < len(row.xs); i++ {
		x := row.xs[i]
		if bandIndex(bounds, x) != band {
			if x-prevEndX > avgFontSize {
				return false, band
			}
			return true, 0
		}
		prevEndX = row.endXs[i]
	}
	return false, band
}

// startsColumnEntry looks for a vertically separated entry with a narrow
// label on the left and a wider description starting alongside it. Requiring
// both the vertical gap and the width difference preserves ordinary column
// flow, including aligned paragraph breaks in columns of similar width.
func startsColumnEntry(row rowSpans, bounds []float64, gapY, avgFontSize float64) bool {
	if len(row.xs) < 2 || gapY < 3*avgFontSize {
		return false
	}
	leftStart := row.xs[0]
	leftEnd := row.endXs[0]
	leftBand := bandIndex(bounds, leftStart)
	for i, x := range row.xs[1:] {
		if bandIndex(bounds, x) != leftBand && x-leftEnd > avgFontSize {
			leftWidth := leftEnd - leftStart
			rightWidth := row.endXs[len(row.endXs)-1] - x
			return leftWidth >= avgFontSize && rightWidth >= 2*leftWidth
		}
		leftEnd = max(leftEnd, row.endXs[i+1])
	}
	return false
}

// splitRowRanges partitions n Y-then-X sorted items into contiguous row
// index ranges, using yAt(i) to read each item's Y and the same
// Y-proximity rule assembleSpansTo/writeArenaSpans use for their own line
// breaks (only the row's starting Y is compared, not the immediately
// preceding item's — matching those functions' prevY behavior exactly) so
// the rows this produces always line up with the line breaks those
// functions would insert over the same sorted slice. Shared between the
// TextSpan and spanMeta assembly paths via the yAt closure, so the
// row-grouping logic itself exists in exactly one place.
func splitRowRanges(n int, yAt func(int) float64, lineThresh float64) [][2]int {
	if n == 0 {
		return nil
	}
	rows := make([][2]int, 0, 8)
	start := 0
	rowY := yAt(0)
	for i := 1; i < n; i++ {
		if math.Abs(yAt(i)-rowY) > lineThresh {
			rows = append(rows, [2]int{start, i})
			start = i
			rowY = yAt(i)
		}
	}
	rows = append(rows, [2]int{start, n})
	return rows
}

// assembleColumnsSpans attempts multi-column-aware assembly of an already
// Y-then-X sorted, row-partitioned slice of spans: it detects persistent
// vertical gutters and, if found, writes each column's rows fully (in row
// order within that column) before moving to the next column, flushing all
// columns whenever a full-width row interrupts them. Returns false (having
// written nothing) if no reliable column structure is found, so the caller
// falls back to assembleSpansTo on the whole sorted slice.
func assembleColumnsSpans(buf *bytes.Buffer, sorted []TextSpan, rowRanges [][2]int, lineThresh float64) bool {
	if len(rowRanges) < minRowsForColumnDetection {
		return false
	}

	// lineThresh == averageFontSize(sorted) * 0.5, so this recovers the
	// average without a second full pass over the spans.
	avgFontSize := lineThresh * 2
	pageMinX, pageMaxX := math.Inf(1), math.Inf(-1)
	rows := make([]rowSpans, len(rowRanges))
	for i, rr := range rowRanges {
		row := rowSpansFromTextSpans(sorted[rr[0]:rr[1]])
		rows[i] = row
		for j, x := range row.xs {
			if x < pageMinX {
				pageMinX = x
			}
			if row.endXs[j] > pageMaxX {
				pageMaxX = row.endXs[j]
			}
		}
	}

	gutters := detectColumnGutters(rows, pageMinX, pageMaxX, avgFontSize)
	if len(gutters) == 0 {
		return false
	}
	bounds := gutterMidpoints(gutters)
	numCols := len(bounds) + 1

	colBuf := make([][]TextSpan, numCols)
	needSep := false
	emit := func(block []TextSpan) {
		if len(block) == 0 {
			return
		}
		if needSep {
			buf.WriteByte('\n')
		}
		assembleSpansTo(buf, block, lineThresh)
		needSep = true
	}
	flush := func() {
		for c := 0; c < numCols; c++ {
			emit(colBuf[c])
			colBuf[c] = nil
		}
	}

	for i, rr := range rowRanges {
		row := rows[i]
		rowSlice := sorted[rr[0]:rr[1]]
		full, _ := rowIsFullWidth(row, bounds, pageMinX, pageMaxX, avgFontSize)
		if full {
			flush()
			emit(rowSlice)
			continue
		}
		if i > 0 && startsColumnEntry(row, bounds, sorted[rowRanges[i-1][0]].Y-rowSlice[0].Y, avgFontSize) {
			flush()
		}
		// Split the row into per-column groups at large gaps between
		// spans. A non-full-width row may still contain spans from
		// multiple columns (e.g. a two-column page where column 1 has a
		// name and column 2 has a question on the same line). Splitting
		// at gaps larger than avgFontSize sends each column's text to
		// its own buffer for column-by-column assembly.
		groupStart := 0
		for j := 1; j <= len(row.xs); j++ {
			if j == len(row.xs) || row.xs[j]-row.endXs[j-1] > avgFontSize {
				group := rowSlice[groupStart:j]
				if len(group) > 0 {
					gBand := bandIndex(bounds, row.xs[groupStart])
					colBuf[gBand] = append(colBuf[gBand], group...)
				}
				groupStart = j
			}
		}
	}
	flush()
	return true
}

// assembleColumnsArena is assembleColumnsSpans' streaming-mode counterpart,
// identical in structure but operating on spanMeta/arena instead of
// TextSpan. Kept in careful lock-step with assembleColumnsSpans for the
// same reason as every other streaming/non-streaming pair in this file.
func assembleColumnsArena(buf *bytes.Buffer, arena []byte, sorted []spanMeta, rowRanges [][2]int, lineThresh float64) bool {
	if len(rowRanges) < minRowsForColumnDetection {
		return false
	}

	avgFontSize := lineThresh * 2
	pageMinX, pageMaxX := math.Inf(1), math.Inf(-1)
	rows := make([]rowSpans, len(rowRanges))
	for i, rr := range rowRanges {
		row := rowSpansFromMeta(arena, sorted[rr[0]:rr[1]])
		rows[i] = row
		for j, x := range row.xs {
			if x < pageMinX {
				pageMinX = x
			}
			if row.endXs[j] > pageMaxX {
				pageMaxX = row.endXs[j]
			}
		}
	}

	gutters := detectColumnGutters(rows, pageMinX, pageMaxX, avgFontSize)
	if len(gutters) == 0 {
		return false
	}
	bounds := gutterMidpoints(gutters)
	numCols := len(bounds) + 1

	colBuf := make([][]spanMeta, numCols)
	needSep := false
	emit := func(block []spanMeta) {
		if len(block) == 0 {
			return
		}
		if needSep {
			buf.WriteByte('\n')
		}
		writeArenaSpans(buf, arena, block, lineThresh)
		needSep = true
	}
	flush := func() {
		for c := 0; c < numCols; c++ {
			emit(colBuf[c])
			colBuf[c] = nil
		}
	}

	for i, rr := range rowRanges {
		row := rows[i]
		rowSlice := sorted[rr[0]:rr[1]]
		full, _ := rowIsFullWidth(row, bounds, pageMinX, pageMaxX, avgFontSize)
		if full {
			flush()
			emit(rowSlice)
			continue
		}
		if i > 0 && startsColumnEntry(row, bounds, sorted[rowRanges[i-1][0]].y-rowSlice[0].y, avgFontSize) {
			flush()
		}
		// Split the row into per-column groups at large gaps between
		// spans. A non-full-width row may still contain spans from
		// multiple columns (e.g. a two-column page where column 1 has a
		// name and column 2 has a question on the same line). Splitting
		// at gaps larger than avgFontSize sends each column's text to
		// its own buffer for column-by-column assembly.
		groupStart := 0
		for j := 1; j <= len(row.xs); j++ {
			if j == len(row.xs) || row.xs[j]-row.endXs[j-1] > avgFontSize {
				group := rowSlice[groupStart:j]
				if len(group) > 0 {
					gBand := bandIndex(bounds, row.xs[groupStart])
					colBuf[gBand] = append(colBuf[gBand], group...)
				}
				groupStart = j
			}
		}
	}
	flush()
	return true
}

// ─── Structure tree ordering ───────────────────────────────────────────────────
//
// A PDF's structure tree (/StructTreeRoot) exists specifically to encode
// logical reading order independent of visual position — that's its whole
// purpose for accessibility tooling (screen readers, etc.). When a page is
// covered by the tree (StructTreeCoversPage), the sequence in which its
// Marked Content References are encountered while walking the tree (see
// BuildMCIDOrder in tagged.go) is a more authoritative ordering signal than
// either visual position or content-stream order — it's the one thing in
// this whole ordering scheme that was actually put there by someone (or
// some tool) deliberately describing "read this content in this sequence."
//
// Applying it: every span/spanMeta is tagged at emission time (see
// TextSpan.mcid/spanMeta.mcid) with the MCID of its innermost enclosing
// marked-content frame, or -1 if none. structTreeRanks turns that into a
// per-item sort rank via BuildMCIDOrder's mcid→rank map, and — since not
// every span is necessarily inside an MCID-bearing frame even on an
// otherwise well-tagged page (untagged interstitial content, artifacts,
// content drawn outside any BDC/EMC at all) — any span without a
// resolvable rank inherits the most recently seen rank in original
// (content-stream) order, so it's slotted in right next to whatever tagged
// content it was drawn nearest to, rather than collapsed to the start or
// end of the page. Spans sharing a rank (multiple runs under one
// paragraph-level MCID, or several carried-forward untagged spans in a
// row) keep their original relative content-stream order as a stable
// tie-break.
//
// This applies only to the ORDER spans are read in; assembleSpansTo/
// writeArenaSpans still do the line-break/word-gap work exactly as before,
// operating on whatever order they're handed — so once spans are placed
// into structure-tree order, correct line/paragraph rendering follows for
// free from the existing assembly logic.

// structTreeRanks computes each item's sort rank given mcidAt(i) — the
// item's own mcid, or -1 if none — and mcidOrder, the page's mcid→rank map
// from BuildMCIDOrder. Shared by the TextSpan and spanMeta paths.
func structTreeRanks(n int, mcidAt func(i int) int, mcidOrder map[int]int) []int {
	ranks := make([]int, n)
	lastRank := -1
	for i := 0; i < n; i++ {
		if mcid := mcidAt(i); mcid >= 0 {
			if r, ok := mcidOrder[mcid]; ok {
				lastRank = r
			}
		}
		ranks[i] = lastRank
	}
	return ranks
}

// structTreeOrderIndex returns a permutation of [0,n) sorted by (rank
// ascending, original index ascending) — the order structure-tree-covered
// pages use in place of visual sort or content-stream order.
func structTreeOrderIndex(ranks []int) []int {
	idx := make([]int, len(ranks))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		if ranks[idx[a]] != ranks[idx[b]] {
			return ranks[idx[a]] < ranks[idx[b]]
		}
		return idx[a] < idx[b]
	})
	return idx
}

// orderSpansByStructTree returns a new slice with spans reordered into
// structure-tree order. mcidOrder must be non-empty (callers check this via
// BuildMCIDOrder's nil-if-nothing-resolves return before calling).
func orderSpansByStructTree(spans []TextSpan, mcidOrder map[int]int) []TextSpan {
	if len(spans) < 2 {
		return spans
	}
	ranks := structTreeRanks(len(spans), func(i int) int { return spans[i].mcid }, mcidOrder)
	idx := structTreeOrderIndex(ranks)
	ordered := make([]TextSpan, len(spans))
	for i, ix := range idx {
		ordered[i] = spans[ix]
		if ordered[i].discretionary && !adjacentInSource(idx, i) {
			ordered[i].discretionary = false
		}
	}
	return ordered
}

// orderMetaByStructTree is orderSpansByStructTree's streaming-mode
// counterpart, operating on spanMeta instead of TextSpan. Unlike
// orderSpansByStructTree, it reorders meta IN PLACE (via a small temporary
// scratch slice, then copied back) rather than returning a freshly
// allocated slice: meta's backing array is one of ExtractString/WriteText's
// pooled buffers (see stream.go's pools doc comment), reused across pages,
// and returning a new slice here would silently replace that pool entry
// with a one-off allocation on every struct-tree-ordered page — quietly
// defeating the pooling for exactly the documents (well-tagged, often
// large government/institutional PDFs) most likely to benefit from it.
func orderMetaByStructTree(meta []spanMeta, mcidOrder map[int]int) []spanMeta {
	if len(meta) < 2 {
		return meta
	}
	ranks := structTreeRanks(len(meta), func(i int) int { return meta[i].mcid }, mcidOrder)
	idx := structTreeOrderIndex(ranks)
	reordered := make([]spanMeta, len(meta))
	for i, ix := range idx {
		reordered[i] = meta[ix]
		if reordered[i].discretionary && !adjacentInSource(idx, i) {
			reordered[i].discretionary = false
		}
	}
	copy(meta, reordered)
	return meta
}

// visualOrder returns indices into n items in visual reading order: rows from
// the top of the page down, spans left-to-right within each row.
//
// Row membership is decided by a first pass sorted strictly by Y, using the
// same "within lineThresh of the row's first Y" rule as splitRowRanges. Only
// then are spans sorted by X inside each row. Sorting Y and X together with a
// tolerance-based comparator would not define a strict weak ordering (A~B,
// B~C but A<C is possible), which sort.Slice requires and which can otherwise
// produce cyclic, implementation-dependent output.
func visualOrder(n int, yAt, xAt func(int) float64, lineThresh float64) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	if n == 0 {
		return idx
	}

	sort.Slice(idx, func(i, j int) bool {
		a, b := idx[i], idx[j]
		if ay, by := yAt(a), yAt(b); ay != by {
			return ay > by
		}
		return xAt(a) < xAt(b)
	})

	start := 0
	rowY := yAt(idx[0])
	for end := 1; end <= n; end++ {
		if end < n {
			y := yAt(idx[end])
			if !math.IsNaN(y) && math.Abs(y-rowY) <= lineThresh {
				continue
			}
		}
		seg := idx[start:end]
		sort.Slice(seg, func(i, j int) bool {
			a, b := seg[i], seg[j]
			if ax, bx := xAt(a), xAt(b); ax != bx {
				return ax < bx
			}
			return yAt(a) > yAt(b)
		})
		if end < n {
			start = end
			rowY = yAt(idx[end])
		}
	}
	return idx
}

// spansToString assembles a slice of TextSpans into a readable string using a
// fresh (unpooled) buffer. This is the signature used by tests and by the
// public SpansToString wrapper, where a *pools is not naturally available.
// For the hot path (Page.ExtractString), see spansToStringPooled.
//
// When preserveOrder is false (the default for untagged PDFs), spans are
// first sorted into visual order — Y descending (top of page first), then
// X ascending — so that content laid out across multiple columns or in
// non-sequential draw order is reassembled in the correct reading sequence.
// If the page shows a persistent multi-column structure, assembly further
// splits into per-column, top-to-bottom blocks instead of using the sorted
// order directly — see the "Multi-column detection" section above.
//
// When preserveOrder is true (used for marked-content PDFs without a
// structure tree), the sort is skipped entirely: the content stream itself
// already encodes logical reading order through its BDC/EMC sequence, and
// sorting by position would incorrectly interleave multi-column text,
// sidebars, footnotes, and other non-rectangular layout regions.
//
// In both modes, line breaks are inserted whenever the Y coordinate shifts
// by more than half the average font size, and word spaces are inserted
// wherever the gap between EndX of one span and X of the next exceeds ~15%
// of the font size (i.e. the runs are genuinely separated in the source,
// not just consecutive Tj calls from the same word). Runs of ASCII spaces in
// the source are collapsed to a single space, and whitespace-only spans that
// merely overprint an adjacent run are dropped — see writeSpanText and
// coveredByPreviousSpan.
func spansToString(spans []TextSpan, preserveOrder bool) string {
	if len(spans) == 0 {
		return ""
	}
	var buf bytes.Buffer
	writeAssembledSpans(&buf, spans, preserveOrder)
	return buf.String()
}

// writeAssembledSpans is the shared core used by both spansToString (which
// needs a materialized string) and Page.WriteText (which streams straight to
// an io.Writer without ever materializing a page-sized string). Keeping the
// line-break/word-gap logic in exactly one place means the two call paths
// can never silently diverge in output.
func writeAssembledSpans(buf *bytes.Buffer, spans []TextSpan, preserveOrder bool) {
	if len(spans) == 0 {
		return
	}
	lineThresh := averageFontSize(spans) * 0.5

	if preserveOrder {
		assembleSpansTo(buf, spans, lineThresh)
		return
	}

	sorted := make([]TextSpan, len(spans))
	for dst, src := range visualOrder(len(spans),
		func(i int) float64 { return spans[i].Y },
		func(i int) float64 { return spans[i].X }, lineThresh) {
		sorted[dst] = spans[src]
	}

	rowRanges := splitRowRanges(len(sorted), func(i int) float64 { return sorted[i].Y }, lineThresh)
	if assembleColumnsSpans(buf, sorted, rowRanges, lineThresh) {
		return
	}
	assembleSpansTo(buf, sorted, lineThresh)
}

// assembleSpansTo writes an already-ordered slice of spans into buf,
// inserting '\n' on significant Y changes and ' ' on genuine inter-word gaps.
// Runs of ASCII spaces in the source text are collapsed to a single space; see
// writeSpanText for why that is necessary.
func assembleSpansTo(buf *bytes.Buffer, spans []TextSpan, lineThresh float64) {
	prevY := spans[0].Y
	prevEndX := math.Inf(-1)
	prevStartX := math.Inf(1)
	prevNonSpace := false
	lastSpace := false

	joinNext := false
	for i, sp := range spans {
		newLine := math.Abs(sp.Y-prevY) > lineThresh
		if coveredByPreviousSpan(sp.X, sp.EndX, sp.FontSize, sp.Text, newLine, prevNonSpace, prevStartX, prevEndX) {
			continue
		}
		if newLine {
			if !joinNext {
				buf.WriteByte('\n')
			}
			lastSpace = false
			prevY = sp.Y
		} else if prevEndX != math.Inf(-1) {
			gap := sp.X - prevEndX
			if gap > sp.FontSize*0.15 && !lastSpace {
				buf.WriteByte(' ')
				lastSpace = true
			}
		}
		joinNext = false
		if sp.discretionary && !newLine && i > 0 && i+1 < len(spans) {
			next := spans[i+1]
			first, _ := utf8.DecodeRuneInString(next.Text)
			joinNext = math.Abs(next.Y-prevY) > lineThresh &&
				softHyphenWrap(buf.Bytes(), sp.EndX, sp.Y, sp.FontSize, next.X, next.Y, next.FontSize, first)
		}
		if !joinNext {
			writeSpanText(buf, sp.Text, &lastSpace)
		}
		prevStartX = sp.X
		prevNonSpace = !isASCIIWhitespaceOnly(sp.Text)
		if sp.EndX != 0 || sp.EndY != 0 {
			prevEndX = sp.EndX
		} else {
			prevEndX = sp.X + estimateWidth(sp)
		}
	}
}

// coveredByPreviousSpan reports whether sp is a whitespace-only span lying
// entirely inside the previous span's advance box on the same line. Such
// spans are overprinted duplicates: PDF producers frequently draw a word
// space twice, once inside a text run and again as a separate (often
// invisible) space glyph at exactly the same position. Because structure-tree
// ordering can place that standalone space after the whole visible run — even
// when the whitespace it duplicates is in the middle of the run — writing it
// would split a word (e.g. "kön" + duplicate space + "nen"). The visible run
// already carries the whitespace, so the duplicate contributes nothing.
//
// Containment is deliberately strict: a genuine standalone word space starts
// at the previous run's EndX and extends past it, so it is not covered. Only
// the small tolerance below allows for font-metric rounding.
func coveredByPreviousSpan(x, endX, fontSize float64, text string, newLine, prevNonSpace bool, prevStartX, prevEndX float64) bool {
	if newLine || !prevNonSpace || endX <= 0 || prevEndX == math.Inf(-1) {
		return false
	}
	if !isASCIIWhitespaceOnly(text) {
		return false
	}
	tol := fontSize * 0.05
	if tol < 0.1 {
		tol = 0.1
	}
	return x >= prevStartX-tol && endX <= prevEndX+tol
}

// coveredByPreviousSpanBytes is coveredByPreviousSpan's arena-slice
// counterpart, used by writeArenaSpans.
func coveredByPreviousSpanBytes(x, endX, fontSize float64, text []byte, newLine, prevNonSpace bool, prevStartX, prevEndX float64) bool {
	if newLine || !prevNonSpace || endX <= 0 || prevEndX == math.Inf(-1) {
		return false
	}
	if !isASCIIWhitespaceOnlyBytes(text) {
		return false
	}
	tol := fontSize * 0.05
	if tol < 0.1 {
		tol = 0.1
	}
	return x >= prevStartX-tol && endX <= prevEndX+tol
}

// isASCIIWhitespaceOnly reports whether s consists solely of ASCII whitespace
// (possibly empty). Non-breaking and other Unicode spaces are treated as
// content, not as collapsible layout whitespace.
func isASCIIWhitespaceOnly(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\v', '\f', '\r':
		default:
			return false
		}
	}
	return true
}

// isASCIIWhitespaceOnlyBytes is isASCIIWhitespaceOnly's []byte counterpart for
// the arena/meta streaming path.
func isASCIIWhitespaceOnlyBytes(s []byte) bool {
	for _, c := range s {
		switch c {
		case ' ', '\t', '\n', '\v', '\f', '\r':
		default:
			return false
		}
	}
	return true
}

// writeSpanText writes s to buf, collapsing each run of ASCII spaces to a
// single space. lastSpace tracks whether the last byte written (by this
// helper or by the caller's gap/newline logic) was a space.
//
// PDF producers routinely draw the same word space more than once — often
// once as part of a text run and again as a separate, sometimes invisible,
// space glyph at the same position, or as separate MCID-tagged chunks. Visual
// renderers show only one space, and PDFium's text extraction normalizes such
// runs as well (verified against a minimal PDF: "a  b" extracts as "a b").
// Without this, duplicated spaces surface as visible "  " in extracted text.
func writeSpanText(buf *bytes.Buffer, s string, lastSpace *bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' {
			if *lastSpace {
				continue
			}
			*lastSpace = true
		} else {
			*lastSpace = false
		}
		buf.WriteByte(c)
	}
}

// writeSpanTextBytes is writeSpanText's arena-slice counterpart, used by
// writeArenaSpans to avoid materializing a string per span.
func writeSpanTextBytes(buf *bytes.Buffer, s []byte, lastSpace *bool) {
	for _, c := range s {
		if c == ' ' {
			if *lastSpace {
				continue
			}
			*lastSpace = true
		} else {
			*lastSpace = false
		}
		buf.WriteByte(c)
	}
}

// writeAssembledArena is writeAssembledSpans' streaming-mode counterpart: it
// applies the identical line-break/word-gap assembly logic, but reads each
// span's text as a slice of the shared arena (arena[m.start:m.start+m.length])
// instead of an independent string, and writes bytes straight to buf with no
// intermediate per-span string ever created.
//
// Keeping this logic in careful lock-step with assembleSpansTo (same
// threshold formula, same gap comparison, same fallback width estimate) is
// what TestWriteTextMatchesExtractString and TestStreamingMatchesNonStreaming
// guard against drifting apart.
func writeAssembledArena(buf *bytes.Buffer, arena []byte, meta []spanMeta, preserveOrder bool) {
	if len(meta) == 0 {
		return
	}
	lineThresh := averageFontSizeMeta(meta) * 0.5

	if preserveOrder {
		writeArenaSpans(buf, arena, meta, lineThresh)
		return
	}

	sorted := make([]spanMeta, len(meta))
	for dst, src := range visualOrder(len(meta),
		func(i int) float64 { return meta[i].y },
		func(i int) float64 { return meta[i].x }, lineThresh) {
		sorted[dst] = meta[src]
	}

	rowRanges := splitRowRanges(len(sorted), func(i int) float64 { return sorted[i].y }, lineThresh)
	if assembleColumnsArena(buf, arena, sorted, rowRanges, lineThresh) {
		return
	}
	writeArenaSpans(buf, arena, sorted, lineThresh)
}

func writeArenaSpans(buf *bytes.Buffer, arena []byte, meta []spanMeta, lineThresh float64) {
	prevY := meta[0].y
	prevEndX := math.Inf(-1)
	prevStartX := math.Inf(1)
	prevNonSpace := false
	lastSpace := false

	joinNext := false
	for i, m := range meta {
		newLine := math.Abs(m.y-prevY) > lineThresh
		text := arena[m.start : m.start+m.length]
		if coveredByPreviousSpanBytes(m.x, m.endX, m.fontSize, text, newLine, prevNonSpace, prevStartX, prevEndX) {
			continue
		}
		if newLine {
			if !joinNext {
				buf.WriteByte('\n')
			}
			lastSpace = false
			prevY = m.y
		} else if prevEndX != math.Inf(-1) {
			gap := m.x - prevEndX
			if gap > m.fontSize*0.15 && !lastSpace {
				buf.WriteByte(' ')
				lastSpace = true
			}
		}
		joinNext = false
		if m.discretionary && !newLine && i > 0 && i+1 < len(meta) {
			next := meta[i+1]
			first, _ := utf8.DecodeRune(arena[next.start : next.start+next.length])
			joinNext = math.Abs(next.y-prevY) > lineThresh &&
				softHyphenWrap(buf.Bytes(), m.endX, m.y, m.fontSize, next.x, next.y, next.fontSize, first)
		}
		if !joinNext {
			writeSpanTextBytes(buf, text, &lastSpace)
		}
		prevStartX = m.x
		prevNonSpace = !isASCIIWhitespaceOnlyBytes(text)
		if m.endX != 0 || m.endY != 0 {
			prevEndX = m.endX
		} else {
			// Fallback estimate mirrors estimateWidth's formula (0.5 * fontSize
			// per rune) but counts runes directly from the arena slice instead
			// of a string, avoiding a utf8.RuneCountInString(string(...)) copy.
			n := utf8.RuneCount(arena[m.start : m.start+m.length])
			prevEndX = m.x + float64(n)*m.fontSize*0.5
		}
	}
}

func averageFontSizeMeta(meta []spanMeta) float64 {
	if len(meta) == 0 {
		return 12
	}
	sum := 0.0
	for _, m := range meta {
		sum += m.fontSize
	}
	return sum / float64(len(meta))
}

func averageFontSize(spans []TextSpan) float64 {
	if len(spans) == 0 {
		return 12
	}
	sum := 0.0
	for _, s := range spans {
		sum += s.FontSize
	}
	return sum / float64(len(spans))
}

func estimateWidth(sp TextSpan) float64 {
	return float64(utf8.RuneCountInString(sp.Text)) * sp.FontSize * 0.5
}
