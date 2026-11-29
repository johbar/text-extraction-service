// Package pdf provides read-only, lazy-loading PDF parsing focused on text
// extraction. It is tolerant of real-world PDFs that deviate from the spec.
//
// Typical usage:
//
//	doc, err := pdf.Open("file.pdf")
//	if err != nil { ... }
//	defer doc.Close()
//
//	for i := 0; i < doc.PageCount(); i++ {
//	    page, err := doc.Page(i)
//	    if err != nil { continue }
//	    spans, _ := page.ExtractText()
//	    page.Close()
//	}
//
// Callers who already have the PDF's bytes in memory (rather than a path to
// mmap) can use OpenBytes instead of Open; both return an equivalent
// *Document and share the same Page/extraction API.
package pdf

// Object is the sealed interface for all PDF object types.
// Use a type switch to distinguish them.
type Object interface{ pdfObject() }

// Scalar types.
type (
	Integer int64
	Real    float64
	Boolean bool
	Null    struct{}

	// Name is a PDF name object (/Foo). Stored without the leading slash,
	// with #-escapes already decoded.
	Name string

	// String is a PDF string object — literal (parentheses) or hex. Raw bytes;
	// interpretation (PDFDocEncoding, UTF-16BE, etc.) is left to the caller.
	String []byte

	// Ref is an indirect object reference (N G R).
	Ref struct{ Num, Gen int }
)

func (Integer) pdfObject() {}
func (Real) pdfObject()    {}
func (Boolean) pdfObject() {}
func (Null) pdfObject()    {}
func (Name) pdfObject()    {}
func (String) pdfObject()  {}
func (Ref) pdfObject()     {}

// Keyword is a PDF keyword/operator token (bare word, no leading slash).
// It is kept distinct from Name (/name) so that content stream processors
// can dispatch on operators without mis-treating Name operands as operators.
type Keyword string

func (Keyword) pdfObject() {}

// Composite types.
type (
	Array []Object
	Dict  map[Name]Object
)

func (Array) pdfObject() {}
func (Dict) pdfObject()  {}

// Stream holds a PDF stream object. Raw is a zero-copy slice into the
// memory-mapped document buffer; it is valid only while the Document is open.
// Decode the stream with decodeStream() to get a heap-owned copy.
type Stream struct {
	D   Dict   // stream dictionary
	Raw []byte // compressed raw bytes (view into mmap — do not retain)
}

func (*Stream) pdfObject() {}

// ─── Extraction options ───────────────────────────────────────────────────────

// ExtractionOptions controls text extraction behaviour on a per-call basis.
// The zero value is valid and produces the default behaviour: all /Artifact
// content is suppressed.
type ExtractionOptions struct {
	// IncludeArtifactTypes lists the /Artifact subtypes whose text should be
	// included in extraction output rather than suppressed.
	//
	// Artifact spans in the result have TextSpan.ArtifactType set to the
	// corresponding type name so callers can distinguish them from regular
	// content spans.
	//
	// Use the ArtifactType* constants or their string equivalents.
	// Pass nil (the default) to suppress all artifacts.
	// To include every artifact regardless of type, pass AllArtifactTypes.
	IncludeArtifactTypes []Name
}

// AllArtifactTypes is a convenience value for ExtractionOptions that includes
// every artifact type, including untyped ones (/Artifact BMC without a
// /Type property in the properties dict).
var AllArtifactTypes = []Name{artifactWildcard}

const artifactWildcard Name = "*"

// Standard PDF artifact type names (PDF spec §14.8.2.2).
const (
	// ArtifactTypePagination covers running heads, page numbers, and folios.
	// These are the most commonly useful artifacts to include — for example
	// when building a table of contents or preserving document navigation.
	ArtifactTypePagination Name = "Pagination"

	// ArtifactTypeLayout covers footnote rule lines, page borders, and other
	// decorative visual elements. Usually not meaningful as extracted text.
	ArtifactTypeLayout Name = "Layout"

	// ArtifactTypePage covers printers' marks: cut marks, colour bars,
	// registration targets. Almost never meaningful as text.
	ArtifactTypePage Name = "Page"

	// ArtifactTypeBackground covers watermarks and background images.
	// May be meaningful (e.g. "DRAFT", "CONFIDENTIAL") or purely decorative.
	ArtifactTypeBackground Name = "Background"
)

// artifactAllowed reports whether the given artifact type is permitted by opts.
func artifactAllowed(artifactType Name, opts ExtractionOptions) bool {
	for _, allowed := range opts.IncludeArtifactTypes {
		if allowed == artifactWildcard || allowed == artifactType {
			return true
		}
	}
	return false
}

// mergeOptions returns the first ExtractionOptions from a variadic slice,
// or the zero value (suppress all artifacts) if none is provided.
func mergeOptions(opts []ExtractionOptions) ExtractionOptions {
	if len(opts) > 0 {
		return opts[0]
	}
	return ExtractionOptions{}
}

// It does not resolve indirect references; use doc.DictGet for that.
func dictGet(d Dict, key Name) Object {
	if v, ok := d[key]; ok {
		return v
	}
	return Null{}
}

// asName coerces an Object to Name, returning "" if not a Name.
func asName(o Object) Name {
	n, _ := o.(Name)
	return n
}

// asInt coerces an Object to int64, returning 0 if not numeric.
func asInt(o Object) int64 {
	switch v := o.(type) {
	case Integer:
		return int64(v)
	case Real:
		return int64(v)
	}
	return 0
}

// asFloat coerces an Object to float64, returning 0 if not numeric.
func asFloat(o Object) float64 {
	switch v := o.(type) {
	case Integer:
		return float64(v)
	case Real:
		return float64(v)
	}
	return 0
}
