package pdf

import (
	"strings"
	"testing"
)

// ─── buildMCFrame: artifact type parsing ─────────────────────────────────────

func TestBuildMCFrameArtifactTypePagination(t *testing.T) {
	props := Dict{Name("Type"): Name("Pagination")}
	f := buildMCFrame("Artifact", props, nil)
	if !f.isArtifact {
		t.Error("expected isArtifact=true")
	}
	if f.artifactType != "Pagination" {
		t.Errorf("artifactType: got %q, want %q", f.artifactType, "Pagination")
	}
}

func TestBuildMCFrameArtifactTypeLayout(t *testing.T) {
	props := Dict{Name("Type"): Name("Layout")}
	f := buildMCFrame("Artifact", props, nil)
	if f.artifactType != "Layout" {
		t.Errorf("artifactType: got %q, want %q", f.artifactType, "Layout")
	}
}

func TestBuildMCFrameArtifactTypeBackground(t *testing.T) {
	props := Dict{Name("Type"): Name("Background")}
	f := buildMCFrame("Artifact", props, nil)
	if f.artifactType != "Background" {
		t.Errorf("artifactType: got %q, want %q", f.artifactType, "Background")
	}
}

func TestBuildMCFrameArtifactTypeUntyped(t *testing.T) {
	// BMC /Artifact has no properties dict → untyped artifact.
	f := buildMCFrame("Artifact", nil, nil)
	if !f.isArtifact {
		t.Error("expected isArtifact=true")
	}
	if f.artifactType != "" {
		t.Errorf("untyped artifact: artifactType should be empty, got %q", f.artifactType)
	}
}

func TestBuildMCFrameArtifactEmptyProps(t *testing.T) {
	// BDC with Artifact tag but no /Type key in properties.
	f := buildMCFrame("Artifact", Dict{}, nil)
	if f.artifactType != "" {
		t.Errorf("empty props: artifactType should be empty, got %q", f.artifactType)
	}
}

// ─── mcStack: suppressGlyphs ─────────────────────────────────────────────────

func TestSuppressGlyphsArtifactDefault(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: "Pagination"})
	// Default options (no IncludeArtifactTypes) → suppress.
	if !s.suppressGlyphs(ExtractionOptions{}) {
		t.Error("Pagination artifact should be suppressed with default options")
	}
}

func TestSuppressGlyphsArtifactAllowed(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: "Pagination"})
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{"Pagination"}}
	if s.suppressGlyphs(opts) {
		t.Error("Pagination artifact should NOT be suppressed when Pagination is allowed")
	}
}

func TestSuppressGlyphsArtifactTypeNotInAllowList(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: "Layout"})
	// Only Pagination allowed → Layout still suppressed.
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{"Pagination"}}
	if !s.suppressGlyphs(opts) {
		t.Error("Layout artifact should be suppressed when only Pagination is allowed")
	}
}

func TestSuppressGlyphsAllArtifactTypes(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: "Layout"})
	opts := ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
	if s.suppressGlyphs(opts) {
		t.Error("Layout artifact should NOT be suppressed with AllArtifactTypes")
	}
}

func TestSuppressGlyphsUntypedArtifactAllowedByWildcard(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: ""})
	opts := ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
	if s.suppressGlyphs(opts) {
		t.Error("untyped artifact should NOT be suppressed with AllArtifactTypes")
	}
}

func TestSuppressGlyphsActualTextAlwaysSuppressed(t *testing.T) {
	// ActualText suppression is always active regardless of artifact options.
	var s mcStack
	s.push(mcFrame{tag: "Span", hasActualText: true, actualText: "fi"})
	// Even with AllArtifactTypes, ActualText glyph suppression must hold.
	opts := ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
	if !s.suppressGlyphs(opts) {
		t.Error("ActualText glyph suppression should be unconditional")
	}
}

// ─── activeArtifactType ───────────────────────────────────────────────────────

func TestActiveArtifactTypeFound(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "P"})
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: "Pagination"})
	typ, ok := s.activeArtifactType()
	if !ok {
		t.Error("expected to be inside an artifact frame")
	}
	if typ != "Pagination" {
		t.Errorf("got %q, want %q", typ, "Pagination")
	}
}

func TestActiveArtifactTypeNotFound(t *testing.T) {
	var s mcStack
	s.push(mcFrame{tag: "P"})
	_, ok := s.activeArtifactType()
	if ok {
		t.Error("should not find an artifact frame when none is active")
	}
}

func TestActiveArtifactTypeInnermostWins(t *testing.T) {
	// Nested artifact frames — innermost should win.
	var s mcStack
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: "Layout"})
	s.push(mcFrame{tag: "Artifact", isArtifact: true, artifactType: "Pagination"})
	typ, ok := s.activeArtifactType()
	if !ok || typ != "Pagination" {
		t.Errorf("innermost artifact type: got %q ok=%v, want Pagination/true", typ, ok)
	}
}

// ─── artifactAllowed helper ───────────────────────────────────────────────────

func TestArtifactAllowedNilList(t *testing.T) {
	if artifactAllowed("Pagination", ExtractionOptions{}) {
		t.Error("nil allow list should suppress all")
	}
}

func TestArtifactAllowedExactMatch(t *testing.T) {
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{"Pagination", "Layout"}}
	if !artifactAllowed("Pagination", opts) {
		t.Error("Pagination should be allowed")
	}
	if !artifactAllowed("Layout", opts) {
		t.Error("Layout should be allowed")
	}
	if artifactAllowed("Page", opts) {
		t.Error("Page should NOT be allowed")
	}
}

func TestArtifactAllowedWildcard(t *testing.T) {
	opts := ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
	for _, typ := range []Name{"Pagination", "Layout", "Page", "Background", ""} {
		if !artifactAllowed(typ, opts) {
			t.Errorf("wildcard should allow %q", typ)
		}
	}
}

// ─── Extractor integration: artifact suppression and ArtifactType tagging ────

func artifactCS(artifactTag, artifactTypeVal, text string) []byte {
	return buildCS(
		Name("Artifact"), Dict(func() Dict {
			if artifactTypeVal != "" {
				return Dict{Name("Type"): Name(artifactTypeVal)}
			}
			return Dict{}
		}()), "BDC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String(text), "Tj",
		"ET",
		"EMC",
	)
}

func TestExtractorPaginationSuppressedByDefault(t *testing.T) {
	pg := buildMinimalPage()
	cs := artifactCS("Artifact", "Pagination", "Page 1")
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	if len(ex.spans) != 0 {
		t.Errorf("Pagination artifact should be suppressed by default, got %d spans: %v", len(ex.spans), ex.spans)
	}
}

func TestExtractorPaginationIncluded(t *testing.T) {
	pg := buildMinimalPage()
	cs := artifactCS("Artifact", "Pagination", "Page 1")
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{ArtifactTypePagination}}
	ex := newExtractor(pg, nil, opts)
	_ = ex.process(cs)
	if len(ex.spans) == 0 {
		t.Fatal("Pagination artifact should be included when Pagination is in IncludeArtifactTypes")
	}
	if !strings.Contains(ex.spans[0].Text, "Page 1") {
		t.Errorf("span text: got %q, want to contain 'Page 1'", ex.spans[0].Text)
	}
}

func TestExtractorArtifactSpanTagged(t *testing.T) {
	pg := buildMinimalPage()
	cs := artifactCS("Artifact", "Pagination", "Header text")
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{ArtifactTypePagination}}
	ex := newExtractor(pg, nil, opts)
	_ = ex.process(cs)
	if len(ex.spans) == 0 {
		t.Fatal("expected at least one span")
	}
	if ex.spans[0].ArtifactType != "Pagination" {
		t.Errorf("ArtifactType: got %q, want %q", ex.spans[0].ArtifactType, "Pagination")
	}
}

func TestExtractorLayoutSuppressedWhenOnlyPaginationAllowed(t *testing.T) {
	pg := buildMinimalPage()
	cs := artifactCS("Artifact", "Layout", "ruling line")
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{ArtifactTypePagination}}
	ex := newExtractor(pg, nil, opts)
	_ = ex.process(cs)
	if len(ex.spans) != 0 {
		t.Errorf("Layout artifact should be suppressed when only Pagination is allowed, got %d spans", len(ex.spans))
	}
}

func TestExtractorAllArtifactTypes(t *testing.T) {
	pg := buildMinimalPage()
	// Two artifact spans of different types back to back.
	cs := append(
		artifactCS("Artifact", "Pagination", "header"),
		artifactCS("Artifact", "Background", "watermark")...,
	)
	opts := ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
	ex := newExtractor(pg, nil, opts)
	_ = ex.process(cs)
	if len(ex.spans) < 2 {
		t.Fatalf("expected 2 artifact spans, got %d", len(ex.spans))
	}
	types := map[Name]bool{}
	for _, s := range ex.spans {
		types[s.ArtifactType] = true
	}
	if !types["Pagination"] {
		t.Error("expected Pagination span")
	}
	if !types["Background"] {
		t.Error("expected Background span")
	}
}

func TestExtractorNormalSpanNotTaggedAsArtifact(t *testing.T) {
	// Regular (non-artifact) content must have empty ArtifactType.
	pg := buildMinimalPage()
	cs := buildCS(
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("Regular content"), "Tj",
		"ET",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	for _, s := range ex.spans {
		if s.ArtifactType != "" {
			t.Errorf("normal span should have empty ArtifactType, got %q", s.ArtifactType)
		}
	}
}

func TestExtractorMixedArtifactAndNormal(t *testing.T) {
	// Page header (artifact, suppressed by default) + body text (normal).
	pg := buildMinimalPage()
	cs := append(
		artifactCS("Artifact", "Pagination", "Page Header"),
		buildCS(
			"BT", Name("F1"), Integer(12), "Tf",
			Integer(72), Integer(650), "Td",
			String("Body text"), "Tj",
			"ET",
		)...,
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)

	// Only the body text span should appear.
	if len(ex.spans) != 1 {
		t.Fatalf("expected 1 span (body only), got %d: %v", len(ex.spans), ex.spans)
	}
	if ex.spans[0].ArtifactType != "" {
		t.Errorf("body span ArtifactType should be empty, got %q", ex.spans[0].ArtifactType)
	}
	if !strings.Contains(ex.spans[0].Text, "Body text") {
		t.Errorf("body span text: got %q", ex.spans[0].Text)
	}
}

func TestExtractorMixedArtifactIncluded(t *testing.T) {
	// Same as above but with Pagination included.
	pg := buildMinimalPage()
	cs := append(
		artifactCS("Artifact", "Pagination", "Page Header"),
		buildCS(
			"BT", Name("F1"), Integer(12), "Tf",
			Integer(72), Integer(650), "Td",
			String("Body text"), "Tj",
			"ET",
		)...,
	)
	opts := ExtractionOptions{IncludeArtifactTypes: []Name{ArtifactTypePagination}}
	ex := newExtractor(pg, nil, opts)
	_ = ex.process(cs)

	// Both spans should appear; artifact span tagged, body span untagged.
	if len(ex.spans) < 2 {
		t.Fatalf("expected ≥2 spans, got %d", len(ex.spans))
	}
	var hasArtifact, hasBody bool
	for _, s := range ex.spans {
		if s.ArtifactType == "Pagination" {
			hasArtifact = true
		}
		if s.ArtifactType == "" && strings.Contains(s.Text, "Body") {
			hasBody = true
		}
	}
	if !hasArtifact {
		t.Error("expected a Pagination artifact span")
	}
	if !hasBody {
		t.Error("expected a body text span with empty ArtifactType")
	}
}

func TestExtractorUntypedArtifactSuppressedByDefault(t *testing.T) {
	pg := buildMinimalPage()
	// BMC /Artifact without props — untyped.
	cs := buildCS(
		Name("Artifact"), "BMC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("decorative"), "Tj",
		"ET",
		"EMC",
	)
	ex := newExtractor(pg, nil, ExtractionOptions{})
	_ = ex.process(cs)
	if len(ex.spans) != 0 {
		t.Errorf("untyped artifact should be suppressed by default, got %d spans", len(ex.spans))
	}
}

func TestExtractorUntypedArtifactIncludedByWildcard(t *testing.T) {
	pg := buildMinimalPage()
	cs := buildCS(
		Name("Artifact"), "BMC",
		"BT", Name("F1"), Integer(12), "Tf",
		Integer(72), Integer(700), "Td",
		String("decorative"), "Tj",
		"ET",
		"EMC",
	)
	opts := ExtractionOptions{IncludeArtifactTypes: AllArtifactTypes}
	ex := newExtractor(pg, nil, opts)
	_ = ex.process(cs)
	if len(ex.spans) == 0 {
		t.Fatal("untyped artifact should be included with AllArtifactTypes")
	}
	// ArtifactType should be empty (untyped) but IsArtifact semantics still hold.
	if ex.spans[0].ArtifactType != "" {
		t.Errorf("untyped artifact: ArtifactType should be empty, got %q", ex.spans[0].ArtifactType)
	}
}
