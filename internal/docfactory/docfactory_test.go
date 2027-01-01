package docfactory

import (
	"bytes"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/johbar/text-extraction-service/v4/internal/config"
	"github.com/johbar/text-extraction-service/v4/pkg/docparser"
	"github.com/johbar/text-extraction-service/v4/pkg/officexmlparser"
	"github.com/johbar/text-extraction-service/v4/pkg/pdflibwrappers/pdfium_purego"
	"github.com/johbar/text-extraction-service/v4/pkg/rtfparser"
)

const readmeOcrPath = "../../pkg/pdflibwrappers/testdata/readme.pdf"

func TestNewFromPath(t *testing.T) {
	var (
		xmltyp    *officexmlparser.XmlBasedDocument
		doctyp    *docparser.WordDoc
		rtftyp    *rtfparser.RichTextDoc
		pdfiumtyp *pdfium_purego.Document
	)
	os.Setenv("TES_PDF_LIB_NAME", "pdfium")
	conf, err := config.NewTesConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	df := New(conf, nil)
	var cases = []struct {
		path string
		typ  reflect.Type
	}{
		{"../../pkg/officexmlparser/testdata/readme.docx", reflect.TypeOf(xmltyp)},
		{"../../pkg/officexmlparser/testdata/readme.odt", reflect.TypeOf(xmltyp)},
		{"../../pkg/officexmlparser/testdata/readme.pptx", reflect.TypeOf(xmltyp)},
		{"../../pkg/officexmlparser/testdata/readme.odp", reflect.TypeOf(xmltyp)},
		{"../../pkg/docparser/testdata/readme.doc", reflect.TypeOf(doctyp)},
		{"../../pkg/rtfparser/testdata/readme.rtf", reflect.TypeOf(rtftyp)},
		{readmeOcrPath, reflect.TypeOf(pdfiumtyp)},
	}
	for _, doc := range cases {

		d, err := df.NewFromPath(doc.path, doc.path)
		if err != nil {
			t.Error(err)
		}
		if reflect.TypeOf(d) != doc.typ {
			t.Errorf("expected document to be of type %v, but was %v", doc.typ, reflect.TypeOf(d))
		}
		if d.Path() != doc.path {
			t.Errorf("expected path to be '%s', but was '%s'", doc.path, d.Path())
		}
		if d.Data() != nil {
			t.Error("expected Data() to return nil")
		}
		d.Close()
	}
}

func TestFailedStreamsReturnBuffer(t *testing.T) {
	const limit = 256
	df := New(&config.TesConfig{PdfLibName: "native", MaxInMemoryBytes: limit, MaxFileSizeBytes: 1024}, nil)
	t.Cleanup(func() {
		if errs := df.pool.Free(); len(errs) != 0 {
			t.Errorf("freeing buffers: %v", errs)
		}
	})
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	readErr := errors.New("interrupted upload")
	full := strings.Repeat("x", limit)
	broken := "%PDF-1.7\nbroken"
	for _, tt := range []struct {
		name    string
		size    int64
		r       io.Reader
		wantErr error
	}{
		{"truncated", limit, strings.NewReader(full[1:]), io.ErrUnexpectedEOF},
		{"empty unknown", -1, strings.NewReader(""), errZeroSize},
		{"interrupted unknown", -1, iotest.ErrReader(readErr), readErr},
		{"invalid PDF", int64(len(broken)), strings.NewReader(broken), nil},
		{"invalid PDF unknown", -1, strings.NewReader(broken), nil},
		{"unsupported", 4, strings.NewReader("text"), nil},
		{"interrupted spill", -1, io.MultiReader(strings.NewReader(full), iotest.ErrReader(readErr)), readErr},
		{"unsupported spill", -1, strings.NewReader(full), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, err := df.NewDocFromStream(tt.r, tt.size, "upload.pdf")
			if d != nil || err == nil {
				t.Fatalf("expected nil document and error, got %T, %v", d, err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("got %v, want %v", err, tt.wantErr)
			}
			if created, idle := df.pool.NumCreated.Load(), df.pool.CurrentSize(); created != 1 || idle != 1 {
				t.Errorf("want one reusable buffer, got %d created and %d idle", created, idle)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Errorf("expected empty temp directory, got %v, %v", files, err)
			}
		})
	}
}

func TestStreamBufferReleasedOnceOnClose(t *testing.T) {
	data, err := os.ReadFile(readmeOcrPath)
	if err != nil {
		t.Fatal(err)
	}
	limit := uint64(len(data) + 1)
	df := New(&config.TesConfig{PdfLibName: "native", MaxInMemoryBytes: limit, MaxFileSizeBytes: limit}, nil)
	defer df.pool.Free()
	for _, size := range []int64{int64(len(data)), -1} {
		d, err := df.NewDocFromStream(bytes.NewReader(data), size, readmeOcrPath)
		if err != nil {
			t.Fatal(err)
		}
		if df.pool.CurrentSize() != 0 || !bytes.Equal(*d.Data(), data) {
			t.Error("expected open document to retain the upload buffer")
		}
		var wg sync.WaitGroup
		wg.Go(d.Close)
		wg.Go(d.Close)
		wg.Wait()
		if got := df.pool.CurrentSize(); got != 1 {
			t.Fatalf("got %d idle buffers after close, want 1", got)
		}
	}
}

func TestUnknownSizedStreamEmitsData(t *testing.T) {
	conf, err := config.NewTesConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	// a large threshold ensures the file is being loaded in memory
	conf.MaxInMemoryBytes = 10_000_000
	df := New(conf, nil)
	defer df.pool.Free()
	path := readmeOcrPath
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := df.NewDocFromStream(f, -1, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if len(d.Path()) > 0 {
		t.Fatalf("want no path, got %v", d.Path())
	}
	stat, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if len(*d.Data()) != int(stat.Size()) {
		t.Errorf("want %d bytes, got %d", len(*d.Data()), stat.Size())
	}
}

func TestUnknownSizedStreamEmitsFile(t *testing.T) {
	conf, err := config.NewTesConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	// a small threshold ensures the file is being loaded on disk
	conf.MaxInMemoryBytes = 100
	df := New(conf, nil)
	defer df.pool.Free()
	path := readmeOcrPath
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := df.NewDocFromStream(f, -1, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if len(d.Path()) < 1 {
		t.Fatalf("want path, got %v", d.Path())
	}
	defer os.Remove(d.Path())
	if got := df.pool.CurrentSize(); got != 1 {
		t.Fatalf("got %d idle buffers after spilling to disk, want 1", got)
	}
	if d.Data() != nil {
		t.Fatal("want nil, got data")
	}
	stat, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stat2, err := os.Stat(d.Path())
	if err != nil {
		t.Fatal(err)
	}
	if stat2.Size() != stat.Size() {
		t.Errorf("temp file not the same size as original file %d != %d", stat2.Size(), stat.Size())
	}
}
