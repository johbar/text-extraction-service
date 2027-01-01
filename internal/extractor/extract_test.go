package extractor

import (
	"os"
	"strings"
	"testing"

	"github.com/johbar/text-extraction-service/v4/internal/cache"
	"github.com/johbar/text-extraction-service/v4/internal/config"
	"github.com/johbar/text-extraction-service/v4/internal/docfactory"
	"github.com/johbar/text-extraction-service/v4/pkg/tesswrap"
)

const readmeOcrPath = "../../pkg/pdflibwrappers/testdata/readme.pdf"

// noPDFSource makes a second PDF open fail if a backend unexpectedly falls back.
type noPDFSource struct {
	cache.Document
	cache.OCRImageSource
}

func (noPDFSource) Data() *[]byte { panic("unexpected PDF data access") }
func (noPDFSource) Path() string  { panic("unexpected PDF path access") }

func TestConstructDocReturnsStreamError(t *testing.T) {
	conf := &config.TesConfig{PdfLibName: "native", MaxInMemoryBytes: 256, MaxFileSizeBytes: 1024, ForkThreshold: -1}
	e := &Extractor{tesConfig: conf, df: docfactory.New(conf, nil)}
	doc, err, skip := e.constructDoc("empty.pdf", strings.NewReader(""), 0)
	if doc != nil || err == nil || skip {
		t.Fatalf("expected nil document, error and false, got %T, %v, %v", doc, err, skip)
	}
}

func TestWriteTextOrRunOcr(t *testing.T) {
	t.Setenv("TES_OCR_ENABLED", "true")
	if !tesswrap.Initialized {
		t.Skip("tesseract is not available")
	}
	oldLanguages := tesswrap.Languages
	tesswrap.Languages = "eng"
	t.Cleanup(func() { tesswrap.Languages = oldLanguages })

	for _, backend := range []string{"pdfium", "pdfcpu", "native"} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("TES_PDF_LIB_NAME", backend)
			conf, err := config.NewTesConfigFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			df := docfactory.New(conf, nil)
			extract := New(conf, df, &cache.NopCache{}, nil, nil)
			f, err := os.Open(readmeOcrPath)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			doc, err := df.NewDocFromStream(f, -1, readmeOcrPath)
			if err != nil {
				t.Fatal(err)
			}
			if path := doc.Path(); path != "" && path != readmeOcrPath {
				defer os.Remove(path)
			}
			defer doc.Close()

			source, ok := doc.(cache.OCRImageSource)
			if !ok {
				t.Fatalf("backend %s does not provide OCR images", backend)
			}
			doc = noPDFSource{Document: doc, OCRImageSource: source}
			var output strings.Builder
			if err := extract.WriteTextOrRunOcr(doc, &output, readmeOcrPath); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "extracting and storing textual content") {
				t.Fatalf("expected OCR text from the scanned page, got %q", output.String())
			}
		})
	}
}

type missingOCRSource struct {
	cache.Document
	pathChecks int
}

func (*missingOCRSource) Pages() int              { return 2 }
func (*missingOCRSource) Text(int) (string, bool) { return "page text", true }
func (*missingOCRSource) Data() *[]byte           { return nil }
func (d *missingOCRSource) Path() string {
	d.pathChecks++
	return ""
}

func TestWriteTextOrRunOcrPreservesTextWhenOCRIsSkipped(t *testing.T) {
	oldInitialized := tesswrap.Initialized
	tesswrap.Initialized = true
	t.Cleanup(func() { tesswrap.Initialized = oldInitialized })

	for _, tc := range []struct {
		name      string
		enabled   string
		wantOpens int
	}{
		{name: "failed fallback", enabled: "true", wantOpens: 1},
		{name: "OCR disabled", enabled: "false", wantOpens: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TES_OCR_ENABLED", tc.enabled)
			conf, err := config.NewTesConfigFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			extract := New(conf, nil, &cache.NopCache{}, nil, nil)
			doc := new(missingOCRSource)
			var output strings.Builder
			if err := extract.WriteTextOrRunOcr(doc, &output, "missing source"); err != nil {
				t.Fatal(err)
			}
			if got := output.String(); got != "page text\npage text\n" {
				t.Errorf("unexpected output %q", got)
			}
			if doc.pathChecks != tc.wantOpens {
				t.Errorf("fallback tried to open the document %d times, want %d", doc.pathChecks, tc.wantOpens)
			}
		})
	}
}
