//go:build static

package docfactory

import (
	"strings"

	"github.com/johbar/text-extraction-service/v4/internal/cache"
	"github.com/johbar/text-extraction-service/v4/pkg/pdflibwrappers/pdf"
	"github.com/johbar/text-extraction-service/v4/pkg/pdflibwrappers/pdftextextractor"
)

type pdfImplementation struct {
	LibShort       string
	LibDescription string
	LibPath        string
	delete         bool
}

// loadPdfLib returns a handle of one of the compatible PDF libs, signified by libName.
// It will be loaded from libPath. If libPath is an empty string, default locations and basenames will be tried.
// Returns an error if the specified lib can not be loaded from one of theses paths.
func (df *DocFactory) loadPdfLib(libName, libPath string) error {
	switch strings.ToLower(libName) {

	case "pdfcpu":
		df.pdfImpl = pdfImplementation{LibShort: "pdfcpu",
			LibDescription: "pdfcpu-based Go implementation",
			LibPath:        "n/a",
		}
		return nil
	default:
		df.pdfImpl = pdfImplementation{LibShort: "native",
			LibDescription: "Experimental pure Go implementation",
			LibPath:        "n/a",
		}
		return nil
	}
}

// NewPdfFromBytes returns a PDF Document parsed by the particular PDF lib that was loaded before
func (df *DocFactory) NewPdfFromBytes(data []byte, origin string) (doc cache.Document, err error) {
	switch df.pdfImpl.LibShort {
	case "pdfcpu":
		return pdftextextractor.Load(data)
	default:
		return pdf.Load(data)
	}
}

// NewPdfFromPath returns a PDF Document parsed by the particular PDF lib that was loaded before
func (df *DocFactory) NewPdfFromPath(path, origin string) (doc cache.Document, err error) {
	switch df.pdfImpl.LibShort {
	case "pdfcpu":
		return pdftextextractor.Open(path)
	default:
		return pdf.Open(path)
	}
}

func (df *DocFactory) PdfImpl() pdfImplementation {
	return df.pdfImpl
}
