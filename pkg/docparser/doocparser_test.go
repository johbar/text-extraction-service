package docparser

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"unicode/utf16"
)

const (
	beginning = "text-extraction-service\nTES is a simple Go service for extracting and storing textual content from PDF, RTF and legacy MS Word (.doc) documents."
	lastLine  = "Nevertheless, if you intend to fork this project and remove the GPL-related code in favor of PDFium only, feel free to put it under Apache-2 license.\n"
	filePath  = "testdata/readme.doc"
)

var readmeBytes []byte

func init() {
	var err error
	readmeBytes, err = os.ReadFile(filePath)
	if err != nil {
		panic(err)
	}
}

func TestDocParser(t *testing.T) {
	d, err := NewFromBytes(readmeBytes)
	if err != nil {
		t.Fail()
	}
	metadata, err := d.docStreams.metadata()
	if err != nil {
		t.Errorf("Metadata extraction failed: %v", err)
	}
	t.Log(metadata)
	if metadata.Title != "README of github.com/johbar/text-extraction-service" {
		t.Errorf("Expected author to be 'README of github.com/johbar/text-extraction-service', but was %s", metadata.Title)
	}
	var buf bytes.Buffer
	if err := d.StreamText(&buf); err != nil {
		t.Fatal(err)
	}
	txt := buf.String()
	t.Logf("'%s'", txt)
	if !strings.HasPrefix(txt, beginning) {
		t.Errorf("Extracted content did not start as expected")
	}
	if !strings.HasSuffix(txt, lastLine) {
		t.Errorf("Extracted content did not end as expected")
	}
	if strings.Contains(txt, "HYPERLINK") {
		t.Errorf("Extracted content unexpectedly contains raw HYPERLINK field instruction")
	}
	for _, want := range []string{
		"Google Chromium's PDFium",
		"Free Desktops Poppler",
		"Artifex' MuPDF",
		"by Tesseract OCR",
		"PDFium: Apache-2",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("Extracted content missing %q", want)
		}
	}
}

func TestPptParser(t *testing.T) {
	d, err := Open("testdata/readme.ppt")
	if err != nil {
		t.Fatal(err)
	}
	if d.docStreams == nil {
		t.Fatal("pptRaw is nil")
	}
	if d.docStreams.pptDoc == nil {
		t.Fatal("pptDoc is nil")
	}
	if d.docStreams.currentUser == nil {
		t.Fatal("currentUser is nil")
	}
	metadata, err := d.docStreams.metadata()
	if err != nil {
		t.Errorf("Metadata extraction failed: %v", err)
	}
	t.Log(metadata)
	if metadata.Title != "README of github.com/johbar/text-extraction-service" {
		t.Errorf("Expected author to be 'README of github.com/johbar/text-extraction-service', but was %s", metadata.Title)
	}
	var buf bytes.Buffer
	if err := d.StreamText(&buf); err != nil {
		t.Fatal(err)
	}
	txt := buf.String()
	t.Logf("'%s'", txt)
	if !strings.HasPrefix(txt, beginning) {
		t.Errorf("Extracted content did not start as expected")
	}
	if !strings.HasSuffix(txt, lastLine) {
		t.Errorf("Extracted content did not end as expected")
	}
	if strings.Contains(txt, "HYPERLINK") {
		t.Errorf("Extracted content unexpectedly contains raw HYPERLINK field instruction")
	}
	for _, want := range []string{
		"Google Chromium's PDFium",
		"Free Desktops Poppler",
		"Artifex' MuPDF",
		"by Tesseract OCR",
		"PDFium: Apache-2",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("Extracted content missing %q", want)
		}
	}
}

func TestFieldFilter(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "hyperlink field",
			in:   "PDFium: \x13 HYPERLINK \"https://pdfium.googlesource.com/pdfium/+/master/LICENSE\" \x14Apache-2\x15",
			want: "PDFium: Apache-2",
		},
		{
			name: "field without separator",
			in:   "A\x13 PAGE \x15B",
			want: "AB",
		},
		{
			name: "nested field inside instruction",
			in:   "\x13 IF \x13 PAGE \x141\x15 = 1 \"yes\" \x14yes\x15",
			want: "yes",
		},
		{
			name: "nested field inside result",
			in:   "\x13 HYPERLINK \"https://example.com\" \x14See \x13 REF sec2 \x14Section 2\x15\x15",
			want: "See Section 2",
		},
		{
			name: "duplicate separator in field",
			in:   "\x13 HYPERLINK \"https://example.com\" \x14one\x14two\x15",
			want: "onetwo",
		},
		{
			name: "unmatched separator and end at depth zero",
			in:   "A\x14B\x15C",
			want: "ABC",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fields fieldFilter
			var buf bytes.Buffer
			if err := writeW1252(&buf, []byte(tc.in), &fields); err != nil {
				t.Fatal(err)
			}
			if got := buf.String(); got != tc.want {
				t.Errorf("writeW1252: got %q, want %q", got, tc.want)
			}

			fields = fieldFilter{}
			buf.Reset()
			u16 := utf16.Encode([]rune(tc.in))
			raw := make([]byte, len(u16)*2)
			for i, v := range u16 {
				binary.LittleEndian.PutUint16(raw[i*2:], v)
			}
			if err := writeUTF16LE(&buf, raw, &fields); err != nil {
				t.Fatal(err)
			}
			if got := buf.String(); got != tc.want {
				t.Errorf("writeUTF16LE: got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFieldFilterAcrossPieces(t *testing.T) {
	var fields fieldFilter
	var buf bytes.Buffer

	if err := writeW1252(&buf, []byte("See \x13 HYPERLINK \"https://"), &fields); err != nil {
		t.Fatal(err)
	}
	part2 := utf16.Encode([]rune("example.com\" \x14café\x15!"))
	raw := make([]byte, len(part2)*2)
	for i, v := range part2 {
		binary.LittleEndian.PutUint16(raw[i*2:], v)
	}
	if err := writeUTF16LE(&buf, raw, &fields); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "See café!"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
