package pdf

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Put a replacement and a deletion in a small incremental update ahead of
// the large base table. The other objects must still resolve from the base.
func TestLazyXRefIncrementalUpdate(t *testing.T) {
	var b strings.Builder
	b.WriteString("%PDF-1.5\n")
	base := b.Len()
	b.WriteString("1 0 obj\n42\nendobj\n")
	old := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n", minLazyXRefRows)
	b.WriteString("0000000000 65535 f\r\n")
	for range minLazyXRefRows - 1 {
		fmt.Fprintf(&b, "%010d 00000 n\r\n", base)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d >>\nstartxref\n%d\n%%%%EOF\n", minLazyXRefRows, old)
	replacement := b.Len()
	b.WriteString("2 1 obj\n99\nendobj\n")
	latest := b.Len()
	fmt.Fprintf(&b, "xref\n2 2\n%010d 00001 n \n0000000000 00001 f \n", replacement)
	fmt.Fprintf(&b, "trailer\n<< /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", old, latest)

	path := filepath.Join(t.TempDir(), "incremental.pdf")
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if len(d.xref.rows) != minLazyXRefRows*xrefRowBytes || len(d.xref.entries) != 2 {
		t.Fatalf("got %d lazy bytes and %d sparse entries", len(d.xref.rows), len(d.xref.entries))
	}
	for ref, want := range map[Ref]Object{
		{Num: 1}:                   Integer(42),
		{Num: 2, Gen: 1}:           Integer(99),
		{Num: 3}:                   Null{},
		{Num: minLazyXRefRows - 1}: Integer(42),
		{Num: minLazyXRefRows}:     Null{},
	} {
		got, err := d.Resolve(ref)
		if err != nil || got != want {
			t.Errorf("Resolve(%v) = %v, %v, want %v", ref, got, err, want)
		}
	}
	if e, ok := d.xref.lookup(0); !ok || !e.free || e.gen != 65535 {
		t.Errorf("free entry = %+v, found = %v", e, ok)
	}
	d.Close()
	if d.xref.rows != nil {
		t.Fatal("Close retained a view of the unmapped file")
	}
}

func TestLazyXRefMixedSections(t *testing.T) {
	// An older xref stream has a compressed entry outside the lazy range
	// and a live entry that must stay hidden behind a newer free row.
	var b strings.Builder
	b.WriteString("%PDF-1.5\n")
	old := b.Len()
	b.WriteString("1 0 obj\n<< /Type /XRef /W [1 1 1] /Index [9 2] /Length 6 >>\nstream\n")
	b.WriteString("\x02\x02\x03\x01\x40\x00\nendstream\nendobj\n")
	latest := b.Len()
	fmt.Fprintf(&b, "xref\n10 %d\n", minLazyXRefRows)
	b.WriteString("0000000000 00002 f \n")
	b.WriteString(strings.Repeat("0000000042 00007 n \n", minLazyXRefRows-1))
	b.WriteString("5000 1\n0000000099 00000 n \n")
	fmt.Fprintf(&b, "trailer\n<< /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", old, latest)
	d, err := OpenBytes([]byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if len(d.xref.rows) == 0 || len(d.xref.entries) != 2 {
		t.Fatal("expected a lazy range plus two sparse entries")
	}
	for num, want := range map[int]xrefEntry{
		9:    {compressed: true, objStmNum: 2, objStmIdx: 3},
		10:   {free: true, gen: 2},
		11:   {offset: 42, gen: 7},
		5000: {offset: 99},
	} {
		if got, ok := d.xref.lookup(num); !ok || got != want {
			t.Errorf("lookup(%d) = %+v, %v, want %+v", num, got, ok, want)
		}
	}
	for _, num := range []int{-1, 8, 10 + minLazyXRefRows} {
		if _, ok := d.xref.lookup(num); ok {
			t.Errorf("unexpected entry for %d", num)
		}
	}
}

func TestLazyXRefTruncatedSubsection(t *testing.T) {
	d := newPoolTestDoc()
	defer d.Close()
	d.data = []byte("xref\n0 2147483647\n" + strings.Repeat("0000000042 00001 n \n", minLazyXRefRows) + "0000")
	if err := d.parseXRefTable(0); err == nil {
		t.Fatal("expected truncation error")
	}
	if last, ok := d.xref.lookup(minLazyXRefRows - 1); !ok || last.offset != 42 || last.gen != 1 {
		t.Errorf("lost last complete row: %+v, %v", last, ok)
	}
	if _, ok := d.xref.lookup(minLazyXRefRows); ok {
		t.Fatal("partial row indexed")
	}
}
