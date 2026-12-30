// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package pdf

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"papio/internal/work"
)

// ValidationInput names the file the fetch layer produced. Every stage reads
// Path: the payload gate reads a bounded prefix, and hostile structural
// parsing stays exclusively in the re-exec worker. Validating bytes already in
// memory is ValidatePayload's job, not this pipeline's — the payload gate is
// the only stage that can work without a file.
type ValidationInput struct {
	DeclaredMIME string
	Path         string
	WorkerBinary string
	Capability   Capability
	Target       work.Work
}

// ValidationOptions independently bounds structural and semantic stages.
type ValidationOptions struct {
	Structural          StructuralOptions
	Semantic            SemanticOptions
	TitleMatchThreshold float64
}

// ValidationReport preserves every stage's evidence so callers can distinguish
// a hard rejection from a tool-capability review.
type ValidationReport struct {
	Payload    PayloadReport
	Structural StructuralReport
	Text       TextReport
	Metadata   MetadataFields
	Identity   IdentityDecision
	Evidence   []string
}

// Validate executes the complete validation pipeline. The cheap payload gate
// runs first; every structural parse is delegated to WorkerBinary.
func Validate(ctx context.Context, in ValidationInput, opt ValidationOptions) (ValidationReport, error) {
	var report ValidationReport
	payload, err := ValidatePayloadFile(in.Path, in.DeclaredMIME)
	if err != nil {
		return report, err
	}
	report.Payload = payload
	if !report.Payload.OK {
		return report, nil
	}
	if opt.Structural.PDFInfoPath == "" {
		// Detection is delegated to the caller/doctor surface; when present it
		// enables an independent external page-count cross-check.
		opt.Structural.PDFInfoPath = in.Capability.PDFInfo
	}
	if opt.Structural.PDFDetachPath == "" {
		opt.Structural.PDFDetachPath = in.Capability.PDFDetach
	}
	structural, err := ValidateStructural(ctx, in.WorkerBinary, in.Path, opt.Structural)
	if err != nil {
		return report, err
	}
	report.Structural = structural
	if !structural.Valid {
		return report, nil
	}
	opt.Semantic = normalizedSemanticOptions(opt.Semantic)
	textDeadline := time.Now().Add(opt.Semantic.Timeout)
	text, err := ExtractText(ctx, in.Path, in.Capability, opt.Semantic)
	if err != nil {
		return report, err
	}
	report.Text = text
	// Embedded metadata is read for every valid PDF, before the identity
	// decision, because the candidate-binding predicate consumes it as a
	// second source for the same identifier corroboration the text supplies
	// (see metadata.go). It is never required: absence yields empty fields and
	// no error, so a file no publisher produced validates exactly as before.
	metadata, err := ExtractMetadata(ctx, in.Path, in.Capability, opt.Semantic)
	// Validation can proceed on text alone when only the metadata tool times
	// out. ExtractMetadata still reports that timeout to measurement callers,
	// which must not cache incomplete evidence. Parent cancellation remains
	// fatal regardless of which extraction stage observes it.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return report, ctxErr
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return report, err
	}
	report.Metadata = metadata
	if err != nil {
		report.Evidence = append(report.Evidence, metadataTimeout)
	}
	if text.NeedsReview {
		report.Identity = IdentityDecision{Result: IdentityReview, Evidence: append([]string(nil), text.Evidence...)}
		return report, nil
	}
	report.Identity = MatchIdentityWithThreshold(text.Excerpt, in.Target, opt.TitleMatchThreshold)
	if report.Identity.Result == IdentityReview && !text.OCRUsed && err == nil {
		report.recoverFront(ctx, in, opt, textDeadline)
		if err := ctx.Err(); err != nil {
			report.Identity = IdentityDecision{}
			return report, err
		}
	}
	return report, nil
}

const (
	metadataTimeout = "PDF metadata timed out before recovery"
	layoutConflict  = "alternate layout shows conflicting article evidence"
)

// RecoveryBlocked preserves negative evidence that is absent from the
// original text report. It does not replace checks on the original page.
func (r ValidationReport) RecoveryBlocked() bool {
	return slices.Contains(r.Evidence, metadataTimeout) || slices.Contains(r.Evidence, layoutConflict)
}

// recoverFront never revisits a rejection or a sparse extraction. Try one
// physical cover, not an arbitrary later match (often a cited article).
// Layout extraction shares the native converter's deadline and output cap.
func (r *ValidationReport) recoverFront(ctx context.Context, in ValidationInput, opt ValidationOptions, deadline time.Time) {
	want := normalizeDOI(in.Target.DOI)
	first, article, separated := strings.Cut(r.Text.Excerpt, "\f")
	if !RecoveryFrontCompatible(first, r.Metadata, in.Target) {
		return
	}
	cover := recoveryCover(first)
	if cover {
		if !separated || r.Structural.Pages < 2 {
			return
		}
		first, _, _ = strings.Cut(article, "\f")
		if !cleanRecoveryPage(first, want) {
			return
		}
	}
	// Reflow can interleave columns. Require the original article page
	// to carry the title words before trying another reading order.
	if !RecoveryTitleWords(first, in.Target) {
		return
	}
	if cover {
		if r.acceptNative(article, in.Target, opt, "native article after cover on page 1") {
			return
		}
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return
	}
	layout, err := runTextTool(ctx, remaining, opt.Semantic.MaxOutputBytes, in.Capability.PDFToText, "-layout", in.Path, "-")
	if err != nil || strings.TrimSpace(layout) == "" {
		return
	}
	if cover {
		head, rest, ok := strings.Cut(layout, "\f")
		if !ok || len(head) >= opt.Semantic.MaxExcerpt || !recoveryCover(head) || !cleanRecoveryPage(head, want) {
			r.Evidence = append(r.Evidence, layoutConflict)
			return
		}
		layout = rest
	}
	leaf, _, _ := strings.Cut(layout[:min(len(layout), opt.Semantic.MaxExcerpt)], "\f")
	if !cleanRecoveryPage(leaf, want) {
		r.Evidence = append(r.Evidence, layoutConflict)
		return
	}
	r.acceptNative(layout, in.Target, opt, "pdftotext -layout recovered article front matter")
}

// RecoveryTitleWords checks for all significant requested title words in
// the byline window. Word membership alone does not establish identity.
func RecoveryTitleWords(page string, target work.Work) bool {
	tokens := identityTitleTokens(target.Title)
	return len(tokens) != 0 && countTokens(documentTokens(identityByline(page)), tokens) == len(tokens)
}

func recoveryCover(page string) bool {
	line, _, _ := strings.Cut(strings.TrimSpace(page), "\n")
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "cover sheet", "repository cover sheet", "document cover sheet", "this page intentionally left blank":
		return true
	}
	// Broken font maps can leave only replacement glyphs on a leaf.
	return strings.ContainsRune(page, unicode.ReplacementChar) && strings.Trim(page, " \t\r\n\ufeff\ufffd") == ""
}

// RecoveryFrontCompatible checks one physical page and the embedded
// identifiers for conflicts before retrying extraction. It does not prove
// identity: even an empty page can be compatible.
func RecoveryFrontCompatible(page string, metadata MetadataFields, target work.Work) bool {
	want := normalizeDOI(target.DOI)
	if want == "" {
		return false
	}
	_, conflict := metadataDOIClaims(metadata, want)
	return !conflict && cleanRecoveryPage(page, want)
}

func cleanRecoveryPage(page, want string) bool {
	lines := strings.Split(typographicFolder.Replace(page), "\n")
	if correctionMarkerIn(lines) != "" || extendedDOIToken(page) {
		return false
	}
	for _, line := range lines {
		line = strings.ToLower(strings.TrimSpace(line))
		for _, marker := range nonArticleMarkers {
			if strings.HasPrefix(line, marker) {
				return false
			}
		}
	}
	ids, _ := documentDOIs(page, false)
	return len(ids) == 0 || len(ids) == 1 && ids[0] == want
}

func (r *ValidationReport) acceptNative(raw string, target work.Work, opt ValidationOptions, source string) bool {
	text := textReport(raw, false, opt.Semantic)
	leaf, _, complete := strings.Cut(text.Excerpt, "\f")
	if strings.TrimSpace(leaf) == "" {
		return false
	}
	front, truncated := identityFrontMatter(leaf)
	_, ids := documentDOIs(front, truncated || !complete)
	if len(ids) != 1 || ids[0] != normalizeDOI(target.DOI) {
		return false
	}
	// A DOI pass alone can describe a citation. Require independent
	// printed title and byline evidence on this same physical page.
	segments := bylineSegments(identityByline(leaf))
	title, printed := printedTitleLine(segments, identityTitlePhrase(target.Title))
	if !printed {
		return false
	}
	if found, compared := reviewAuthors(segments, target.Authors, title, true); compared > 0 && found == 0 {
		return false
	}
	if text.Chars < int64(opt.Semantic.MinChars) || uniqueTextChars(raw) < int64(opt.Semantic.MinChars) {
		return false
	}
	decision := MatchIdentityWithThreshold(text.Excerpt, target, opt.TitleMatchThreshold)
	if decision.Result != IdentityPass {
		return false
	}
	text.Evidence = []string{source}
	r.Text, r.Identity = text, decision
	return true
}

// ValidateFile is the production entrypoint: unlike Validate it refuses to run
// at all without a worker binary, rather than reaching the structural stage and
// failing there. Validate stays worker-optional so the cheap payload gate can
// reject a file before any parse is attempted.
func ValidateFile(ctx context.Context, in ValidationInput, opt ValidationOptions) (ValidationReport, error) {
	if in.WorkerBinary == "" {
		return ValidationReport{}, errors.New("pdf worker binary is required")
	}
	return Validate(ctx, in, opt)
}
