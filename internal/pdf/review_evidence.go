// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package pdf

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	pdfreview "papio/internal/review"
	"papio/internal/work"
)

// ReviewEvidence describes the actual validation inputs after the decision.
// It runs only for parked files and does not change matching or its thresholds.
func ReviewEvidence(target work.Work, report ValidationReport, veto ConclusiveIdentity) *pdfreview.Evidence {
	e := &pdfreview.Evidence{
		Reason: "identity_uncertain", RequestedTitle: reviewLine(target.Title), RequestedDOI: reviewLine(target.DOI),
		FoundDOI: reviewLine(strings.Join(veto.DOIs, ", ")), ForeignDOI: report.Identity.ForeignDOI,
		OCRUsed: report.Text.OCRUsed,
	}
	if target.Year != 0 {
		e.RequestedYear = strconv.Itoa(target.Year)
	}
	text := report.Text
	byline := identityByline(text.Excerpt)
	e.FoundYears = strings.Join(bylineYearPattern.FindAllString(byline, 3), ", ")
	if strings.TrimSpace(text.Excerpt) == "" && text.Chars == 0 {
		e.Text = "No readable text"
		e.Reason = "no_text"
	} else {
		e.Text = fmt.Sprintf("%d characters", text.Chars)
		if text.NeedsReview {
			e.Text += "; too little reliable text"
			e.Reason = "low_text"
		}
		if target.Title != "" && byline != "" {
			if _, printed := printedTitleLine(bylineSegments(byline), identityTitlePhrase(target.Title)); printed {
				e.TitleMatch = "Requested title appears in the front matter"
			} else {
				e.TitleMatch = "No matching title line"
				if tokens := identityTitleTokens(target.Title); len(tokens) > 0 {
					e.TitleMatch += fmt.Sprintf("; %d of %d significant words found", countTokens(documentTokens(byline), tokens), len(tokens))
				}
				if !text.NeedsReview {
					e.Reason = "title_mismatch"
				}
			}
		}
	}
	if text.OCRUsed {
		e.Text += " (OCR)"
	}
	// For failed extraction Identity.Evidence is converter diagnostics, which
	// may name local paths. Only project the matcher's own final explanation.
	if lines := report.Identity.Evidence; !text.NeedsReview && len(lines) > 0 {
		e.Detail = reviewLine(lines[len(lines)-1])
	}
	switch {
	case veto.Verdict == VetoAmbiguous:
		e.Reason = "ambiguous_doi"
	case veto.Verdict == VetoForeign || e.ForeignDOI:
		e.Reason = "foreign_doi"
	}
	return e
}

func reviewLine(value string) string {
	line := safeEvidence(value)
	if utf8.RuneCountInString(line) <= 200 {
		return line
	}
	return string([]rune(line)[:199]) + "…"
}
