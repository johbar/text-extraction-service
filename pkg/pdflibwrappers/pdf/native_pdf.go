package pdf

import (
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/johbar/text-extraction-service/v4/internal/cache"
)

func Load(data []byte) (*Document, error) {
	return OpenBytes(data)
}

func (d *Document) Close() {
	d.close()
}

func (d *Document) Pages() int {
	return d.PageCount()
}

func (d *Document) Path() string {
	if d.f != nil {
		return d.f.Name()
	}
	return ""
}

func (d *Document) Data() *[]byte {
	return &d.data
}

func (d *Document) HasNewlines() bool { return true }

// Keep multiline values in Metadata but emit single-line HTTP headers.
var headerLineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func metadataHeader(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return headerLineBreaks.Replace(s)
}

func (d *Document) MetadataMap() cache.DocumentMetadata {
	m := d.Metadata()
	fields := cache.DocumentMetadata{
		"x-document-author":   metadataHeader(m.Author),
		"x-document-creator":  metadataHeader(m.Creator),
		"x-document-title":    metadataHeader(m.Title),
		"x-document-subject":  metadataHeader(m.Subject),
		"x-document-producer": metadataHeader(m.Producer),
		"x-document-keywords": metadataHeader(m.Keywords),
		"x-document-pages":    strconv.Itoa(d.PageCount()),
		"x-document-created":  m.CreationDate.Format(time.RFC3339),
		"x-document-modified": m.ModDate.Format(time.RFC3339),
		"x-parsed-by":         "text-extraction-service",
		"x-doc-type":          "pdf",
	}
	if m.PDFVersion != "" {
		fields["x-document-version"] = "PDF-" + m.PDFVersion
	}
	if m.PDFUAPart > 0 {
		fields["x-document-pdfua-part"] = strconv.Itoa(m.PDFUAPart)
	}
	return fields
}

// Use the document's PDF/UA declaration to decide whether to trust artifact
// tags. Without a declaration, keep potentially meaningful marked text.
func (d *Document) textOptions() ExtractionOptions {
	if d.ClaimsPDFUA() {
		return ExtractionOptions{}
	}
	return ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
}

func (d *Document) Text(i int) (string, bool) {
	p, err := d.Page(i)
	if err != nil {
		return "", false
	}
	defer p.Close()
	txt, err := p.ExtractString(d.textOptions())
	if err != nil {
		return "", p.HasImages()
	}
	return txt, p.HasImages()
}

func (d *Document) StreamText(w io.Writer) error {
	for i := 0; i < d.PageCount(); i++ {
		page, err := d.Page(i)
		if err != nil {
			return err
		}
		_, err = page.WriteText(w, d.textOptions())
		if err == nil {
			_, err = w.Write([]byte("\n"))
		}
		closeErr := page.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}
