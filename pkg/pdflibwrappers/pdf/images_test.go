package pdf

import (
	"bytes"
	"compress/zlib"
	"image/color"
	"image/png"
	"testing"
)

func TestOCRImagePackedGrayscale(t *testing.T) {
	d := &Document{pools: newPools()}
	encoded, err := d.ocrImage(&Stream{
		D: Dict{
			"Width": Integer(3), "Height": Integer(2), "BitsPerComponent": Integer(1),
			"ColorSpace": Name("DeviceGray"), "Decode": Array{Integer(1), Integer(0)},
		},
		Raw: []byte{0b10100000, 0b01000000},
	})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []uint8{0, 255, 0, 255, 0, 255} {
		got := color.GrayModel.Convert(img.At(i%3, i/3)).(color.Gray).Y
		if got != want {
			t.Errorf("pixel %d = %d, want %d", i, got, want)
		}
	}
}

func TestOCRImageFlateRGBPredictor(t *testing.T) {
	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	// PNG Sub predictor. The second pixel adds (10, 20, 30) to the first.
	if _, err := zw.Write([]byte{1, 50, 60, 70, 10, 20, 30}); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	d := &Document{pools: newPools()}
	encoded, err := d.ocrImage(&Stream{
		D: Dict{
			"Width": Integer(2), "Height": Integer(1), "BitsPerComponent": Integer(8),
			"ColorSpace": Name("DeviceRGB"), "Filter": Array{Name("FlateDecode")},
			"DecodeParms": Array{Dict{"Predictor": Integer(15), "Colors": Integer(3), "Columns": Integer(2)}},
		},
		Raw: compressed.Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	for x, want := range []color.RGBA{{50, 60, 70, 255}, {60, 80, 100, 255}} {
		if got := color.RGBAModel.Convert(img.At(x, 0)); got != want {
			t.Errorf("pixel %d = %v, want %v", x, got, want)
		}
	}
}

func TestWalkImagesDeduplicatesNestedForms(t *testing.T) {
	img := &Stream{D: Dict{"Subtype": Name("Image")}}
	form := &Stream{D: Dict{"Subtype": Name("Form")}}
	form.D["Resources"] = Dict{"XObject": Dict{"Scan": img, "Cycle": form}}
	pg := &Page{
		doc:       &Document{},
		Resources: Dict{"XObject": Dict{"A": form, "B": form}},
	}
	if !pg.HasImages() {
		t.Fatal("expected to detect the image inside a Form XObject")
	}
	var images []*Stream
	if err := pg.walkImages(func(st *Stream) bool {
		images = append(images, st)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if len(images) != 1 || images[0] != img {
		t.Fatalf("expected one reference to the shared image, got %v", images)
	}
}
