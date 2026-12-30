// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"strings"
	"unicode/utf8"

	"papio/internal/fetch"
	"papio/internal/pdf"
	"papio/internal/work"
)

// recoverBrowserIdentity tries the image of page one when the native reading
// order obscures the byline. Never let the image supply a missing identity:
// the native page must already name the work. A failed read or a conflicting
// view leaves the original review and its quarantine binding untouched.
func (s *Service) recoverBrowserIdentity(ctx context.Context, result fetch.Result, target work.Work, native *pdf.ValidationReport) *pdf.ValidationReport {
	cfg := s.Config.PDF
	if !cfg.OCREnabled || cfg.MaxOCRPages < 1 || native.RecoveryBlocked() || !native.Payload.OK || !native.Structural.Valid ||
		native.Structural.Encrypted || native.Structural.HasJavaScript || native.Structural.HasEmbeddedFiles ||
		native.Text.NeedsReview || native.Text.OCRUsed || native.Identity.ForeignDOI ||
		target.DOI == "" || target.Title == "" || len(target.Authors) == 0 {
		return nil
	}
	opt := pdf.DefaultSemanticOptions()
	if cfg.MinTextChars > 0 {
		opt.MinChars = cfg.MinTextChars
	}
	opt.OCRPages = 1
	first, _, complete := strings.Cut(native.Text.Excerpt, "\f")
	if native.Text.Chars < int64(opt.MinChars) || !complete && native.Text.Chars > int64(utf8.RuneCountInString(first)) {
		return nil
	}
	// The native byline must already contain all significant title words.
	// Only use the page-one identifier window, never the bibliography.
	_, _, page := pdf.IdentityWindows(first)
	bound := []string{target.DOI}
	if !pdf.IdentifierPrinted(page, work.Work{DOI: target.DOI}) ||
		!pdf.RecoveryTitleWords(first, target) || !pdf.RecoveryFrontCompatible(first, native.Metadata, target) ||
		pdf.CheckConclusiveIdentity(first, bound).Blocks() || !pdf.RecoveryAuthorPrinted(first, target) {
		return nil
	}
	text, err := pdf.ExtractFrontOCR(ctx, result.TempPath, pdf.DetectCapability(), opt)
	if err != nil || text.NeedsReview || text.Excerpt == first || text.Chars != int64(utf8.RuneCountInString(text.Excerpt)) {
		return nil
	}
	if !pdf.RecoveryFrontCompatible(text.Excerpt, native.Metadata, target) {
		return nil
	}
	// The DOI alone could be a citation. Require it up front and require
	// the stricter automatic binding checks for title, authors and year too.
	if pdf.CheckConclusiveIdentity(text.Excerpt, bound).Verdict != pdf.VetoCompatible {
		return nil
	}
	qualification := pdf.QualifyCandidate(pdf.BindDocument{Excerpt: text.Excerpt, Metadata: native.Metadata},
		pdf.BindCandidate{Work: target, Bound: bound})
	_, byline, _ := pdf.IdentityWindows(text.Excerpt)
	if !qualification.Qualifies || !pdf.RecoveryAuthorPrinted(byline, target) {
		return nil
	}
	decision := pdf.MatchIdentityWithThreshold(text.Excerpt, target, cfg.TitleMatchThreshold)
	if decision.Result != pdf.IdentityPass {
		return nil
	}
	if digest, err := fileSHA256(result.TempPath); err != nil || digest != result.SHA256 {
		return nil
	}
	recovered := *native
	recovered.Text, recovered.Identity = text, decision
	recovered.Identity.Evidence = append(recovered.Identity.Evidence, qualification.Evidence...)
	return &recovered
}
