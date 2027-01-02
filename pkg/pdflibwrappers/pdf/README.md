# PDF text extraction

The package reconstructs text one page at a time. It interprets PDF drawing
commands, decodes positioned text spans, chooses a reading order, then infers
spaces and line breaks. It can recover characters from embedded font outlines.
It does no OCR on page images.

## Choosing an API

| API | Result |
| --- | --- |
| `Page.ExtractString()` | Assembled page text as a UTF-8 string |
| `Page.WriteText(w)` | The same text written to an `io.Writer`, with a byte count and error |
| `Page.ExtractText()` | Individual `TextSpan` values with text, positions and font information |
| `SpansToString(spans, preserveOrder)` | Assembled text from a slice of spans |

For plain text, prefer one of the first two methods. Both use a pooled page
buffer and store span text in a shared byte array. `WriteText` avoids creating
the final page string, but still buffers the page to determine reading order.
Close each page after use and close the document when finished.

`ExtractText` applies structure-tree ordering when available. Geometric
sorting, column detection, inferred whitespace and joining split words happen
during **assembly**. To reproduce automatic ordering with `SpansToString`, pass
the boolean returned by `Page.ContentStreamOrdered()`. This runs another
extraction. A true result means to keep the supplied order, which may already
reflect the structure tree.

See [page.go](page.go) for the public entry points.

On opening a PDF, the parser keeps the first traditional cross-reference
subsection with at least 4,096 complete rows as a view of the input bytes.
It reads each 20-byte row when the object is requested. Other subsections
and cross-reference streams use a map. Newer revisions take precedence in
both cases, including entries that mark older objects as free.

### Document metadata

`Document.Metadata()` prefers XMP for each field independently, regardless
of PDF version or modification timestamps. Missing or blank values and
unparseable dates fall back to the corresponding `/Info` entries. The
reader parses the catalog XMP stream once per document, including the PDF/UA
claim. If the packet cannot be read, all standard fields use `/Info`.

| Metadata field | XMP property |
| --- | --- |
| Title, Subject | `dc:title`, `dc:description` |
| Author | `dc:creator` |
| Keywords, Producer | `pdf:Keywords`, `pdf:Producer` |
| Creator | `xmp:CreatorTool` |
| CreationDate, ModDate | `xmp:CreateDate`, `xmp:ModifyDate` |

For localized titles and descriptions, the reader selects `x-default` or
the first nonblank alternative. It joins authors in sequence order with
`; `. Dates without a time zone use UTC. `RawCreationDate`, `RawModDate` and
`Custom` always come from `/Info`. `Document.Info()` exposes the original
dictionary. `MetadataMap()` flattens line breaks for HTTP headers.

### PDF/UA and automatic artifact filtering

`Document.PDFUAPart()` and `Metadata.PDFUAPart` expose the positive ISO 14289
part number declared in the catalog's XMP metadata. Zero means no unambiguous
claim was readable. `Document.ClaimsPDFUA()` is the corresponding boolean.
The reader checks the namespace of `pdfuaid:part` in RDF attributes and
elements. It does no conformance validation. Unreadable, conflicting or
oversized packets (over 8 MiB encoded or decoded) yield zero. The result is
cached once per document.

`Document.Text` and `Document.StreamText` exclude all marked artifacts when
`Document.ClaimsPDFUA()` is true and include them otherwise. Filtering covers
nested replacement text and Form XObjects.

The page methods ignore the declaration and exclude all artifacts by default.
Use `ExtractionOptions.IncludeArtifactTypes` to choose which types to include.

```go
text, err := page.ExtractString(pdf.ExtractionOptions{
    IncludeArtifactTypes: []pdf.Name{pdf.ArtifactTypePagination},
})
```

## 1. Interpret the page

[page.go](page.go) decodes the page's content streams and concatenates them
with whitespace between streams. [content.go](content.go) interprets the
result as one sequence of drawing commands. It tracks the graphics and text
matrices, selected font, size, character and word spacing, horizontal scaling,
leading and text rise. It also follows Form XObjects with their transforms
and resources, up to 16 levels deep.

Each text-showing string can produce a span. In a `TJ` array, strings draw
text and numbers adjust the text position. Those adjustments affect the gap
between spans. They do not directly insert spaces.

The extractor advances the text matrix using glyph widths and spacing even
when a glyph is suppressed. Each span records where drawing started and ended.
Coordinates use PDF user space, where Y normally increases upwards. The
effective font size is the selected size multiplied by the square root of the
absolute determinant of the combined text and graphics transform's linear part.
This accounts for PDFs that put the font scale in the matrix.

## 2. Decode characters and marked content

[font.go](font.go) reads character codes using the font's code widths. For
each code it tries the following sources in order.

1. The font's `/ToUnicode` map, preserving mappings to multiple characters.
2. The encoding table for a simple font.
3. Recognition of embedded glyph outlines when available. The matcher compares
   shape measurements and rasterized ink patterns with bundled glyph and accent
   templates. Ambiguous commas, lowercase `l` and uppercase `I` can depend on
   nearby glyphs in drawing order, even across string boundaries.
4. Limited fallbacks, including a space for simple-font code 31 and a direct
   character-code interpretation for some composite fonts. When an embedded
   composite subset has an unrecognized outline, the extractor skips the glyph
   instead of treating its subset identifier as Unicode.

See [glyph_match.go](glyph_match.go) and [glyph_context.go](glyph_context.go).

Marked content can override this decoding. [tagged.go](tagged.go) tracks
nested `BMC` and `BDC` sequences until their matching `EMC`. A marked-content
identifier (MCID) links a sequence to the document's logical structure.

- **Artifacts.** Page extraction suppresses `/Artifact` text by default.
  Use `ExtractionOptions.IncludeArtifactTypes` to retain selected types, or
  `AllArtifactTypes` to retain all of them. Untagged headers and footers can
  still appear.
- **Replacement text.** A nonempty inline `/ActualText` takes precedence over
  a replacement found by MCID. Ordinary replacements suppress glyph output
  and emit a single logical span at `EMC`. A standalone soft hyphen receives
  special handling during assembly.
- **Structure index.** The first lookup walks the document's structure tree
  and caches page coverage, replacement text and reading-order ranks. The walk
  carries page references and replacement text down the tree. References with
  no known page provide fallback entries across pages.

The structure walk reads the root's `/K` and `/ParentTree` fields and skips
unrelated data such as inline ID trees. It releases individual structure
elements after visiting them. For compressed objects, it keeps up to 16
decoded streams per document, with a combined budget of 32 MiB including
offsets and object numbers.

The walk stops if it exceeds 4,194,304 node visits, 1,048,576 marked content
references, 65,536 distinct page references, 16 MiB of decoded replacement
text, or a nesting depth of 256. In that case the extractor discards the
partial index and uses the ordinary rules for pages without tree coverage.
Inline replacement text still applies. These limits govern structure indexing.
The input PDF, cross-reference table, and other parser allocations also
contribute to process memory.

At the end of each `BT`…`ET` text object, the extractor compares its concatenated
text with earlier objects on the page. It drops a redraw when text and initial
font size match and both starting coordinates are within 8% of that size.
This handles simulated bold and repeated clipped draws even when the producer
split the text into different strings on different passes.

## 3. Choose reading order

The first applicable rule wins for each page.

| Evidence | Order used for assembly |
| --- | --- |
| Structure tree covers the page | Apply the tree's MCID order where ranks resolve, then preserve the result. |
| No tree coverage, but at least one `BMC` or `BDC` | Preserve drawing order, even if the only marked content is an artifact. |
| Neither | Sort geometrically and look for columns. |

The presence of a document-level `/StructTreeRoot` alone does not establish
page coverage. Tree ranks follow the traversal of marked-content references
and integer `/K` children. A span without a resolved rank inherits the last
resolved rank in drawing order. Leading unresolved spans stay first. Ties
preserve drawing order. The extractor skips sorting and building a permutation
unless a resolved rank decreases. This also covers pages where no span resolves.

This explains why a footnote can follow its paragraph even when drawn at the
bottom of a page. The extractor follows the selected order without matching
footnote markers to references. It does not reconstruct paragraphs from
structure roles or join text across pages.

### Geometric order and columns

[content.go](content.go) sorts spans by descending Y, groups them into rows
relative to the first baseline of each row, then sorts each row by ascending X.
The row tolerance is half the page's mean span font size. Let **F** denote
that mean.

[grid.go](grid.go) collects stroked horizontal and vertical lines in page
coordinates. It merges touching segments and looks for rows bounded on all
four sides. Within a row it splits rectangles at complete dividers, starting
with horizontal ones. This keeps a merged heading above its child columns.
Unpainted clipping paths do not count as borders.

[table.go](table.go) groups text in each confirmed cell before reading the
next cell. Ordinary wraps inside a cell become spaces. Line-end hyphens keep
their breaks for downstream dehyphenation. A single physical row stays on
one line. On page 151 of `2001000.pdf` this keeps the pay grade label
separate from the years and the occupancy date. A frame around several
records can lack internal horizontal dividers. When drawing returns to an
earlier column on a lower line in a flat grid, assembly falls back to the
ordinary layout rules.

Outside confirmed cells the extractor also looks for a wrapped description beside several rows
of values. The first two lines must share at least three separated,
right-aligned cells. The description lines must align on the left and stay
clear of the values. If the drawing commands contain the entire description
followed by the values in row order, assembly keeps that local sequence.
For example, on page 3371 of `2001000.pdf` this keeps the three lines of
item 686 05 together before the amounts. Visible line-end hyphens remain
available to the downstream dehyphenator.

Column detection uses the entire page to estimate gutters, including the
width of table headings. Recognized tables interrupt column flow.

1. With at least eight rows, divide the horizontal extent of the text into
   buckets about `0.5 × F` wide, capped at 2,000 buckets. Count each row at
   most once per bucket touched by its spans.
2. Look for contiguous interior buckets empty in at least 80% of rows. A
   gutter must be at least `1.5 × F` wide. With zero or more than four
   qualifying gutters, keep ordinary row order.
3. Use gutter midpoints as column boundaries. Split rows at gaps greater
   than `F` and assign each group by its starting X. Buffer groups from top
   to bottom and emit columns from left to right.
4. A row reaching both text margins within `2 × F`, or continuing across a
   boundary without a large gap, flushes the pending columns and is emitted
   separately. This keeps spanning headings between the sections they divide.
5. A new label-and-description entry can also flush the columns. The row
   must follow a vertical gap of at least `3 × F`, with a gap greater than
   `F` across a boundary, a left label at least `F` wide and a right portion
   at least twice as wide as the label.

These heuristics assume predominantly horizontal, left-to-right text.
Aligned table cells can resemble columns, and marked pages bypass this
geometric correction entirely.

## 4. Assemble lines and words

Within each ordered block, the extractor applies the same rules to public
spans and to the pooled representation used by the plain-text APIs.

- Start a line when the absolute Y difference from the current line's
  baseline exceeds half the page's mean font size.
- On the same line, insert a space when the next span starts more than
  15% of its own font size beyond the previous span's end. If end coordinates
  are missing, estimate width as half a font size per Unicode code point.
- Collapse consecutive ASCII spaces. Discard a whitespace-only span that
  overprints the preceding nonblank span on the same line, allowing a small
  rounding tolerance. This avoids splitting a word when a PDF draws a space
  twice.

### Joining marked soft hyphens

[soft_hyphen.go](soft_hyphen.go) keeps a visible `-` until assembly can
check whether it marks a line wrap. The marked sequence must contain just
one hyphen glyph. A nested marked sequence invalidates the enclosing candidate.

An inline `/ActualText` equal to U+00AD marks the candidate directly.
For a structure-tree marker, the extractor follows the page's `/StructParents`
key into the `/ParentTree` number tree and indexes the resulting array by
MCID. The element must point back to this page, have that exact integer as
its sole `/K`, and contain U+00AD as its entire `/ActualText`. Reused page
MCIDs disable this lookup for the page. Form XObjects have a separate MCID
space. An inherited replacement alone cannot authorize a join.

The hyphen and following newline disappear together only when all checks pass.

- The hyphen follows a letter on the same line with no intervening space.
  Structure-tree sorting must preserve its immediate drawing-order neighbours.
- The next span starts a new line with a Unicode lowercase letter.
- Using `h = 0.6 × hyphen font size` as an estimate of glyph height, the
  next baseline lies between `h` and `3 × h` below the hyphen. The next span
  starts more than `h` to the left of the hyphen's end.
- The next font size differs by at most 20% from the hyphen's font size.

For example, on page 1 of `1801065.pdf`, `Bun-\ndestagsdrucksache` becomes
`Bundestagsdrucksache`. An uppercase continuation such as `Euro-\nGruppe`
keeps both the hyphen and the line break. Ordinary unmarked hyphens remain
untouched. The service's separate [dehyphenator](../../dehyphenator) can
apply additional language-specific rules downstream.

## Regression tests

Run `go test ./pkg/pdflibwrappers/pdf` from the module root. Useful starting
points are [ordering_test.go](ordering_test.go), [tagged_test.go](tagged_test.go),
[whitespace_test.go](whitespace_test.go), [soft_hyphen_test.go](soft_hyphen_test.go)
and [glyph_test.go](glyph_test.go).
