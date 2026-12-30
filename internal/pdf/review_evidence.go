// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package pdf

import (
	"fmt"
	"net/url"
	"slices"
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
	years := bylineYearPattern.FindAllString(byline, -1)
	e.FoundYears = strings.Join(years[:min(len(years), 3)], ", ")
	slashAdvice := "Different counts can identify different works."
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
			segments := bylineSegments(byline)
			title, printed := printedTitleLine(segments, identityTitlePhrase(target.Title))
			if printed {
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
			found, compared := reviewAuthors(segments, target.Authors, title, printed)
			if compared != 0 {
				e.TitleMatch += fmt.Sprintf("; %d of %d author names found", found, compared)
			}
			// These lines stay short: a registry answer can precede them in the
			// same 200-character field.
			switch {
			case text.NeedsReview || compared == 0:
			case !printed || found == 0:
				slashAdvice = "The title or authors do not fully match."
			case target.Year != 0 && len(years) != 0 && !slices.Contains(years, e.RequestedYear):
				slashAdvice = "Title and author agree, but the year does not."
			default:
				slashAdvice = "Title and author agree, but works can still differ."
			}
		}
	}
	if text.OCRUsed {
		e.Text += " (OCR)"
	}
	if pages := report.Structural.Pages; pages > 1 {
		e.Text += fmt.Sprintf("; PDF pages: %d", pages)
	}
	if report.RecoveryBlocked() {
		if slices.Contains(report.Evidence, metadataTimeout) {
			e.Text += "; PDF metadata timed out"
		} else {
			e.Text += "; alternate layout conflicts with the request"
		}
	}
	if hint := metadataDOIHint(report.Metadata, target.DOI); hint != "" {
		e.Text += "; " + hint
	}

	// A conclusive veto can park even a matcher pass. Never present that
	// pass as the explanation for a blocked file.
	var advice string
	switch {
	case veto.Verdict == VetoAmbiguous:
		e.Reason = "ambiguous_doi"
		if len(veto.DOIs) == 1 {
			advice = "Check the slash count after the DOI prefix. " + slashAdvice
		} else {
			advice = "Several DOIs appear up front. Check which one belongs to the article."
		}
	case veto.Verdict == VetoForeign || e.ForeignDOI:
		e.Reason = "foreign_doi"
		advice = "The front DOI is not linked to the request. Compare the title and authors with the citation."
	case text.NeedsReview:
		advice = "Check the title and authors on the page image."
	}
	if text.OCRUsed && report.Identity.Result == IdentityReview && advice == "" {
		advice = "Compare the page image with the citation. OCR can misread the title or DOI."
	}
	// Failed extraction can put local paths in Identity.Evidence.
	if !text.NeedsReview && !text.OCRUsed && strings.Contains(text.Excerpt, "\f") &&
		(report.Identity.Result == IdentityReview || veto.Blocks()) {
		if page := laterTitleAndDOIPage(text.Excerpt, target); page != 0 && (report.Structural.Pages == 0 || page <= report.Structural.Pages) {
			advice = strings.TrimSpace(fmt.Sprintf("Page %d shows the requested title and DOI. Check for the full article. %s", page, advice))
		}
	}
	if lines := report.Identity.Evidence; !text.NeedsReview && report.Identity.Result == IdentityReview && len(lines) > 0 {
		advice = strings.TrimSpace(lines[len(lines)-1] + " " + advice)
	}
	e.Detail = reviewLine(advice)
	return e
}

// reviewAuthors counts the requested names in the byline under the identity
// matcher's rules: a surname cited before the title does not count, and one
// surname with a lettered marker can be a different surname. A name with no
// usable token is not compared, so it cannot look like a conflict.
func reviewAuthors(segments []titleSegment, authors []string, title printedTitleMatch, printed bool) (found, compared int) {
	lettered := 0
	for _, author := range authors {
		family := familyToken(author)
		if family == "" {
			continue
		}
		compared++
		exact, marked, numeric, _ := bylineAuthorMatch(segments, family, title, printed)
		switch {
		case exact || numeric:
			found++
		case marked:
			lettered++
		}
	}
	if lettered > 1 {
		found += lettered
	}
	return found, compared
}

// Compare whole identifier values only. Never copy arbitrary XMP into an
// action, or let one matching field hide a second, conflicting claim.
func metadataDOIHint(fields MetadataFields, requested string) string {
	if len(fields) == 0 {
		return ""
	}
	want := normalizeDOI(requested)
	if want == "" {
		return ""
	}
	same, other := metadataDOIClaims(fields, want)
	switch {
	case same && other:
		return "PDF metadata lists the requested DOI and another DOI"
	case other:
		return "PDF metadata lists a different DOI"
	case same:
		return "PDF metadata lists the requested DOI"
	}
	return ""
}

func metadataDOIClaims(fields MetadataFields, want string) (same, other bool) {
	for _, field := range fields {
		value := strings.TrimSpace(field.Value)
		// Publisher links can put the DOI after /doi/full/ or another
		// path prefix. Keep the entire suffix, including repeated slashes.
		// Query parameters and fragments can mention unrelated papers.
		if scheme, _, ok := strings.Cut(value, "://"); ok && (strings.EqualFold(scheme, "https") || strings.EqualFold(scheme, "http")) {
			link, err := url.Parse(value)
			if err != nil || link.Host == "" {
				continue
			}
			start := strings.Index(link.Path, "/10.")
			if start < 0 {
				continue
			}
			value = link.Path[start+1:]
		} else if i := strings.IndexAny(value, "?#"); i >= 0 && strings.HasPrefix(strings.ToLower(value[:i]), "doi.org/") {
			// A scheme-less resolver link is still a URL. A bare DOI
			// can itself contain '#', so do not strip it in general.
			value = value[:i]
		}
		if doi := normalizeDOI(value); doi != "" {
			if doi == want {
				same = true
			} else {
				other = true
			}
		}
	}
	return same, other
}

// A publisher can prepend a notice to the original article. Give the reviewer
// a page to inspect, never a second chance to pass the identity gate.
func laterTitleAndDOIPage(excerpt string, target work.Work) int {
	doi, title := normalizeDOI(target.DOI), identityTitlePhrase(target.Title)
	if doi == "" || title == "" {
		return 0
	}
	seenFront := false
	for page := 1; excerpt != ""; page++ {
		leaf, rest, complete := strings.Cut(excerpt, "\f")
		excerpt = rest
		if !seenFront {
			seenFront = strings.Trim(leaf, " \t\r\n\ufeff") != ""
			continue
		}
		front, truncated := identityFrontMatter(leaf)
		if front == "" {
			continue
		}
		// Count possible competitors even at the cut. The requested DOI
		// itself must have an observed end before we point to this page.
		_, ids := documentDOIs(front, false)
		if len(ids) != 1 || ids[0] != doi || extendedDOIToken(front) {
			continue
		}
		if truncated || !complete {
			if _, whole := documentDOIs(front, true); len(whole) == 0 {
				continue
			}
		}
		byline := identityByline(leaf)
		if correctionMarkerIn(strings.Split(typographicFolder.Replace(byline), "\n")) != "" {
			continue
		}
		if _, printed := printedTitleLine(bylineSegments(byline), title); printed {
			return page
		}
	}
	return 0
}

// The front-matter matcher recognizes a narrower alphabet than a DOI
// suffix can contain. Do not point a reviewer to a prefix of a longer
// identifier, for example "10.1000/paper" in "10.1000/paper+data".
func extendedDOIToken(front string) bool {
	for _, span := range doiPattern.FindAllStringIndex(front, -1) {
		tail := front[span[1]:]
		if end := strings.IndexFunc(tail, isIdentitySpace); end >= 0 {
			tail = tail[:end]
		}
		if tail != "" && normalizeDOI(front[span[0]:span[1]+len(tail)]) != normalizeDOI(front[span[0]:span[1]]) {
			return true
		}
	}
	return false
}

func reviewLine(value string) string {
	line := safeEvidence(value)
	if utf8.RuneCountInString(line) <= 200 {
		return line
	}
	return string([]rune(line)[:199]) + "…"
}
