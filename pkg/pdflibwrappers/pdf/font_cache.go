package pdf

// Adjacent pages often reuse the same font objects. Keep a small FIFO of
// templates since large documents can contain thousands of distinct subsets.
// Resource names are local to a page or Form XObject and cannot serve as keys.
type fontCache struct {
	entries [32]struct {
		ref  Ref
		font *Font
	}
	next int
}

func (c *fontCache) lookup(ref Ref) *Font {
	for _, entry := range c.entries {
		if entry.ref == ref && entry.font != nil {
			return entry.font
		}
	}
	return nil
}

// Widths and CMaps are immutable after parsing. Each page needs its own
// exported fields and lazy outline state, including the first page to use
// the font. Only copy freshly loaded fonts or untouched templates.
func (f *Font) clone() *Font {
	clone := *f
	if f.outlines != nil {
		outlines := *f.outlines
		clone.outlines = &outlines
	}
	return &clone
}

func (d *Document) cachedFont(ref Ref) *Font {
	d.mu.RLock()
	template := d.fonts.lookup(ref)
	d.mu.RUnlock()
	if template == nil {
		return nil
	}
	return template.clone()
}

func (d *Document) cacheFont(ref Ref, font *Font) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Font loading resolves other objects outside the lock. Another page
	// may already have populated this entry in the meantime.
	c := &d.fonts
	if c.lookup(ref) != nil {
		return
	}
	c.entries[c.next].ref = ref
	c.entries[c.next].font = font.clone()
	c.next = (c.next + 1) % len(c.entries)
}
