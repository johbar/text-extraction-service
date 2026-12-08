//go:build !static

package pdfium_purego

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"io"
	"math"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	ocrDPI           = 300
	maxOCRSide       = 4096
	pdfiumBitmapGray = 1
	pdfiumRenderGray = 0x08
)

type pageRenderer struct {
	width   func(page) float64
	height  func(page) float64
	create  func(width, height, format int32, buffer unsafe.Pointer, stride int32) uintptr
	destroy func(uintptr)
	fill    func(bitmap uintptr, left, top, width, height int32, color uint32)
	render  func(bitmap uintptr, p page, left, top, width, height, rotation, flags int32)
	buffer  func(uintptr) unsafe.Pointer
	stride  func(uintptr) int32
}

var ocrRenderer *pageRenderer

func loadOCRRenderer(lib uintptr) *pageRenderer {
	r := new(pageRenderer)
	for _, binding := range []struct {
		name string
		fn   any
	}{
		{"FPDF_GetPageWidth", &r.width},
		{"FPDF_GetPageHeight", &r.height},
		{"FPDFBitmap_CreateEx", &r.create},
		{"FPDFBitmap_Destroy", &r.destroy},
		{"FPDFBitmap_FillRect", &r.fill},
		{"FPDF_RenderPageBitmap", &r.render},
		{"FPDFBitmap_GetBuffer", &r.buffer},
		{"FPDFBitmap_GetStride", &r.stride},
	} {
		symbol, err := purego.Dlsym(lib, binding.name)
		if err != nil || symbol == 0 {
			return nil
		}
		purego.RegisterFunc(binding.fn, symbol)
	}
	return r
}

// OCRImages renders the requested page using the existing PDFium document.
func (d *Document) OCRImages(index int) ([]io.Reader, error) {
	if ocrRenderer == nil {
		return nil, errors.ErrUnsupported
	}
	img, err := ocrRenderer.renderPage(d, index)
	if err != nil {
		return nil, err
	}
	var encoded bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&encoded, img); err != nil {
		return nil, err
	}
	return []io.Reader{&encoded}, nil
}

func (r *pageRenderer) renderPage(d *Document, index int) (*image.Gray, error) {
	if index < 0 || index >= d.pages {
		return nil, errors.New("pdfium: OCR page index out of range")
	}
	Lock.Lock()
	defer Lock.Unlock()
	defer runtime.KeepAlive(d)

	p := FPDF_LoadPage(d.handle, int32(index))
	if p == 0 {
		return nil, errors.New("pdfium: cannot load OCR page")
	}
	defer FPDF_ClosePage(p)

	width, height := r.width(p), r.height(p)
	if !(width > 0 && height > 0) || math.IsInf(width, 0) || math.IsInf(height, 0) {
		return nil, errors.New("pdfium: invalid OCR page dimensions")
	}
	scale := min(float64(ocrDPI)/72, maxOCRSide/max(width, height))
	w := int32(min(maxOCRSide, max(1, math.Ceil(width*scale))))
	h := int32(min(maxOCRSide, max(1, math.Ceil(height*scale))))

	bitmap := r.create(w, h, pdfiumBitmapGray, nil, 0)
	if bitmap == 0 {
		return nil, errors.New("pdfium: cannot allocate OCR bitmap")
	}
	defer r.destroy(bitmap)
	r.fill(bitmap, 0, 0, w, h, 0xffffffff)
	r.render(bitmap, p, 0, 0, w, h, 0, pdfiumRenderGray)

	stride, buffer := int(r.stride(bitmap)), r.buffer(bitmap)
	if buffer == nil || stride < int(w) || stride > maxOCRSide {
		return nil, errors.New("pdfium: invalid OCR bitmap buffer")
	}
	pixels := unsafe.Slice((*byte)(buffer), stride*int(h))
	img := image.NewGray(image.Rect(0, 0, int(w), int(h)))
	for y := range int(h) {
		copy(img.Pix[y*img.Stride:(y+1)*img.Stride], pixels[y*stride:y*stride+int(w)])
	}
	return img, nil
}
