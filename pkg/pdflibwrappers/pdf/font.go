package pdf

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Font abstracts over PDF's many font types (Type1, TrueType, Type0/CID, etc.)
// from the perspective of text extraction:
//
//   - NextCode: consume the next character code from a byte slice
//   - ToUnicode: map a character code to a Unicode rune
//   - GlyphWidth: return the advance width for a character code
//   - IsWordSpace: return true for the font's "space" character code
type Font struct {
	outlines *outlineFont
	widthMap map[uint32]float64 // for CID fonts

	// ToUnicode CMap (overrides encoding).
	toUnicodeCMap *cmap
	// encodingCMap is a Type0 /Encoding CMap stream. Its codespace ranges
	// determine character-code widths, but its mappings are CID mappings, not
	// Unicode, so it must not be used by ToUnicodeString.
	encodingCMap *cmap

	Name    Name
	Subtype Name

	// Character widths in thousandths of a text unit (1/1000 of font size).
	// Index by character code for simple fonts.
	widths    []float64
	firstChar int
	defaultW  float64 // default width (from /DW or 1000)

	// Simple fonts (Type1, MMType1, TrueType, Type3): one byte per code.
	encoding [256]rune // code → Unicode

	// Word-space character code (usually 0x20 for simple fonts).
	spaceCode uint32

	// Composite fonts (Type0): variable-width code sequences.
	// toUnicode is the primary mapping regardless of font type.
	isComposite bool
}

// NextCode reads the next character code from data. Returns (code, rawBytes,
// bytesConsumed). For simple fonts n is always 1; for composite fonts the
// width comes from the CMap's codespace ranges (up to 4 bytes).
func (f *Font) NextCode(data []byte) (code uint32, raw []byte, n int) {
	if len(data) == 0 {
		return 0, nil, 0
	}
	if !f.isComposite {
		return uint32(data[0]), data[:1], 1
	}
	// Prefer the source-code widths declared by the font's CMaps. Type0 fonts
	// are not universally two-byte; assuming so pairs unrelated bytes together
	// and corrupts text for 1-byte/mixed-width CMaps.
	for _, cm := range [...]*cmap{f.toUnicodeCMap, f.encodingCMap} {
		if cm == nil {
			continue
		}
		if n := cm.codeLength(data); n > 0 {
			for _, b := range data[:n] {
				code = code<<8 | uint32(b)
			}
			return code, data[:n], n
		}
	}
	// Fallback for CMaps without codespace ranges: Identity-H/V and the
	// overwhelming majority of other predefined Type0 encodings are 2-byte.
	if len(data) >= 2 {
		code = uint32(data[0])<<8 | uint32(data[1])
		return code, data[:2], 2
	}
	return uint32(data[0]), data[:1], 1
}

// ToUnicodeString returns the full Unicode string for a character code.
// Returns U+FFFD if no mapping is available.
func (f *Font) ToUnicodeString(code uint32) string {
	r := f.decodeGlyph(code)
	if r.text == "" {
		return "\uFFFD"
	}
	return r.text
}

func (f *Font) decodeGlyph(code uint32) recognition {
	// ToUnicode CMap takes highest priority.
	if f.toUnicodeCMap != nil {
		if s, ok := f.toUnicodeCMap.lookupString(code); ok {
			return recognition{text: s}
		}
	}
	// Simple font encoding table.
	if !f.isComposite && code < 256 {
		r := f.encoding[code]
		if r != 0 {
			return recognition{text: string(r)}
		}
	}
	if f.outlines != nil {
		r := f.outlines.recognize(f, code)
		if r.text != "" || r.candidate != "" {
			return r
		}
		// A CID in an embedded subset is not a Unicode scalar.
		if f.isComposite {
			return recognition{}
		}
	}
	if !f.isComposite && code == 31 {
		return recognition{text: " "}
	}
	// Preserve the legacy fallback for other composite fonts.
	if f.isComposite {
		r := rune(code)
		if r >= 0x20 && r < 0xFFFD {
			return recognition{text: string(r)}
		}
	}
	return recognition{}
}

// ToUnicode returns the first Unicode rune for a character code. It is kept
// for callers that only need one rune; text extraction should use
// ToUnicodeString so multi-rune ToUnicode mappings are preserved.
func (f *Font) ToUnicode(code uint32) rune {
	for _, r := range f.ToUnicodeString(code) {
		return r
	}
	return '\uFFFD'
}

// GlyphWidth returns the advance width for code in thousandths of a text unit.
func (f *Font) GlyphWidth(code uint32) float64 {
	if f.encodingCMap != nil && len(f.encodingCMap.cids) > 0 {
		code = f.encodingCMap.cid(code)
	}
	if f.widthMap != nil {
		if w, ok := f.widthMap[code]; ok {
			return w
		}
		return f.defaultW
	}
	idx := int(code) - f.firstChar
	if idx >= 0 && idx < len(f.widths) {
		return f.widths[idx]
	}
	return f.defaultW
}

// IsWordSpace reports whether code is the word-space character for this font.
func (f *Font) IsWordSpace(code uint32) bool {
	return code == f.spaceCode
}

// ─── Font loading ─────────────────────────────────────────────────────────────

func loadFont(d *Document, dict Dict) (*Font, error) {
	f := &Font{
		Name:      asName(dictGet(dict, Name("Name"))),
		Subtype:   asName(dictGet(dict, Name("Subtype"))),
		spaceCode: 0x20,
		defaultW:  1000,
	}

	switch f.Subtype {
	case "Type0":
		return loadType0Font(d, f, dict)
	case "Type3":
		return loadType3Font(d, f, dict)
	default: // Type1, MMType1, TrueType, CIDFontType0, CIDFontType2
		return loadSimpleFont(d, f, dict)
	}
}

// ─── Simple fonts (Type1, TrueType, MMType1) ─────────────────────────────────

func loadSimpleFont(d *Document, f *Font, dict Dict) (*Font, error) {
	// Initialize encoding from /Encoding entry or subtype default.
	encObj, _ := d.DictGet(dict, Name("Encoding"))
	applyEncoding(f, encObj, f.Subtype)

	// /Widths array indexed from /FirstChar to /LastChar.
	firstChar := int(asInt(dictGet(dict, Name("FirstChar"))))
	f.firstChar = firstChar
	if wObj, err := d.DictGet(dict, Name("Widths")); err == nil {
		if wArr, ok := wObj.(Array); ok {
			f.widths = make([]float64, len(wArr))
			for i, w := range wArr {
				f.widths[i] = asFloat(w)
			}
		}
	}
	// Default width from /FontDescriptor/MissingWidth.
	if fdObj, err := d.DictGet(dict, Name("FontDescriptor")); err == nil {
		if fd := d.resolveToDict(fdObj); fd != nil {
			if f.Subtype == "TrueType" {
				f.outlines = newOutlineFont(d, dict, fd, nil)
				// Symbolic fonts without an explicit encoding use the font's own cmap.
				if f.outlines != nil && asInt(fd["Flags"])&4 != 0 {
					if _, absent := encObj.(Null); absent {
						clear(f.encoding[:])
					}
				}
			}
			f.defaultW = asFloat(dictGet(fd, Name("MissingWidth")))
			if f.defaultW == 0 {
				f.defaultW = 1000
			}
		}
	}

	// ToUnicode CMap.
	if tuObj, err := d.DictGet(dict, Name("ToUnicode")); err == nil {
		if st, ok := tuObj.(*Stream); ok {
			if cm, err := loadCMap(st, d.pools); err == nil {
				f.toUnicodeCMap = cm
			}
		}
	}

	return f, nil
}

// applyEncoding populates f.encoding from a PDF /Encoding object.
func applyEncoding(f *Font, enc Object, subtype Name) {
	// Start from the standard base encoding for the font subtype.
	var base [256]rune
	switch subtype {
	case "TrueType":
		base = winAnsiEncoding
	default:
		base = standardEncoding
	}
	copy(f.encoding[:], base[:])

	switch v := enc.(type) {
	case Name:
		// Named encoding replaces the base completely.
		switch v {
		case "WinAnsiEncoding":
			copy(f.encoding[:], winAnsiEncoding[:])
		case "MacRomanEncoding":
			copy(f.encoding[:], macRomanEncoding[:])
		case "MacExpertEncoding":
			copy(f.encoding[:], macExpertEncoding[:])
		case "StandardEncoding":
			copy(f.encoding[:], standardEncoding[:])
		}
	case Dict:
		// Encoding dictionary: optional BaseEncoding + Differences array.
		if baseName, ok := v[Name("BaseEncoding")].(Name); ok {
			switch baseName {
			case "WinAnsiEncoding":
				copy(f.encoding[:], winAnsiEncoding[:])
			case "MacRomanEncoding":
				copy(f.encoding[:], macRomanEncoding[:])
			case "StandardEncoding":
				copy(f.encoding[:], standardEncoding[:])
			}
		}
		if diff, ok := v[Name("Differences")].(Array); ok {
			applyDifferences(f, diff)
		}
	}
}

// applyDifferences processes a PDF /Differences array of the form:
//
//	[ code /glyphName code /glyphName … ]
func applyDifferences(f *Font, diff Array) {
	code := 0
	for _, item := range diff {
		switch v := item.(type) {
		case Integer:
			code = int(v)
		case Name:
			if code >= 0 && code < 256 {
				r := glyphNameToRune(string(v))
				f.encoding[code] = r
			}
			code++
		}
	}
}

// ─── Type3 fonts ──────────────────────────────────────────────────────────────

func loadType3Font(d *Document, f *Font, dict Dict) (*Font, error) {
	// Type3 fonts use /CharProcs for rendering; for text extraction we only
	// care about /Encoding and /ToUnicode.
	encObj, _ := d.DictGet(dict, Name("Encoding"))
	applyEncoding(f, encObj, "Type1")

	if tuObj, err := d.DictGet(dict, Name("ToUnicode")); err == nil {
		if st, ok := tuObj.(*Stream); ok {
			if cm, err := loadCMap(st, d.pools); err == nil {
				f.toUnicodeCMap = cm
			}
		}
	}

	// /Widths from /FontBBox or /Widths array.
	firstChar := int(asInt(dictGet(dict, Name("FirstChar"))))
	f.firstChar = firstChar
	if wObj, err := d.DictGet(dict, Name("Widths")); err == nil {
		if wArr, ok := wObj.(Array); ok {
			f.widths = make([]float64, len(wArr))
			for i, w := range wArr {
				f.widths[i] = asFloat(w)
			}
		}
	}
	return f, nil
}

// ─── Type0 (composite / CID) fonts ───────────────────────────────────────────

func loadType0Font(d *Document, f *Font, dict Dict) (*Font, error) {
	f.isComposite = true
	f.spaceCode = 0x0020 // usually

	// ToUnicode CMap — the primary text-extraction mechanism for Type0.
	if tuObj, err := d.DictGet(dict, Name("ToUnicode")); err == nil {
		if st, ok := tuObj.(*Stream); ok {
			if cm, err := loadCMap(st, d.pools); err == nil {
				f.toUnicodeCMap = cm
			}
		}
	}

	var horizontal bool
	// /Encoding may be a CMap stream (as opposed to a predefined CMap name).
	// It defines code widths even when ToUnicode is absent or incomplete.
	if encObj, err := d.DictGet(dict, Name("Encoding")); err == nil {
		horizontal = asName(encObj) == "Identity-H"
		if st, ok := encObj.(*Stream); ok {
			if cm, err := loadCMap(st, d.pools); err == nil {
				f.encodingCMap = cm
				horizontal = !cm.vertical && asInt(st.D["WMode"]) == 0 && len(cm.cids) > 0
			}
		}
	}

	// Descendant fonts carry the width information.
	descArr, _ := d.DictGet(dict, Name("DescendantFonts"))
	if arr, ok := descArr.(Array); ok && len(arr) > 0 {
		if desc := d.resolveToDict(arr[0]); desc != nil {
			loadCIDWidths(d, f, desc)
			if horizontal && asName(desc["Subtype"]) == "CIDFontType2" {
				fd := d.resolveToDict(desc["FontDescriptor"])
				f.outlines = newOutlineFont(d, dict, fd, desc)
			}
		}
	}
	return f, nil
}

// maxCID matches the CID value range defined by PDF 32000-1 (16-bit CIDs).
// Using it also bounds the /W range loop so malformed negative or huge end
// values cannot wrap uint32 and spin forever.
const maxCID = 0xFFFF

func loadCIDWidths(d *Document, f *Font, dict Dict) {
	f.defaultW = asFloat(dictGet(dict, Name("DW")))
	if f.defaultW == 0 {
		f.defaultW = 1000
	}

	wObj, _ := d.DictGet(dict, Name("W"))
	wArr, ok := wObj.(Array)
	if !ok {
		return
	}

	f.widthMap = make(map[uint32]float64)
	i := 0
	for i < len(wArr) {
		c1 := asInt(wArr[i])
		i++
		if i >= len(wArr) {
			break
		}
		switch v := wArr[i].(type) {
		case Array:
			// c1 [ w0 w1 … ]
			if c1 >= 0 && c1 <= maxCID {
				for j, w := range v {
					cid := int64(c1) + int64(j)
					if cid > maxCID {
						break
					}
					f.widthMap[uint32(cid)] = asFloat(w)
				}
			}
			i++
		case Integer, Real:
			// c1 c2 w
			if i+1 >= len(wArr) {
				break
			}
			c2 := asInt(wArr[i])
			i++
			w := asFloat(wArr[i])
			i++
			if c1 < 0 || c2 < 0 || c1 > c2 || c1 > maxCID || c2 > maxCID {
				continue
			}
			for c := c1; c <= c2; c++ {
				f.widthMap[uint32(c)] = w
			}
		default:
			// Never leave i unadvanced: malformed /W arrays must not spin.
			i++
		}
	}
}

// ─── Fallback font ────────────────────────────────────────────────────────────

// fallbackFont returns a minimal font that maps each byte to the corresponding
// Unicode code point. Used when a font reference in the content stream cannot
// be resolved.
func fallbackFont() *Font {
	f := &Font{
		Name:      "Fallback",
		Subtype:   "Type1",
		spaceCode: 0x20,
		defaultW:  600,
	}
	for i := 0; i < 256; i++ {
		r := rune(i)
		if r < 0x20 {
			r = 0
		}
		f.encoding[i] = r
	}
	return f
}

// ─── Glyph name → Unicode ─────────────────────────────────────────────────────

// glyphNameToRune maps a PDF glyph name to a Unicode rune using the Adobe
// Glyph List (partial). Handles uniXXXX and uXXXXX forms, then falls back to
// the built-in table.
func glyphNameToRune(name string) rune {
	// uniXXXX form: exactly 4 hex digits.
	if strings.HasPrefix(name, "uni") && len(name) == 7 {
		var v rune
		for _, c := range name[3:] {
			d := unhex(byte(c))
			if d < 0 {
				goto lookup
			}
			v = v<<4 | rune(d)
		}
		return v
	}
	// uXXXXX form: 4–6 hex digits.
	if strings.HasPrefix(name, "u") && len(name) >= 5 && len(name) <= 7 {
		var v rune
		for _, c := range name[1:] {
			d := unhex(byte(c))
			if d < 0 {
				goto lookup
			}
			v = v<<4 | rune(d)
		}
		if v >= 0x20 {
			return v
		}
	}

lookup:
	if r, ok := agl[name]; ok {
		return r
	}
	// Last resort: if it's a single printable ASCII name, use that.
	if len(name) == 1 && name[0] >= 0x20 && name[0] < 0x7F {
		return rune(name[0])
	}
	// Only uppercase C denotes decimal Unicode. Other prefixes can encode GIDs.
	if len(name) < 2 || name[0] != 'C' {
		return 0
	}
	var v rune
	for _, c := range name[1:] {
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + c - '0'
		if v > utf8.MaxRune {
			return 0
		}
	}
	if !utf8.ValidRune(v) || unicode.IsControl(v) {
		return 0
	}
	return v
}

// agl is a small subset of the Adobe Glyph List covering the most common names.
// A complete AGL has ~4500 entries; the full list can be loaded from disk if needed.
var agl = map[string]rune{
	"space": 0x0020, "exclam": 0x0021, "quotedbl": 0x0022, "numbersign": 0x0023,
	"dollar": 0x0024, "percent": 0x0025, "ampersand": 0x0026, "quotesingle": 0x0027,
	"parenleft": 0x0028, "parenright": 0x0029, "asterisk": 0x002A, "plus": 0x002B,
	"comma": 0x002C, "hyphen": 0x002D, "period": 0x002E, "slash": 0x002F,
	"zero": 0x0030, "one": 0x0031, "two": 0x0032, "three": 0x0033,
	"four": 0x0034, "five": 0x0035, "six": 0x0036, "seven": 0x0037,
	"eight": 0x0038, "nine": 0x0039, "colon": 0x003A, "semicolon": 0x003B,
	"less": 0x003C, "equal": 0x003D, "greater": 0x003E, "question": 0x003F,
	"at": 0x0040,
	"A":  0x0041, "B": 0x0042, "C": 0x0043, "D": 0x0044, "E": 0x0045,
	"F": 0x0046, "G": 0x0047, "H": 0x0048, "I": 0x0049, "J": 0x004A,
	"K": 0x004B, "L": 0x004C, "M": 0x004D, "N": 0x004E, "O": 0x004F,
	"P": 0x0050, "Q": 0x0051, "R": 0x0052, "S": 0x0053, "T": 0x0054,
	"U": 0x0055, "V": 0x0056, "W": 0x0057, "X": 0x0058, "Y": 0x0059,
	"Z":           0x005A,
	"bracketleft": 0x005B, "backslash": 0x005C, "bracketright": 0x005D,
	"asciicircum": 0x005E, "underscore": 0x005F, "grave": 0x0060,
	"a": 0x0061, "b": 0x0062, "c": 0x0063, "d": 0x0064, "e": 0x0065,
	"f": 0x0066, "g": 0x0067, "h": 0x0068, "i": 0x0069, "j": 0x006A,
	"k": 0x006B, "l": 0x006C, "m": 0x006D, "n": 0x006E, "o": 0x006F,
	"p": 0x0070, "q": 0x0071, "r": 0x0072, "s": 0x0073, "t": 0x0074,
	"u": 0x0075, "v": 0x0076, "w": 0x0077, "x": 0x0078, "y": 0x0079,
	"z":         0x007A,
	"braceleft": 0x007B, "bar": 0x007C, "braceright": 0x007D, "asciitilde": 0x007E,
	// Common typographic names
	"endash": 0x2013, "emdash": 0x2014, "quotedblleft": 0x201C,
	"quotedblright": 0x201D, "quoteleft": 0x2018, "quoteright": 0x2019,
	"bullet": 0x2022, "ellipsis": 0x2026, "trademark": 0x2122,
	"fi": 0xFB01, "fl": 0xFB02,
	"Euro": 0x20AC, "copyright": 0x00A9, "registered": 0x00AE,
	"section": 0x00A7, "dagger": 0x2020, "daggerdbl": 0x2021,
	"paragraph": 0x00B6, "perthousand": 0x2030,
	"guillemotleft": 0x00AB, "guillemotright": 0x00BB,
	"guilsinglleft": 0x2039, "guilsinglright": 0x203A,
	"minus": 0x2212, "multiply": 0x00D7, "divide": 0x00F7,
	// Accented characters (a subset)
	"Agrave": 0x00C0, "Aacute": 0x00C1, "Acircumflex": 0x00C2,
	"Atilde": 0x00C3, "Adieresis": 0x00C4, "Aring": 0x00C5, "AE": 0x00C6,
	"Ccedilla": 0x00C7, "Egrave": 0x00C8, "Eacute": 0x00C9,
	"Ecircumflex": 0x00CA, "Edieresis": 0x00CB,
	"Igrave": 0x00CC, "Iacute": 0x00CD, "Icircumflex": 0x00CE,
	"Idieresis": 0x00CF, "Eth": 0x00D0, "Ntilde": 0x00D1,
	"Ograve": 0x00D2, "Oacute": 0x00D3, "Ocircumflex": 0x00D4,
	"Otilde": 0x00D5, "Odieresis": 0x00D6, "Oslash": 0x00D8,
	"Ugrave": 0x00D9, "Uacute": 0x00DA, "Ucircumflex": 0x00DB,
	"Udieresis": 0x00DC, "Yacute": 0x00DD, "Thorn": 0x00DE,
	"germandbls": 0x00DF,
	"agrave":     0x00E0, "aacute": 0x00E1, "acircumflex": 0x00E2,
	"atilde": 0x00E3, "adieresis": 0x00E4, "aring": 0x00E5, "ae": 0x00E6,
	"ccedilla": 0x00E7, "egrave": 0x00E8, "eacute": 0x00E9,
	"ecircumflex": 0x00EA, "edieresis": 0x00EB,
	"igrave": 0x00EC, "iacute": 0x00ED, "icircumflex": 0x00EE,
	"idieresis": 0x00EF, "eth": 0x00F0, "ntilde": 0x00F1,
	"ograve": 0x00F2, "oacute": 0x00F3, "ocircumflex": 0x00F4,
	"otilde": 0x00F5, "odieresis": 0x00F6, "oslash": 0x00F8,
	"ugrave": 0x00F9, "uacute": 0x00FA, "ucircumflex": 0x00FB,
	"udieresis": 0x00FC, "yacute": 0x00FD, "thorn": 0x00FE, "ydieresis": 0x00FF,
}
