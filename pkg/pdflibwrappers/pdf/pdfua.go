package pdf

import (
	"bytes"
	"encoding/xml"
	"io"
	"strconv"
	"strings"
)

const (
	pdfUANamespace = "http://www.aiim.org/pdfua/ns/id/"
	rdfNamespace   = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	maxXMPBytes    = 8 << 20
)

// PDFUAPart returns the ISO 14289 part declared in the catalog's XMP
// metadata, or zero if no unambiguous claim could be read. It does not
// validate conformance or inspect the document's logical structure.
func (d *Document) PDFUAPart() int {
	d.pdfUAOnce.Do(func() {
		catalog, err := d.Catalog()
		if err != nil {
			return
		}
		obj, err := d.DictGet(catalog, "Metadata")
		st, ok := obj.(*Stream)
		if err != nil || !ok || len(st.Raw) > maxXMPBytes {
			return
		}
		data := st.Raw
		filters, parms, err := streamFilters(st.D)
		if err != nil || len(filters) > 4 {
			return
		}
		for i, filter := range filters {
			switch filter {
			case "FlateDecode", "Fl":
				data, err = flateDecodeLimited(data, parms[i], d.pools, maxXMPBytes)
			case "ASCII85Decode", "A85", "ASCIIHexDecode", "AHx":
				data, err = applyFilter(filter, data, parms[i], d.pools)
			default:
				return
			}
			if err != nil || len(data) > maxXMPBytes {
				return
			}
		}
		d.pdfUAPart = xmpPDFUAPart(data)
	})
	return d.pdfUAPart
}

// ClaimsPDFUA reports whether the document declares a PDF/UA part in XMP.
func (d *Document) ClaimsPDFUA() bool { return d.PDFUAPart() != 0 }

// XMP permits a simple property as an attribute or a child element of
// rdf:Description. Match expanded names so a different prefix works and
// schema descriptions and mentions in unrelated metadata do not count.
func xmpPDFUAPart(data []byte) int {
	dec := xml.NewDecoder(bytes.NewReader(data))
	rdf := xml.Name{Space: rdfNamespace, Local: "RDF"}
	description := xml.Name{Space: rdfNamespace, Local: "Description"}
	property := xml.Name{Space: pdfUANamespace, Local: "part"}
	part := 0
	accept := func(s string) bool {
		n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 31)
		if err != nil || n == 0 || (part != 0 && part != int(n)) {
			return false
		}
		part = int(n)
		return true
	}

	var depth, rdfDepth, descDepth int
	for {
		token, err := dec.Token()
		if err == io.EOF {
			return part
		}
		if err != nil {
			return 0
		}
		switch t := token.(type) {
		case xml.StartElement:
			depth++
			if depth > 64 {
				return 0
			}
			switch {
			case t.Name == rdf && rdfDepth == 0:
				rdfDepth = depth
			case t.Name == description && rdfDepth != 0 && depth == rdfDepth+1:
				descDepth = depth
				for _, a := range t.Attr {
					if a.Name == property && !accept(a.Value) {
						return 0
					}
				}
			case t.Name == property && descDepth != 0 && depth == descDepth+1:
				var s string
				if dec.DecodeElement(&s, &t) != nil || !accept(s) {
					return 0
				}
				depth--
			}
		case xml.EndElement:
			if depth == descDepth {
				descDepth = 0
			}
			if depth == rdfDepth {
				rdfDepth = 0
			}
			depth--
		}
	}
}
