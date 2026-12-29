package pdf

import (
	"encoding/binary"
	"math"
	"reflect"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

const maxGlyphAttempts = 1024

type glyphKey struct {
	// A comparable identity for the PDF dictionary, including direct fonts.
	// Different subsets can have the same name and different code assignments.
	dict reflect.Value
	code uint32
}

type glyphCache struct {
	mu      sync.Mutex
	results map[glyphKey]recognition
}

// Only the page's font wrapper retains the decoded program. The document
// shares positive and negative decisions across pages, never context choices.
type outlineFont struct {
	doc                    *Document
	dict                   reflect.Value
	descriptor, descendant Dict
	loaded                 bool
	program                *sfnt.Font
	gidMap                 []byte
}

func newOutlineFont(d *Document, dict, fd, desc Dict) *outlineFont {
	switch fd["FontFile2"].(type) {
	case Ref, *Stream:
		return &outlineFont{doc: d, dict: reflect.ValueOf(dict), descriptor: fd, descendant: desc}
	}
	return nil
}

func (o *outlineFont) recognize(f *Font, code uint32) recognition {
	cache := &o.doc.glyphs
	key := glyphKey{o.dict, code}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if r, ok := cache.results[key]; ok {
		return r
	}
	if len(cache.results) >= maxGlyphAttempts {
		return recognition{}
	}
	if !o.loaded {
		o.loaded = true
		o.load()
	}
	if o.program == nil {
		return recognition{}
	}
	if cache.results == nil {
		cache.results = make(map[glyphKey]recognition)
	}
	r := o.classify(f, code)
	cache.results[key] = r
	return r
}

func (o *outlineFont) load() {
	obj, err := o.doc.DictGet(o.descriptor, "FontFile2")
	st, ok := obj.(*Stream)
	if err != nil || !ok {
		return
	}
	data, err := decodeStream(st, o.doc.pools)
	if err != nil {
		return
	}
	if o.descendant != nil {
		obj, err = o.doc.DictGet(o.descendant, "CIDToGIDMap")
		if err != nil {
			return
		}
		switch v := obj.(type) {
		case *Stream:
			o.gidMap, err = decodeStream(v, o.doc.pools)
			if err != nil || len(o.gidMap) == 0 {
				return
			}
		case Null:
		case Name:
			if v != "Identity" {
				return
			}
		default:
			return
		}
	}
	o.program = parseTrueType(data)
}

// Embedded subsets often omit cmap and post. sfnt requires both even for
// direct GID access. Supply empty tables without inventing code mappings
// or modifying the PDF bytes. Only retain tables needed for TrueType paths.
func parseTrueType(data []byte) *sfnt.Font {
	be := binary.BigEndian
	if len(data) < 12 || (be.Uint32(data) != 0x10000 && string(data[:4]) != "true") {
		return nil
	}
	if p, err := sfnt.Parse(data); err == nil {
		return p
	}
	n := int(be.Uint16(data[4:]))
	if n > 256 || 12+n*16 > len(data) {
		return nil
	}
	tags := []string{"cmap", "glyf", "head", "hhea", "hmtx", "loca", "maxp", "post"}
	tables := make(map[string][]byte)
	for i := range n {
		entry := data[12+i*16:]
		start, size := int64(be.Uint32(entry[8:])), int64(be.Uint32(entry[12:]))
		if start+size > int64(len(data)) {
			return nil
		}
		tables[string(entry[:4])] = data[start : start+size]
	}
	if len(tables["post"]) == 0 {
		tables["post"] = make([]byte, 32)
		tables["post"][1] = 3 // version 3, no glyph names
	}
	if len(tables["cmap"]) == 0 {
		// Windows Unicode BMP, format 4, with just the terminating segment.
		tables["cmap"] = []byte{0, 0, 0, 1, 0, 3, 0, 1, 0, 0, 0, 12,
			0, 4, 0, 24, 0, 0, 0, 2, 0, 2, 0, 0, 0, 0, 255, 255, 0, 0, 255, 255, 0, 1, 0, 0}
	}
	buf := make([]byte, 12+16*len(tags))
	be.PutUint32(buf, 0x10000)
	be.PutUint16(buf[4:], uint16(len(tags)))
	for i, tag := range tags {
		table := tables[tag]
		if table == nil || len(buf)+len(table) > len(data)+256 {
			return nil
		}
		entry := buf[12+i*16:]
		copy(entry, tag)
		be.PutUint32(entry[8:], uint32(len(buf)))
		be.PutUint32(entry[12:], uint32(len(table)))
		buf = append(buf, table...)
		for len(buf)%4 != 0 {
			buf = append(buf, 0)
		}
	}
	p, _ := sfnt.Parse(buf)
	return p
}

func (o *outlineFont) glyphID(f *Font, code uint32) sfnt.GlyphIndex {
	if !f.isComposite {
		if code > 255 {
			return 0
		}
		// Symbolic TrueType fonts may place their byte encoding in a private page.
		for _, offset := range [...]rune{0, 0xf000, 0xf100, 0xf200} {
			if gid, err := o.program.GlyphIndex(nil, offset+rune(code)); err == nil && gid != 0 {
				return gid
			}
		}
		return 0
	}
	cid := code
	if f.encodingCMap != nil {
		cid = f.encodingCMap.cid(code)
	}
	if cid > maxCID {
		return 0
	}
	if o.gidMap != nil {
		if int(cid)*2+2 > len(o.gidMap) {
			return 0
		}
		return sfnt.GlyphIndex(binary.BigEndian.Uint16(o.gidMap[2*cid:]))
	}
	return sfnt.GlyphIndex(cid)
}

func (o *outlineFont) classify(f *Font, code uint32) recognition {
	gid := o.glyphID(f, code)
	if gid == 0 && (f.isComposite || code != 31) {
		return recognition{}
	}
	var b sfnt.Buffer
	ppem := fixed.I(1000)
	width, err := o.program.GlyphAdvance(&b, gid, ppem, font.HintingNone)
	if err != nil {
		return recognition{}
	}
	path, err := o.program.LoadGlyph(&b, gid, ppem, nil)
	if err != nil {
		return recognition{}
	}
	if len(path) == 0 && isSpace(gid, code, f.GlyphWidth(code), width.Round(), f.GlyphWidth(f.spaceCode)) {
		return recognition{text: " "}
	}
	if gid == 0 || len(path) == 0 {
		return recognition{}
	}
	return classifyGlyph(path, width.Round())
}

func isSpace(gid sfnt.GlyphIndex, code uint32, width float64, advance int, space float64) bool {
	if width < 180 || width > 600 || math.Abs(width-float64(advance)) > 2 {
		return false
	}
	matches := math.Abs(width-space) <= .05*width
	if gid == 0 {
		return code == 31 && matches
	}
	return matches || space == 1000 && width >= 200 && width <= 350
}
