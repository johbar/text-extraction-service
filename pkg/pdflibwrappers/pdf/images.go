package pdf

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"slices"
)

const (
	maxOCRImagePixels = 32 * 1024 * 1024
	maxOCRPageBytes   = 64 * 1024 * 1024
	maxOCRXObjects    = 4096
)

// HasImages reports whether the page or a Form XObject has image resources.
func (pg *Page) HasImages() bool {
	found := false
	_ = pg.walkImages(func(*Stream) bool {
		found = true
		return false
	})
	return found
}

// walkImages walks the same resources for detection and extraction. Streams
// shared by multiple resources are visited once.
func (pg *Page) walkImages(visit func(*Stream) bool) error {
	seen := make(map[*Stream]bool)
	remaining := maxOCRXObjects
	var walk func(Dict, int) (bool, error)
	walk = func(resources Dict, depth int) (bool, error) {
		dir, err := pg.doc.DictGet(resources, "XObject")
		if err != nil {
			return false, err
		}
		xobjects := pg.doc.resolveToDict(dir)
		if depth > 16 || len(xobjects) > remaining {
			return false, errors.ErrUnsupported
		}
		remaining -= len(xobjects)
		var walkErr error
		for _, name := range slices.Sorted(maps.Keys(xobjects)) {
			obj, err := pg.doc.DictGet(xobjects, name)
			if err != nil {
				walkErr = errors.Join(walkErr, err)
				continue
			}
			st, ok := obj.(*Stream)
			if !ok || seen[st] {
				continue
			}
			seen[st] = true
			switch asName(dictGet(st.D, "Subtype")) {
			case "Image":
				if !visit(st) {
					return false, nil
				}
			case "Form":
				formResources, err := pg.doc.DictGet(st.D, "Resources")
				if err != nil {
					walkErr = errors.Join(walkErr, err)
					continue
				}
				// Forms with no resources use the parent's resources,
				// which this walk already visits.
				if resources, ok := formResources.(Dict); ok {
					completed, err := walk(resources, depth+1)
					if !completed {
						return false, err
					}
					walkErr = errors.Join(walkErr, err)
				}
			}
		}
		return true, walkErr
	}
	_, err := walk(pg.Resources, 0)
	return err
}

// OCRImages extracts standalone images from an open document. If an image
// requires unsupported PDF semantics, let the caller retry the entire page.
func (d *Document) OCRImages(index int) ([]io.Reader, error) {
	pg, err := d.Page(index)
	if err != nil {
		return nil, err
	}
	defer pg.Close()

	var images []io.Reader
	var imageErr error
	remaining := maxOCRPageBytes
	err = pg.walkImages(func(st *Stream) bool {
		var data []byte
		data, imageErr = d.ocrImage(st)
		if imageErr != nil {
			return false
		}
		if len(data) > remaining {
			imageErr = errors.ErrUnsupported
			return false
		}
		remaining -= len(data)
		images = append(images, bytes.NewReader(data))
		return true
	})
	if err = errors.Join(err, imageErr); err != nil {
		return nil, fmt.Errorf("native PDF OCR images: %w", errors.Join(errors.ErrUnsupported, err))
	}
	return images, nil
}

func (d *Document) ocrImage(st *Stream) ([]byte, error) {
	if len(st.Raw) > maxOCRPageBytes || st.D["Mask"] != nil || st.D["ImageMask"] == Boolean(true) {
		return nil, errors.ErrUnsupported
	}
	w, h, err := imageDimensions(st)
	if err != nil {
		return nil, err
	}
	if err := d.checkOpaqueImageMask(st, w, h); err != nil {
		return nil, err
	}

	filter, parms, err := d.imageFilter(st)
	if err != nil {
		return nil, err
	}
	if filter == "DCTDecode" || filter == "DCT" {
		if st.D["Decode"] != nil || parms != nil {
			return nil, errors.ErrUnsupported
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(st.Raw))
		if err != nil {
			return nil, err
		}
		if cfg.Width != w || cfg.Height != h {
			return nil, errors.New("JPEG dimensions differ from PDF image dimensions")
		}
		switch cfg.ColorModel.Convert(color.White).(type) {
		case color.Gray:
			if asName(st.D["ColorSpace"]) == "DeviceGray" {
				return bytes.Clone(st.Raw), nil
			}
		case color.RGBA, color.YCbCr:
			if asName(st.D["ColorSpace"]) == "DeviceRGB" {
				return bytes.Clone(st.Raw), nil
			}
		}
		return nil, errors.ErrUnsupported
	}

	var img image.Image
	switch asName(st.D["ColorSpace"]) {
	case "DeviceGray":
		img, err = d.grayImage(st, filter, parms, w, h)
	case "DeviceRGB":
		if asInt(st.D["BitsPerComponent"]) != 8 || st.D["Decode"] != nil {
			return nil, errors.ErrUnsupported
		}
		var pixels []byte
		pixels, err = d.imagePixels(st, filter, parms, w, h, 3, 8)
		if err == nil {
			rgb := image.NewRGBA(image.Rect(0, 0, w, h))
			for i := range w * h {
				copy(rgb.Pix[i*4:i*4+3], pixels[i*3:i*3+3])
				rgb.Pix[i*4+3] = 255
			}
			img = rgb
		}
	default:
		return nil, errors.ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	var encoded bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&encoded, img); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

func imageDimensions(st *Stream) (int, int, error) {
	w, h := asInt(st.D["Width"]), asInt(st.D["Height"])
	if w < 1 || h < 1 || w > maxOCRImagePixels/h {
		return 0, 0, errors.New("invalid or oversized PDF image dimensions")
	}
	return int(w), int(h), nil
}

func (d *Document) imageFilter(st *Stream) (Name, Dict, error) {
	filter, err := d.DictGet(st.D, "Filter")
	if err != nil {
		return "", nil, err
	}
	if _, ok := filter.(Null); ok {
		return "", nil, nil
	}
	if filters, ok := filter.(Array); ok && len(filters) == 1 {
		filter = filters[0]
	}
	name, ok := filter.(Name)
	if !ok {
		return "", nil, errors.ErrUnsupported
	}
	parms, err := d.DictGet(st.D, "DecodeParms")
	if err != nil {
		return "", nil, err
	}
	if a, ok := parms.(Array); ok && len(a) == 1 {
		parms, err = d.DictGet(Dict{"DecodeParms": a[0]}, "DecodeParms")
		if err != nil {
			return "", nil, err
		}
	}
	switch parms := parms.(type) {
	case Dict:
		return name, parms, nil
	case Null:
		return name, nil, nil
	default:
		return "", nil, errors.ErrUnsupported
	}
}

func (d *Document) checkOpaqueImageMask(st *Stream, w, h int) error {
	mask, err := d.DictGet(st.D, "SMask")
	if err != nil {
		return err
	}
	switch mask := mask.(type) {
	case Null:
		return nil
	case Name:
		if mask == "None" {
			return nil
		}
	case *Stream:
		if len(mask.Raw) > maxOCRPageBytes || asName(mask.D["ColorSpace"]) != "DeviceGray" ||
			asInt(mask.D["Width"]) != int64(w) || asInt(mask.D["Height"]) != int64(h) ||
			mask.D["Matte"] != nil {
			return errors.ErrUnsupported
		}
		filter, parms, err := d.imageFilter(mask)
		if err != nil {
			return err
		}
		img, err := d.grayImage(mask, filter, parms, w, h)
		if err != nil {
			return err
		}
		for _, value := range img.Pix {
			if value != 255 {
				return errors.ErrUnsupported
			}
		}
		return nil
	}
	return errors.ErrUnsupported
}

func (d *Document) grayImage(st *Stream, filter Name, parms Dict, w, h int) (*image.Gray, error) {
	bits := int(asInt(st.D["BitsPerComponent"]))
	switch bits {
	case 1, 2, 4, 8:
	default:
		return nil, errors.ErrUnsupported
	}
	var invert bool
	if decode := st.D["Decode"]; decode != nil {
		values, ok := decode.(Array)
		if !ok || len(values) != 2 {
			return nil, errors.ErrUnsupported
		}
		switch {
		case values[0] == Integer(0) && values[1] == Integer(1):
		case values[0] == Integer(1) && values[1] == Integer(0):
			invert = true
		default:
			return nil, errors.ErrUnsupported
		}
	}
	pixels, err := d.imagePixels(st, filter, parms, w, h, 1, bits)
	if err != nil {
		return nil, err
	}
	if bits == 8 && !invert {
		return &image.Gray{Pix: pixels, Stride: w, Rect: image.Rect(0, 0, w, h)}, nil
	}
	img := image.NewGray(image.Rect(0, 0, w, h))
	rowBytes := (w*bits + 7) / 8
	maxSample := (1 << bits) - 1
	for y := range h {
		for x := range w {
			bit := x * bits
			sample := int(pixels[y*rowBytes+bit/8]>>(8-bits-bit%8)) & maxSample
			value := uint8(sample * 255 / maxSample)
			if invert {
				value = 255 - value
			}
			img.Pix[y*w+x] = value
		}
	}
	return img, nil
}

func (d *Document) imagePixels(st *Stream, filter Name, parms Dict, w, h, colors, bits int) ([]byte, error) {
	rowBytes := (w*colors*bits + 7) / 8
	pixels := st.Raw
	switch filter {
	case "":
	case "FlateDecode", "Fl":
		predictor := asInt(parms["Predictor"])
		limit := int64(rowBytes) * int64(h)
		switch predictor {
		case 0, 1:
		case 2, 10, 11, 12, 13, 14, 15:
			if imageParam(parms, "Columns", 1) != int64(w) ||
				imageParam(parms, "Colors", 1) != int64(colors) ||
				imageParam(parms, "BitsPerComponent", 8) != int64(bits) {
				return nil, errors.ErrUnsupported
			}
			if predictor >= 10 {
				limit += int64(h)
			}
		default:
			return nil, errors.ErrUnsupported
		}
		var err error
		pixels, err = flateDecodeLimited(pixels, parms, d.pools, limit)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.ErrUnsupported
	}
	if len(pixels) != rowBytes*h {
		return nil, errors.New("decoded PDF image length does not match dimensions")
	}
	return pixels, nil
}

func imageParam(parms Dict, name Name, defaultValue int64) int64 {
	if value, ok := parms[name]; ok {
		return asInt(value)
	}
	return defaultValue
}
