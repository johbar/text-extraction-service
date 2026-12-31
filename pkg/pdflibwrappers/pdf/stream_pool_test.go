package pdf

import (
	"bytes"
	"compress/zlib"
	"errors"
	"testing"
)

func TestZlibReaderReuse(t *testing.T) {
	compress := func(s string) []byte {
		t.Helper()
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	p := newPoolSet()
	readers := &recordingPool{newFn: func() any { return new(zlibDecoder) }}
	p.zlibReader = readers
	good := compress("abc")
	checkGood := func(t *testing.T) *zlibDecoder {
		t.Helper()
		got, err := flateDecodeLimited(good, nil, p, 3)
		if err != nil || string(got) != "abc" || len(readers.items) != 1 {
			t.Fatalf("decoded %q, err = %v, pooled readers = %d", got, err, len(readers.items))
		}
		d := readers.items[0].(*zlibDecoder)
		if d.src.Size() != 0 {
			t.Fatal("pooled decoder retains input")
		}
		return d
	}
	d := checkGood(t)
	original := d.reader
	params := Dict{"Predictor": Integer(12), "Columns": Integer(2)}
	got, err := flateDecode(compress("\x01A\x01"), params, p)
	if err != nil || string(got) != "AB" {
		t.Fatalf("predictor after reset = %q, %v", got, err)
	}
	if len(readers.items) != 1 || readers.items[0] != d || d.reader != original || d.src.Size() != 0 {
		t.Fatal("decoder was replaced or retained input")
	}

	corrupt := bytes.Clone(good)
	corrupt[len(corrupt)-1] ^= 1
	for _, tc := range []struct {
		name    string
		data    []byte
		want    string
		wantErr error
	}{
		{"header", []byte("bad"), "", zlib.ErrHeader},
		{"checksum", corrupt, "", zlib.ErrChecksum},
		{"truncated", good[:len(good)-2], "abc", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkGood(t)
			got, err := flateDecode(tc.data, nil, p)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if string(got) != tc.want || len(readers.items) != 0 {
				t.Fatalf("decoded %q, pooled readers = %d", got, len(readers.items))
			}
		})
	}
	checkGood(t)
	if got, err := flateDecodeLimited(good, nil, p, 2); err == nil || got != nil || len(readers.items) != 0 {
		t.Fatalf("limit exceeded, got %q, err = %v, pooled readers = %d", got, err, len(readers.items))
	}
	checkGood(t)
}
