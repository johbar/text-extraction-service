package pdf

import (
	"fmt"
	"strings"
	"testing"
)

func TestStructureIndexDoesNotPopulateObjectCache(t *testing.T) {
	d := newPoolTestDoc()
	defer d.Close()
	d.trailer = Dict{"Root": Ref{Num: 1}}
	d.objCache[1] = Dict{"StructTreeRoot": Ref{Num: 2}}
	var data strings.Builder
	add := func(n int, body string) {
		d.xref.entries[n] = &xrefEntry{offset: int64(data.Len())}
		fmt.Fprintf(&data, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	// The unused inline name tree precedes both fields we need. Its strings
	// and nested dictionaries contain misleading delimiters and key names.
	add(2, `<< /Type /StructTreeRoot /IDTree << /Kids [
		<< /Names [(>> ] /K) 30 0 R <4142> 31 0 R] /K 100 >>
	] >> /RoleMap 20 0 R /K [3 0 R 4 0 R] /ParentTree 5 0 R >>`)
	add(3, "<< /Pg 7 0 R /K 12 /ActualText (first) >>")
	add(4, "<< /Pg 7 0 R /K 0 /ActualText <feff00ad> >>")
	add(5, "<< /Nums [9 6 0 R] >>")
	add(6, "[4 0 R]")
	d.data = []byte(data.String())
	page := Ref{Num: 7}
	order := BuildMCIDOrder(d, page)
	if len(order) != 2 || order[12] != 0 || order[0] != 1 || BuildMCIDMap(d, page)[12] != "first" {
		t.Fatalf("unexpected structure index %+v", d.structIndex())
	}
	if len(d.objCache) != 1 {
		t.Fatalf("cached %d extra objects during the walk", len(d.objCache)-1)
	}
	pg := &Page{doc: d, ref: page, dict: Dict{"StructParents": Integer(9)}}
	if !pg.hasSoftHyphenParent(pg.structureParents(), 0) {
		t.Fatal("lost direct parent association")
	}
	for _, n := range []int{2, 3, 4, 6} {
		if _, ok := d.objCache[n]; ok {
			t.Errorf("page-local lookup retained object %d", n)
		}
	}
	root, err := d.Resolve(Ref{Num: 2})
	if err != nil || root.(Dict)["IDTree"] == nil {
		t.Fatalf("normal resolution lost the ID tree, err = %v", err)
	}
}

func TestStructureReaderCompressedObjects(t *testing.T) {
	d := newPoolTestDoc()
	defer d.Close()
	var data strings.Builder
	var kids Array
	// Visit more object streams than fit in the document's window.
	for i := 1; i <= 20; i++ {
		num := 100 + i
		body := fmt.Sprintf("%d 0 << /Pg 50 0 R /K %d >>", num, i)
		d.xref.entries[i] = &xrefEntry{offset: int64(data.Len())}
		fmt.Fprintf(&data, "%d 0 obj\n<< /Type /ObjStm /Length %d /N 1 /First 6 >>\nstream\n%s\nendstream\nendobj\n", i, len(body), body)
		d.xref.entries[num] = &xrefEntry{compressed: true, objStmNum: i}
		kids = append(kids, Ref{Num: num})
	}
	d.data = []byte(data.String())
	idx := newStructWalker(d).indexRoot(Dict{"K": kids})
	if ranks := idx.order[Ref{Num: 50}]; len(ranks) != len(kids) || ranks[20] != 19 {
		t.Fatalf("ranks = %v", ranks)
	}
	if len(d.objCache) != 0 || len(d.stmCache) != 0 {
		t.Fatal("structure walk retained compressed objects or streams")
	}
	if len(d.structureStreams.entries) != 16 || d.structureStreams.get(1) != nil || d.structureStreams.get(20) == nil {
		t.Fatal("expected eviction of the oldest decoded streams")
	}
	if obj, err := d.Resolve(Ref{Num: 120}); err != nil || obj.(Dict)["K"] != Integer(20) || len(d.stmCache) != 0 {
		t.Fatalf("ordinary resolution did not reuse a decoded stream, err = %v", err)
	}
	if _, err := d.Resolve(Ref{Num: 101}); err != nil || len(d.stmCache) != 1 {
		t.Fatalf("ordinary compressed resolution failed, err = %v", err)
	}
	d.Close()
	if d.structureStreams.entries != nil {
		t.Fatal("document retained structure streams after close")
	}
}

func TestStructureStreamByteLimit(t *testing.T) {
	var cache structureStreams
	data := make([]byte, 16<<20)
	cache.add(&decodedObjStream{num: 1, data: data})
	cache.add(&decodedObjStream{num: 2, data: data})
	if cache.get(1) == nil || cache.get(2) == nil {
		t.Fatal("eviction before reaching 32 MiB")
	}
	cache.add(&decodedObjStream{num: 3, offsets: []int{0}})
	if cache.get(1) != nil || cache.get(2) == nil || cache.get(3) == nil {
		t.Fatal("header offsets did not count toward byte limit")
	}
}

func TestStructureWalkLimitsDiscardPartialIndex(t *testing.T) {
	root := Dict{
		"K": Array{
			Dict{"Pg": Ref{Num: 5}, "K": Integer(1), "ActualText": String("A")},
			Dict{"K": Integer(2), "ActualText": String("B")},
		},
		"ParentTree": Ref{Num: 7},
	}
	for _, limit := range []string{"nodes", "mcids", "text", "depth"} {
		t.Run(limit, func(t *testing.T) {
			tree := Dict{"K": root["K"], "ParentTree": root["ParentTree"]}
			w := newStructWalker(nil)
			switch limit {
			case "nodes":
				w.nodesLeft = 4
			case "mcids":
				w.mcidsLeft = 1
			case "text":
				w.textLeft = 1
			case "depth":
				var deep Object = Integer(3)
				for range 257 {
					deep = Array{deep}
				}
				tree["K"] = append(tree["K"].(Array), deep)
			}
			idx := w.indexRoot(tree)
			if len(idx.order)+len(idx.mcidMaps)+len(idx.covered)+len(idx.orphanOrder)+len(idx.orphanMCIDs) != 0 || idx.orphanCovered || idx.parentTree != nil {
				t.Fatal("partial index published after reaching traversal limit")
			}
		})
	}
}

func TestStructureWalkCyclesAndSharedSubtrees(t *testing.T) {
	d := newPoolTestDoc()
	defer d.Close()
	child := Ref{Num: 8}
	d.objCache[8] = Array{child, child, Integer(7)}
	p1, p2 := Ref{Num: 1}, Ref{Num: 2}
	root := Dict{"K": Array{
		Dict{"Pg": p1, "ActualText": String("one"), "K": child},
		Dict{"Pg": p2, "ActualText": String("two"), "K": child},
	}}
	w := newStructWalker(d)
	w.nodesLeft = 12
	idx := w.indexRoot(root)
	if idx.mcidMaps[p1][7] != "one" || idx.mcidMaps[p2][7] != "two" {
		t.Fatalf("shared subtree lost page context: %v", idx.mcidMaps)
	}
}

func TestStructureWalkScratchIsolation(t *testing.T) {
	d := newPoolTestDoc()
	defer d.Close()
	var data strings.Builder
	add := func(n int, body string) {
		d.xref.entries[n] = &xrefEntry{offset: int64(data.Len())}
		fmt.Fprintf(&data, "%d 0 obj\n%s\nendobj\n", n, body)
	}
	// Descending to 2 can reuse the outer map of 1. The nested dictionary
	// and the inherited page and text must survive that descent.
	add(1, "<< /Pg 7 0 R /ActualText (parent) /K [2 0 R << /K 3 >> 4 0 R] >>")
	add(2, "<< /K 2 /ActualText (child) >>")
	cached := Dict{"K": Integer(4)}
	d.objCache[4] = cached
	add(5, "<< /Pg 8 0 R /K 5 >>")
	d.data = []byte(data.String())
	idx := newStructWalker(d).indexRoot(Dict{"K": Array{Ref{Num: 1}, Ref{Num: 5}}})
	text := idx.mcidMaps[Ref{Num: 7}]
	if len(text) != 3 || text[2] != "child" || text[3] != "parent" || text[4] != "parent" {
		t.Fatalf("incorrect inheritance after nested walk: %v", text)
	}
	page := Ref{Num: 8}
	if len(idx.order[page]) != 1 || len(idx.mcidMaps[page]) != 0 {
		t.Fatalf("unexpected sibling order or text: %v, %v", idx.order[page], idx.mcidMaps[page])
	}
	if len(cached) != 1 || cached["K"] != Integer(4) {
		t.Fatalf("cached dictionary modified: %v", cached)
	}
}
