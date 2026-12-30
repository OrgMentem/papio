// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package pdf

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
	cover := recoveryCover(first)
	if cover {
		if !separated || r.Structural.Pages < 2 || !cleanRecoveryPage(first, want, 0) {
			return
		}
		first, _, separated = strings.Cut(article, "\f")
	}
	if !RecoveryFrontCompatible(first, r.Metadata, in.Target) {
		return
	}
	// A clipped article page can hide a competing DOI or a correction
	// below the cut. Reordering the visible prefix cannot settle that.
	if !separated && r.Text.Chars > int64(utf8.RuneCountInString(r.Text.Excerpt)) {
		return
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
		if !ok || len(head) >= opt.Semantic.MaxExcerpt || !recoveryCover(head) || !cleanRecoveryPage(head, want, 0) {
			r.Evidence = append(r.Evidence, layoutConflict)
			return
		}
		layout = rest
	}
	// The bounded converter output still has the whole layout page.
	// Check for conflicts before cutting the excerpt used for matching.
	leaf, _, _ := strings.Cut(layout, "\f")
	if recoveryCover(leaf) || !cleanRecoveryPage(leaf, want, in.Target.Year) {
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

// RecoveryAuthorPrinted checks that OCR did not invent the only matching
// surname. Columns can put the native name below the byline window, but
// the recovered byline must still qualify independently.
func RecoveryAuthorPrinted(page string, target work.Work) bool {
	segments := bylineSegments(page)
	title, printed := printedTitleLine(segments, identityTitlePhrase(target.Title))
	found, _ := reviewAuthors(segments, target.Authors, title, printed)
	return found != 0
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

// RecoveryFrontCompatible checks the article page and its embedded
// identifiers for conflicts. A cover can quote the entire citation, but
// neither a second cover nor OCR of the first can stand in for the article.
func RecoveryFrontCompatible(page string, metadata MetadataFields, target work.Work) bool {
	want := normalizeDOI(target.DOI)
	if want == "" || recoveryCover(page) {
		return false
	}
	_, conflict := metadataDOIClaims(metadata, want)
	return !conflict && cleanRecoveryPage(page, want, target.Year)
}

func cleanRecoveryPage(page, want string, year int) bool {
	folded := typographicFolder.Replace(page)
	lines := strings.Split(folded, "\n")
	if correctionMarkerIn(lines) != "" || candidateNonArticleMarker(folded) != "" || extendedDOIToken(page) {
		return false
	}
	for _, line := range lines {
		if contentsHeadings[strings.ToLower(strings.TrimSpace(line))] {
			return false
		}
	}
	// Keep the candidate rule's year conflict even if a second reading
	// loses the date. A repository cover can carry its own deposit date.
	if year != 0 {
		years := bylineYearPattern.FindAllString(identityByline(page), -1)
		if len(years) > 0 && !slices.Contains(years, strconv.Itoa(year)) {
			return false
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
	// As for OCR, a DOI pass alone can describe a citation. A surname
	// in the abstract is not a byline, even beside the exact title.
	qualification := QualifyCandidate(BindDocument{Excerpt: leaf}, BindCandidate{Work: target, Bound: []string{target.DOI}})
	// The candidate rule can fall back to names before the title when
	// there is no author line. Keep the citation check on that fallback.
	if !qualification.Qualifies || !RecoveryAuthorPrinted(identityByline(leaf), target) {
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
	decision.Evidence = append(decision.Evidence, qualification.Evidence...)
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
