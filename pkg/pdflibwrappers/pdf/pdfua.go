package pdf

const (
	pdfUANamespace = "http://www.aiim.org/pdfua/ns/id/"
	rdfNamespace   = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	maxXMPBytes    = 8 << 20
)

// PDFUAPart returns the ISO 14289 part declared in the catalog's XMP
// metadata, or zero if no unambiguous claim could be read. It does not
// validate conformance or inspect the document's logical structure.
func (d *Document) PDFUAPart() int {
	return d.xmpMetadata().PDFUAPart
}

func (d *Document) xmpMetadata() *Metadata {
	d.xmpOnce.Do(func() {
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
		d.xmp = parseXMP(data)
	})
	return &d.xmp
}

// ClaimsPDFUA reports whether the document declares a PDF/UA part in XMP.
func (d *Document) ClaimsPDFUA() bool { return d.PDFUAPart() != 0 }
