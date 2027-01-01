package docfactory

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/dustin/go-humanize"
	"github.com/gabriel-vasile/mimetype"
	"github.com/johbar/text-extraction-service/v4/internal/cache"
	"github.com/johbar/text-extraction-service/v4/internal/config"
	"github.com/johbar/text-extraction-service/v4/internal/imageparser"
	"github.com/johbar/text-extraction-service/v4/pkg/docparser"
	"github.com/johbar/text-extraction-service/v4/pkg/mmappool"
	"github.com/johbar/text-extraction-service/v4/pkg/officexmlparser"
	"github.com/johbar/text-extraction-service/v4/pkg/rtfparser"
	"github.com/johbar/text-extraction-service/v4/pkg/tesswrap"
)

var (
	xmlBasedFormats = []string{".odt", ".odp", ".docx", ".pptx"}
	errZeroSize     = errors.New("zero-length data can not be parsed")
	errTooLarge     = errors.New("file too large")
)

type DocFactory struct {
	log              *slog.Logger
	pool             *mmappool.Mempool
	executable       string
	pdfImpl          pdfImplementation
	ocrEnabled       bool
	MaxInMemoryBytes uint64
	MaxFileSizeBytes uint64
}

type PooledDoc struct {
	cache.Document
	df         *DocFactory
	poolBuffer []byte
	closeOnce  sync.Once
}

func (d *PooledDoc) Close() {
	d.closeOnce.Do(func() {
		d.Document.Close()
		d.df.pool.Put(d.poolBuffer)
		d.poolBuffer = nil
	})
}

func (d *PooledDoc) HasNewlines() bool {
	return d.Document.HasNewlines()
}

func (d *PooledDoc) OCRImages(page int) ([]io.Reader, error) {
	if source, ok := d.Document.(cache.OCRImageSource); ok {
		return source.OCRImages(page)
	}
	return nil, errors.ErrUnsupported
}

func New(tesconfig *config.TesConfig, logger *slog.Logger) *DocFactory {
	exe, _ := os.Executable()
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	df := &DocFactory{
		MaxInMemoryBytes: tesconfig.MaxInMemoryBytes,
		ocrEnabled:       tesconfig.OCREnabled,
		MaxFileSizeBytes: tesconfig.MaxFileSizeBytes,
		log:              logger,
		executable:       exe,
		pool:             mmappool.New(int(tesconfig.MaxInMemoryBytes), 8, logger.With("mod", "docfactory mempool")),
	}

	err := df.loadPdfLib(tesconfig.PdfLibName, tesconfig.PdfLibPath)
	if err != nil {
		df.log.Error("PDF library could not be loaded", "err", err)
	}
	return df
}

func newTempFile(origin string) (*os.File, error) {
	dir := os.TempDir()
	var fileName string
	u, err := url.Parse(origin)
	if err != nil {
		fileName = "*-unknown"
	} else {
		fileName = "*-" + filepath.Base(u.Path)
	}
	f, err := os.CreateTemp(dir, fileName)
	return f, err
}

func (df *DocFactory) streamToFile(r io.Reader, origin string) (cache.Document, error) {
	f, err := newTempFile(origin)
	if err != nil {
		return nil, fmt.Errorf("creating temp file for origin %s: %w", origin, err)
	}
	path := f.Name()
	n, copyErr := io.Copy(f, r)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	df.log.Info("File saved", "path", path, "origin", origin, "size", humanize.Bytes(uint64(n)))
	d, err := df.NewFromPath(path, origin)
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return d, nil
}

func (df *DocFactory) NewDocFromStream(r io.Reader, size int64, origin string) (cache.Document, error) {
	if size > int64(df.MaxFileSizeBytes) {
		return nil, errTooLarge
	}
	if size == 0 {
		return nil, errZeroSize
	}
	if size > int64(df.MaxInMemoryBytes) {
		return df.streamToFile(r, origin)
	}

	unknownSize := size < 0
	buf, err := df.pool.Get()
	if err != nil && !unknownSize {
		return nil, err
	}
	// Get supplies a heap fallback on error. Only mappings belong in the pool.
	// Keep ownership until a successfully parsed document takes over.
	returnToPool := err == nil
	defer func() {
		if returnToPool {
			df.pool.Put(buf)
		}
	}()

	if unknownSize {
		size = int64(len(buf))
	}
	n, err := io.ReadFull(r, buf[:size])
	if unknownSize {
		switch err {
		case nil:
			// A full buffer may be followed by more data.
			return df.streamToFile(io.MultiReader(bytes.NewReader(buf[:n]), r), origin)
		case io.EOF, io.ErrUnexpectedEOF:
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, errZeroSize
	}

	d, err := df.NewFromBytes(buf[:n:n], origin)
	if err != nil {
		return nil, err
	}
	if !returnToPool {
		return d, nil
	}
	returnToPool = false
	return &PooledDoc{Document: d, df: df, poolBuffer: buf}, nil
}

func (df *DocFactory) NewFromBytes(data []byte, origin string) (cache.Document, error) {
	mtype := mimetype.Detect(data)
	df.log.Debug("Detected", "mimetype", mtype.String(), "ext", mtype.Extension(), "origin", origin)
	if ext := mtype.Extension(); slices.Contains(xmlBasedFormats, ext) {
		return officexmlparser.NewFromBytes(data, ext)
	}

	switch mtype.Extension() {
	case ".pdf":
		return df.NewPdfFromBytes(data, origin)
	case ".rtf":
		return rtfparser.NewFromBytes(data)
	}

	// there is no extension (like .doc) associated with these types
	switch mtype.String() {
	case "application/msword":
		fallthrough
	case "application/x-ole-storage":
		return docparser.NewFromBytes(data)
	}
	if df.ocrEnabled && tesswrap.Initialized && strings.HasPrefix(mtype.String(), "image/") {
		return imageparser.NewFromBytes(data, mtype.Extension()), nil
	}
	// returning a part of the content in case of errors helps with debugging webservers that return 2xx with an error message in the body
	return nil, fmt.Errorf("no suitable parser available for mimetype %s. content started with: %s", mtype.String(), string(data[:min(len(data), 70)]))
}

func (df *DocFactory) NewFromPath(path, origin string) (cache.Document, error) {
	mtype, err := mimetype.DetectFile(path)
	if err != nil {
		return nil, err
	}
	df.log.Debug("Detected", "mimetype", mtype.String(), "ext", mtype.Extension(), "origin", origin)
	if ext := mtype.Extension(); slices.Contains(xmlBasedFormats, ext) {
		return officexmlparser.Open(path, strings.TrimPrefix(ext, "."))
	}

	switch mtype.Extension() {
	case ".pdf":
		return df.NewPdfFromPath(path, origin)
	case ".rtf":
		return rtfparser.Open(path)
	}

	// there is no extension (like .doc) associated with these types
	switch mtype.String() {
	case "application/msword":
		fallthrough
	case "application/x-ole-storage":
		return docparser.Open(path)
	}
	if df.ocrEnabled && tesswrap.Initialized && strings.HasPrefix(mtype.String(), "image/") {
		return imageparser.Open(path, mtype.Extension()), nil
	}
	// returning a part of the content in case of errors helps with debugging webservers that return 2xx with an error message in the body
	return nil, fmt.Errorf("no suitable parser available for mimetype %s, detected in %s from %s", mtype.String(), path, origin)
}
