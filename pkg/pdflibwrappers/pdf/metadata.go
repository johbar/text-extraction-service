package pdf

import (
	"strconv"
	"strings"
	"time"
)

// Metadata holds the standard entries of a PDF's Document Information
// Dictionary (PDF spec §14.3.3) — the simple key-value metadata format, as
// opposed to XMP (XML) metadata streams, which this library does not parse.
//
// All string fields are decoded from the PDF's string encoding (PDFDocEncoding
// or UTF-16BE, per pdfStringToUnicode) into plain UTF-8 Go strings. Absent
// fields are the empty string, never an error — a missing or malformed Info
// dictionary produces a zero Metadata, not a failure, consistent with the
// rest of this library's tolerance for non-conformant real-world PDFs.
//
// /Trapped is deliberately not exposed here: it is a prepress/printing
// production-workflow flag (whether trap regions have been applied to
// compensate for press misregistration) with no bearing on document content
// or text extraction, and its tri-state semantics (/True, /False, /Unknown —
// distinct from simply present/absent) don't map cleanly onto the rest of
// this struct's plain-string shape. Callers who need it can still read it
// directly from Document.Info().
type Metadata struct {
	// Custom holds any Info dictionary entries outside the standard set
	// above — some producers add proprietary keys (e.g. "SourceModified",
	// company/product identifiers). Keyed by the PDF Name without its
	// leading slash. Only string-like values (PDF String or Name objects)
	// are included; other value types are silently omitted. Nil if there
	// are no such entries.
	Custom map[string]string
	// CreationDate and ModDate are parsed from the PDF date format
	// (D:YYYYMMDDHHmmSSOHH'mm', spec §7.9.4). They are the zero time.Time
	// if the corresponding Info entry is absent, or present but unparseable
	// — check RawCreationDate/RawModDate to see the original string in
	// either case, or use the CreationDate/ModDate value's IsZero() to
	// detect absence.
	CreationDate time.Time
	ModDate      time.Time
	Author       string
	Creator      string // the application that created the original (pre-PDF) document
	Keywords     string
	Producer     string // the application that converted the document to PDF
	// RawCreationDate and RawModDate preserve the original, undecoded PDF
	// date strings verbatim (empty if the entry was absent). Useful for
	// diagnostics: real-world PDFs frequently have malformed date strings
	// (missing components, missing quotes around the timezone minutes,
	// missing "D:" prefix) that parsePDFDate tolerates on a best-effort
	// basis but may still fail to parse entirely.
	RawCreationDate string
	RawModDate      string
	Subject         string
	Title           string
}

// infoStandardKeys lists the Info dictionary keys already surfaced as typed
// Metadata fields (plus Trapped, which is intentionally excluded from both
// the typed fields and Custom — see Metadata's doc comment).
var infoStandardKeys = map[Name]bool{
	"Title": true, "Author": true, "Subject": true, "Keywords": true,
	"Creator": true, "Producer": true, "CreationDate": true, "ModDate": true,
	"Trapped": true,
}

// Metadata returns the document's standard metadata fields, decoded from the
// Info dictionary. Returns the zero Metadata (all fields empty/zero, Custom
// nil) if the document has no Info dictionary at all.
func (d *Document) Metadata() Metadata {
	info := d.Info()

	var m Metadata
	m.Title = d.infoString(info, "Title")
	m.Author = d.infoString(info, "Author")
	m.Subject = d.infoString(info, "Subject")
	m.Keywords = d.infoString(info, "Keywords")
	m.Creator = d.infoString(info, "Creator")
	m.Producer = d.infoString(info, "Producer")

	m.RawCreationDate = d.infoString(info, "CreationDate")
	m.RawModDate = d.infoString(info, "ModDate")
	if t, ok := parsePDFDate(m.RawCreationDate); ok {
		m.CreationDate = t
	}
	if t, ok := parsePDFDate(m.RawModDate); ok {
		m.ModDate = t
	}

	for k := range info {
		if infoStandardKeys[k] {
			continue
		}
		v, err := d.DictGet(info, k)
		if err != nil {
			continue
		}
		s, ok := stringLikeValue(v)
		if !ok {
			continue
		}
		if m.Custom == nil {
			m.Custom = make(map[string]string)
		}
		m.Custom[string(k)] = s
	}

	return m
}

// infoString extracts and decodes a text-string value from the Info
// dictionary for the given key, resolving an indirect reference if present.
// Returns "" if the key is absent, the value isn't string-like, or info is
// nil (no Info dictionary at all).
func (d *Document) infoString(info Dict, key Name) string {
	if info == nil {
		return ""
	}
	v, err := d.DictGet(info, key)
	if err != nil {
		return ""
	}
	s, _ := stringLikeValue(v)
	return s
}

// stringLikeValue decodes obj as text if it is a PDF String or Name,
// reporting ok=false for any other object type.
func stringLikeValue(obj Object) (string, bool) {
	switch obj.(type) {
	case String, Name:
		return pdfStringToUnicode(obj), true
	}
	return "", false
}

// parsePDFDate parses a PDF date string (spec §7.9.4):
//
//	D:YYYYMMDDHHmmSSOHH'mm'
//
// where every component after YYYY is optional (defaulting to the earliest
// valid value: month/day → 01, hour/minute/second → 00), and O is the
// timezone relationship to UT: 'Z' for UTC, '+'/'-' followed by an HH'mm'
// offset, or absent entirely (treated as UTC, since the spec leaves the
// relationship "unknown" in that case and UTC is the least-surprising
// fallback for a Go time.Time, which always carries a concrete location).
//
// This parser is deliberately tolerant of real-world non-conformance: a
// missing "D:" prefix, a missing trailing apostrophe after the timezone
// minutes, or trailing garbage after an otherwise-valid prefix are all
// accepted rather than rejected outright. Returns ok=false only when the
// string doesn't even contain a valid 4-digit year at the start, or when a
// parsed component is out of range.
func parsePDFDate(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "D:")
	if len(s) < 4 {
		return time.Time{}, false
	}

	pos := 0
	year, pos, ok := readDigits(s, pos, 4)
	if !ok {
		return time.Time{}, false
	}

	month, day, hour, min, sec := 1, 1, 0, 0, 0
	if v, p, ok := readDigits(s, pos, 2); ok {
		month, pos = v, p
	}
	if v, p, ok := readDigits(s, pos, 2); ok {
		day, pos = v, p
	}
	if v, p, ok := readDigits(s, pos, 2); ok {
		hour, pos = v, p
	}
	if v, p, ok := readDigits(s, pos, 2); ok {
		min, pos = v, p
	}
	if v, p, ok := readDigits(s, pos, 2); ok {
		sec, pos = v, p
	}

	if month < 1 || month > 12 || day < 1 || day > 31 ||
		hour > 23 || min > 59 || sec > 59 {
		return time.Time{}, false
	}

	loc := time.UTC
	if pos < len(s) {
		switch s[pos] {
		case 'Z':
			// UTC; nothing further to parse.
		case '+', '-':
			sign := 1
			if s[pos] == '-' {
				sign = -1
			}
			pos++
			if offH, p, ok := readDigits(s, pos, 2); ok {
				pos = p
				offM := 0
				if pos < len(s) && s[pos] == '\'' {
					pos++
				}
				if v, _, ok2 := readDigits(s, pos, 2); ok2 {
					offM = v
				}
				loc = time.FixedZone("", sign*(offH*3600+offM*60))
			}
		}
	}

	return time.Date(year, time.Month(month), day, hour, min, sec, 0, loc), true
}

// readDigits reads exactly n decimal digits from s starting at pos, returning
// the parsed integer, the position just past the digits, and ok=true — or
// ok=false (with pos unchanged) if fewer than n digit characters are available.
func readDigits(s string, pos, n int) (value, newPos int, ok bool) {
	if pos+n > len(s) {
		return 0, pos, false
	}
	for i := pos; i < pos+n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, pos, false
		}
	}
	v, err := strconv.Atoi(s[pos : pos+n])
	if err != nil {
		return 0, pos, false
	}
	return v, pos + n, true
}
