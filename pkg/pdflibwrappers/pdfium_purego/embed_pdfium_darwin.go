//go:build embed_pdfium && !static

package pdfium_purego

import (
	_ "embed"
)

var (
	//go:embed lib/libpdfium.dylib
	pdfiumBlob []byte
)
