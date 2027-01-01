package pdf

import "fmt"

// Keep a bounded window of decoded object streams across pages. A stream
// can hold thousands of unrelated dictionaries and parent arrays. Parsing
// only the referenced object avoids both retaining them all and repeatedly
// inflating the same stream for page-local parent lookups.
type structureStreams struct {
	entries []*decodedObjStream
	bytes   int
}

func (s *decodedObjStream) size() int {
	return len(s.data) + 8*(len(s.nums)+len(s.offsets))
}

func (c *structureStreams) get(num int) *decodedObjStream {
	for _, s := range c.entries {
		if s.num == num {
			return s
		}
	}
	return nil
}

func (c *structureStreams) add(s *decodedObjStream) {
	const maxBytes = 32 << 20
	size := s.size()
	if size > maxBytes || c.get(s.num) != nil {
		return
	}
	for len(c.entries) >= 16 || c.bytes+size > maxBytes {
		c.bytes -= c.entries[0].size()
		c.entries[0] = nil
		c.entries = c.entries[1:]
	}
	c.entries = append(c.entries, s)
	c.bytes += size
}

// The zero value reads a complete, independently owned object. Neither
// partial roots nor scratch dictionaries may enter the document caches.
type structureRead struct {
	root    bool
	scratch Dict
}

// Structure elements are normally read once. Consult the document caches,
// but don't populate them with every dictionary visited by the tree walk.
func (d *Document) structureObject(obj Object) Object {
	return d.readStructureObject(obj, structureRead{})
}

func (d *Document) readStructureObject(obj Object, opts structureRead) Object {
	ref, ok := obj.(Ref)
	if !ok {
		return obj
	}
	d.mu.RLock()
	cached, ok := d.objCache[ref.Num]
	d.mu.RUnlock()
	if ok {
		return cached
	}
	e, exists := d.xref.lookup(ref.Num)
	if !exists || e.free {
		return nil
	}
	if e.compressed {
		d.stmMu.Lock()
		cached := d.stmCache[e.objStmNum]
		stream := d.structureStreams.get(e.objStmNum)
		d.stmMu.Unlock()
		if cached != nil {
			o, _ := cached.object(&e)
			return o
		}
		if stream == nil {
			var err error
			stream, err = d.decodeObjStm(e.objStmNum)
			if err != nil {
				return nil
			}
			d.stmMu.Lock()
			d.structureStreams.add(stream)
			d.stmMu.Unlock()
		}
		o, _ := stream.object(d, e.objStmIdx, opts)
		return o
	}
	if e.offset < 0 || e.offset >= int64(len(d.data)) {
		return nil
	}
	p := NewParser(d.data, int(e.offset), d)
	p.skipObjectHeader()
	return p.readStructureValue(opts)
}

func (s *decodedObjStream) object(d *Document, i int, opts structureRead) (Object, error) {
	if i < 0 || i >= len(s.offsets) {
		return Null{}, fmt.Errorf("pdf: ObjStm %d: index %d out of range", s.num, i)
	}
	offset := s.offsets[i]
	if offset < 0 || offset >= len(s.data) {
		return nil, nil // skip corrupt entries
	}
	p := NewParser(s.data, offset, d)
	return p.readStructureValue(opts), nil
}

func (p *Parser) readStructureValue(opts structureRead) Object {
	if opts.root {
		if p.next().Kind != TokDictOpen {
			return nil
		}
		return readStructureRoot(p)
	}
	t := p.next()
	if t.Kind == TokDictOpen && opts.scratch != nil {
		value, _ := p.parseDictOrStream(false, opts.scratch)
		return value
	}
	value, err := p.parseFromToken(t, false)
	if err != nil {
		return nil
	}
	return value
}

// A StructTreeRoot can contain an enormous inline /IDTree. Only extract
// the two keys needed for text. Never publish this partial dictionary in
// the object cache, as Resolve must still return the complete object.
func readStructureRoot(p *Parser) Dict {
	root := make(Dict, 2)
	for len(root) < 2 {
		key := p.next()
		if key.Kind != TokName {
			break
		}
		name := Name(key.Bytes)
		t := p.next()
		if name != "K" && name != "ParentTree" && (t.Kind == TokDictOpen || t.Kind == TokArrayOpen) {
			// Skip a nested value token by token. Delimiters in strings or
			// comments must not be mistaken for closing brackets.
			for depth := 1; depth > 0; {
				token := p.next()
				switch token.Kind {
				case TokDictOpen, TokArrayOpen:
					depth++
				case TokDictClose, TokArrayClose:
					depth--
				case TokEOF, TokError:
					return root
				case TokKeyword:
					if len(token.Bytes) == 0 {
						return root
					}
				}
			}
			continue
		}
		value, err := p.parseFromToken(t, false)
		if err != nil {
			break
		}
		if name == "K" || name == "ParentTree" {
			root[name] = value
		}
	}
	return root
}
