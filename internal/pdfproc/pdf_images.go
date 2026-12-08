// Package pdfproc implements a limited set of operations to process PDFs
package pdfproc

import (
	"bytes"
	"context"
	"io"
	"os"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

type PdfMetaData struct {
	Created, Modified      time.Time
	Author, Title, Subject string
	PageCount              int
}

var pdfConf *model.Configuration

func init() {
	pdfConf = model.NewDefaultConfiguration()
	pdfConf.ValidateLinks = false
	pdfConf.Offline = true
	pdfConf.Cmd = model.EXTRACTIMAGES
}

// ParseForImageExtraction parses a PDF file in-memory for extracting images
func ParseForImageExtraction(pdfData []byte) (*model.Context, error) {
	var ctx *model.Context
	rs := bytes.NewReader(pdfData)
	ctx, err := api.ReadValidateAndOptimize(context.Background(), rs, pdfConf, nil)
	if err != nil {
		return nil, err
	}
	return ctx, nil
}

// ParsePathForImageExtraction parses a PDF file on-disk for extracting images
func ParsePathForImageExtraction(path string) (*model.Context, error) {
	var ctx *model.Context
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ctx, err = api.ReadValidateAndOptimize(context.Background(), f, pdfConf, nil)
	if err != nil {
		return nil, err
	}
	return ctx, nil
}

func GetImages(ctx *model.Context, page int) ([]io.Reader, error) {
	// pdfcpu page numbers start at 1, ours at 0
	images, err := pdfcpu.ExtractPageImages(context.Background(), ctx, page+1, false)
	if err != nil {
		return nil, err
	}

	imgSlice := make([]io.Reader, 0, len(images))
	for _, img := range images {
		imgSlice = append(imgSlice, img)
	}
	return imgSlice, nil
}
