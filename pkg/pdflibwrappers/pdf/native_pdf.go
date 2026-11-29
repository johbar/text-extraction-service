package pdf

import (
	"io"
	"strconv"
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

func (d *Document) MetadataMap() cache.DocumentMetadata {
	m := d.Metadata()
	return map[string]string{
		"x-document-author":   m.Author,
		"x-document-creator":  m.Creator,
		"x-document-title":    m.Title,
		"x-document-subject":  m.Subject,
		"x-document-producer": m.Producer,
		"x-document-keywords": m.Keywords,
		"x-document-pages":    strconv.Itoa(d.PageCount()),
		"x-document-created":  m.CreationDate.Format(time.RFC3339),
		"x-document-modified": m.ModDate.Format(time.RFC3339),
		"x-parsed-by":         "text-extraction-service-v2",
		"x-doc-type":          "pdf",
	}
}

func (d *Document) Text(i int) (string, bool) {
	p, err := d.Page(i)
	if err != nil {
		return "", false
	}
	defer p.Close()
	txt, err := p.ExtractString(ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes})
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
		_, err = page.WriteText(w)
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
