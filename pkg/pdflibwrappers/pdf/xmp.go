package pdf

import (
	"bytes"
	"encoding/xml"
	"io"
	"strconv"
	"strings"
	"time"
)

const (
	dcNamespace  = "http://purl.org/dc/elements/1.1/"
	pdfNamespace = "http://ns.adobe.com/pdf/1.3/"
	xmpNamespace = "http://ns.adobe.com/xap/1.0/"
	maxXMPDepth  = 64
)

var (
	dcTitle       = xml.Name{Space: dcNamespace, Local: "title"}
	dcDescription = xml.Name{Space: dcNamespace, Local: "description"}
	dcCreator     = xml.Name{Space: dcNamespace, Local: "creator"}
)

// Read only direct properties of top-level RDF descriptions. The same
// namespaces can also appear in embedded resources and schema definitions.
func parseXMP(data []byte) Metadata {
	dec := xml.NewDecoder(bytes.NewReader(data))
	rdf := xml.Name{Space: rdfNamespace, Local: "RDF"}
	description := xml.Name{Space: rdfNamespace, Local: "Description"}
	var m Metadata
	var depth, rdfDepth, descDepth int
	for {
		token, err := dec.Token()
		if err == io.EOF {
			if m.PDFUAPart < 0 {
				m.PDFUAPart = 0
			}
			return m
		}
		if err != nil {
			return Metadata{}
		}
		switch t := token.(type) {
		case xml.StartElement:
			depth++
			if depth > maxXMPDepth {
				return Metadata{}
			}
			switch {
			case t.Name == rdf && rdfDepth == 0:
				rdfDepth = depth
			case t.Name == description && rdfDepth != 0 && depth == rdfDepth+1:
				descDepth = depth
				for _, a := range t.Attr {
					m.setXMP(a.Name, a.Value)
				}
			case descDepth != 0 && depth == descDepth+1:
				value, ok := readXMPValue(dec, t.Name, depth)
				if !ok {
					return Metadata{}
				}
				m.setXMP(t.Name, value)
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

// A property can be simple text, a localized alternative or an ordered
// creator list. Stream list items so we never materialize an RDF tree.
func readXMPValue(dec *xml.Decoder, name xml.Name, depth int) (string, bool) {
	var text, authors strings.Builder
	var choice string
	var list, item, isDefault bool
	var level int
	for {
		token, err := dec.Token()
		if err != nil {
			return "", false
		}
		switch t := token.(type) {
		case xml.StartElement:
			level++
			if depth+level > maxXMPDepth {
				return "", false
			}
			switch level {
			case 1:
				list = t.Name.Space == rdfNamespace &&
					(t.Name.Local == "Alt" && (name == dcTitle || name == dcDescription) ||
						t.Name.Local == "Seq" && name == dcCreator)
			case 2:
				item = list && t.Name.Space == rdfNamespace && t.Name.Local == "li"
				if item {
					text.Reset()
					isDefault = false
					for _, a := range t.Attr {
						if a.Name.Space == "http://www.w3.org/XML/1998/namespace" && a.Name.Local == "lang" {
							isDefault = strings.EqualFold(a.Value, "x-default")
						}
					}
				}
			}
		case xml.CharData:
			if level == 0 || level == 2 && item {
				text.Write(t)
			}
		case xml.EndElement:
			if level == 0 {
				if authors.Len() > 0 {
					return authors.String(), true
				}
				if choice != "" {
					return choice, true
				}
				return text.String(), true
			}
			if level == 2 && item {
				s := strings.TrimSpace(text.String())
				if s != "" {
					if name == dcCreator {
						if authors.Len() > 0 {
							authors.WriteString("; ")
						}
						authors.WriteString(s)
					} else if choice == "" || isDefault {
						choice = s
					}
				}
				text.Reset()
				item = false
			}
			level--
		}
	}
}

func (m *Metadata) setXMP(name xml.Name, value string) {
	s := strings.TrimSpace(value)
	if name == (xml.Name{Space: pdfUANamespace, Local: "part"}) {
		n, err := strconv.ParseUint(s, 10, 31)
		if err != nil || n == 0 || (m.PDFUAPart != 0 && m.PDFUAPart != int(n)) {
			// A bad claim invalidates all claims, but leaves other fields usable.
			m.PDFUAPart = -1
		} else {
			m.PDFUAPart = int(n)
		}
		return
	}
	if s == "" {
		return
	}
	switch name {
	case dcTitle:
		m.Title = s
	case dcDescription:
		m.Subject = s
	case dcCreator:
		m.Author = s
	case xml.Name{Space: pdfNamespace, Local: "Keywords"}:
		m.Keywords = s
	case xml.Name{Space: pdfNamespace, Local: "Producer"}:
		m.Producer = s
	case xml.Name{Space: xmpNamespace, Local: "CreatorTool"}:
		m.Creator = s
	case xml.Name{Space: xmpNamespace, Local: "CreateDate"}:
		m.CreationDate = parseXMPDate(s)
	case xml.Name{Space: xmpNamespace, Local: "ModifyDate"}:
		m.ModDate = parseXMPDate(s)
	}
}

// XMP permits reduced precision. As with /Info, assume UTC without a zone.
func parseXMPDate(s string) time.Time {
	for _, layout := range [...]string{
		time.RFC3339, "2006-01-02T15:04Z07:00",
		"2006-01-02T15:04:05", "2006-01-02T15:04",
		time.DateOnly, "2006-01", "2006",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}
