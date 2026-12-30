// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package pdf

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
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
	phrase := identityTitlePhrase(target.Title)
	byline, _ := reviewHeader(identityByline(text.Excerpt), phrase)
	years := bylineYearPattern.FindAllString(byline, -1)
	e.FoundYears = strings.Join(years[:min(len(years), 3)], ", ")
	otherYear := target.Year != 0 && len(years) != 0 && !slices.Contains(years, e.RequestedYear)
	slashAdvice := "Different counts can identify different works."
	foreign := veto.Verdict == VetoForeign || e.ForeignDOI
	var allWords, titleAndAuthor bool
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
			// A foreign DOI requires a complete title and a name below it
			// before the advice can claim agreement with the citation.
			var found, compared int
			var printed bool
			if foreign {
				found, compared, printed = reviewArticleByline(byline, phrase, target.Authors)
				titleAndAuthor = printed && found > 0
			} else {
				segments := bylineSegments(byline)
				var title printedTitleMatch
				title, printed = printedTitleLine(segments, phrase)
				found, compared = reviewAuthors(segments, target.Authors, title, printed)
			}
			if printed {
				e.TitleMatch = "Requested title appears in the front matter"
			} else {
				e.TitleMatch = "No matching title line"
				if tokens := identityTitleTokens(target.Title); len(tokens) > 0 {
					n := countTokens(documentTokens(byline), tokens)
					allWords = n == len(tokens)
					e.TitleMatch += fmt.Sprintf("; %d of %d significant words found", n, len(tokens))
				}
				if !text.NeedsReview {
					e.Reason = "title_mismatch"
				}
			}
			if compared != 0 {
				e.TitleMatch += fmt.Sprintf("; %d of %d author names found", found, compared)
			}
			// These lines stay short: a registry answer can precede them in the
			// same 200-character field.
			switch {
			case text.NeedsReview || compared == 0:
			case !printed || found == 0:
				slashAdvice = "The title or authors do not fully match."
			case otherYear:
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
	// pass as the explanation for a blocked file. Failed extractions can
	// also put local paths in Identity.Evidence.
	var doubt, later string
	if lines := report.Identity.Evidence; !text.NeedsReview && report.Identity.Result == IdentityReview && len(lines) > 0 {
		doubt = lines[len(lines)-1]
	}
	native := !text.NeedsReview && !text.OCRUsed
	if native && strings.Contains(text.Excerpt, "\f") && (report.Identity.Result == IdentityReview || veto.Blocks()) {
		later = laterArticleHint(text.Excerpt, target, report.Structural.Pages)
		if later != "" && e.TitleMatch != "" {
			e.TitleMatch = "Front: " + e.TitleMatch
		}
	}

	var advice string
	switch {
	case veto.Verdict == VetoAmbiguous:
		e.Reason = "ambiguous_doi"
		if len(veto.DOIs) == 1 {
			// A registry summary can occupy the first half of Detail.
			if later != "" {
				e.TitleMatch = reviewLine(later + " " + e.TitleMatch)
				later = ""
			}
			advice = "Check the slash count after the DOI prefix. " + slashAdvice
		} else {
			advice = "Several DOIs appear up front. Check which one belongs to the article."
			if native {
				// A marker in a reference is not an opening notice. Use the
				// header itself, not the matcher's broader correction label.
				if strings.HasPrefix(doubt, "front matter marks a correction or comment:") {
					doubt = ""
				}
				if notice := reviewNoticeAdvice(byline, len(veto.DOIs)); notice != "" {
					advice = notice
				}
			}
		}
	case foreign:
		e.Reason = "foreign_doi"
		advice = "The front DOI is not linked to the request. "
		switch {
		case later != "":
			advice += "Check for the full article."
		case native && otherYear && titleAndAuthor:
			advice += "The title and at least one author name match, but the front shows a different year. Check the DOI and year against the citation."
		case native && otherYear:
			advice += "The front also shows a different year. Check the title, authors and year against the citation."
		default:
			advice += "Compare the title and authors with the citation."
		}
	case text.NeedsReview:
		advice = "Check the title and authors on the page image."
	case text.OCRUsed && report.Identity.Result == IdentityReview:
		advice = "Compare the page image with the citation. OCR can misread the title or DOI."
	case later != "":
		advice = "Check for the full article."
	case strings.HasPrefix(doubt, "title tokens matched only outside the front matter:"):
		// Only the matcher knows the configured threshold. A match in the
		// whole excerpt need not be a title, or even be on one page.
		doubt = ""
		advice = "Enough title words appear only outside the front matter. Check the first page; references can contain the same words."
	case allWords && doubt == "requested title is not printed as a line in the front matter":
		doubt = ""
		advice = "All significant title words appear up front, but no title line matches. Check the word order and subtitle."
	}
	if later != "" {
		advice = later + " " + advice
	}
	e.Detail = reviewLine(strings.TrimSpace(doubt + " " + advice))
	return e
}

// A DOI can sit below the abstract, but not in a reference list. Authors
// belong above both. Neither a year nor a name in a DOI counts as a match.
func reviewHeader(window, phrase string) (byline string, beforeReferences int) {
	beforeReferences = reviewReferenceStart(window, phrase)
	byline = window[:beforeReferences]
	if strings.Contains(byline, "10.") {
		byline = doiPattern.ReplaceAllString(byline, " ")
	}
	return reviewBeforeAbstract(typographicFolder.Replace(byline), phrase), beforeReferences
}

// Stop at the same printed segment as candidateAuthorTokenSet. A wide gap
// can join an author to the heading or the heading to the abstract text.
func reviewBeforeAbstract(byline, phrase string) string {
	var noticePrefix int
	end := reviewSectionStart(byline, phrase, func(run string) bool {
		for word := range strings.FieldsFuncSeq(run, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			if strings.EqualFold(word, "abstract") || strings.EqualFold(word, "keywords") || strings.EqualFold(word, "keyword") {
				// A notice can name a work about abstract art. Preserve
				// its opening marker, not any text after the boundary.
				if correctionMarkerAt(strings.ToLower(strings.TrimSpace(run))) != "" {
					noticePrefix = strings.Index(run, word)
				}
				return true
			}
		}
		return false
	})
	return byline[:end+noticePrefix]
}

// Only review hints can skip a heading inside the first complete title.
// Recovery always passes an empty phrase. Keep the original byte offsets
// for the DOI check, but count hyphenated lines as one segment, just as
// bylineSegments does.
func reviewSectionStart(window, phrase string, heading func(string) bool) int {
	var first, last int
	var printed bool
	if phrase != "" {
		first, last, printed = findCandidateTitleRange(bylineSegments(window), phrase)
	}
	segment := -1
	offset := 0
	for offset < len(window) {
		line, rest, more := strings.Cut(window[offset:], "\n")
		for printed && more && (strings.HasSuffix(line, "-") || strings.HasSuffix(line, "-\r") || strings.HasSuffix(line, "\u00ad")) {
			next, tail, found := strings.Cut(rest, "\n")
			line = window[offset : offset+len(line)+1+len(next)]
			rest, more = tail, found
		}
		for len(line) > 0 {
			end, next := nextWideGap(line)
			if end < 0 {
				end, next = len(line), len(line)
			}
			run := line[:end]
			if printed && strings.IndexFunc(run, func(r rune) bool {
				return unicode.IsLetter(r) || unicode.IsDigit(r)
			}) >= 0 {
				segment++
			}
			inTitle := printed && first <= segment && segment <= last && strings.Contains(phrase, identityTitlePhrase(run))
			if !inTitle && heading(run) {
				return offset
			}
			line = line[next:]
			offset += next
		}
		offset++
	}
	return len(window)
}

// Quote only the matcher's fixed retraction marker. Comments and replies
// do not establish that the first page is a correction.
func reviewNoticeAdvice(byline string, dois int) string {
	marker := correctionMarkerIn(strings.Split(byline, "\n"))
	switch marker {
	case "retraction of", "retraction note", "retracted article":
		return fmt.Sprintf("The opening says %q and lists %d DOIs. Check which article the notice concerns.", marker, dois)
	case "correction:", "correction to", "author correction", "publisher correction":
		marker = "correction"
	case "corrigendum", "erratum", "errata":
	default:
		return ""
	}
	return fmt.Sprintf("The opening %s lists %d DOIs. Check for the full article after the notice.", marker, dois)
}

// Require a complete title, then look below it for names. A cited surname
// above the title or one in the title itself cannot corroborate this page.
func reviewArticleByline(header, phrase string, authors []string) (found, compared int, printed bool) {
	segments := bylineSegments(header)
	_, end, printed := findCandidateTitleRange(segments, phrase)
	if printed {
		// The word segments omit punctuation that can introduce a wrapped subtitle.
		printed = !recoveryTitleConflict(header, phrase)
		segments = segments[end+1:]
	}
	found, compared = reviewAuthors(segments, authors, printedTitleMatch{}, false)
	return found, compared, printed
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
func laterArticleHint(excerpt string, target work.Work, pages int) string {
	doi, title := normalizeDOI(target.DOI), identityTitlePhrase(target.Title)
	if doi == "" || title == "" {
		return ""
	}
	seenFront := false
	for page := 1; excerpt != "" && (pages == 0 || page <= pages); page++ {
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
		ids, whole := documentDOIs(front, false)
		if len(ids) != 1 || ids[0] != doi || len(whole) == 0 || extendedDOIToken(front) {
			continue
		}
		byline := identityByline(leaf)
		header, beforeReferences := reviewHeader(byline, title)
		if beforeReferences < len(front) || truncated || !complete {
			if _, whole := documentDOIs(front[:min(beforeReferences, len(front))], true); len(whole) != 1 || whole[0] != doi {
				continue
			}
		}
		folded := typographicFolder.Replace(byline)
		if recoveryCover(leaf) || correctionMarkerIn(strings.Split(folded, "\n")) != "" || candidateNonArticleMarker(folded) != "" {
			continue
		}
		found, compared, printed := reviewArticleByline(header, title, target.Authors)
		if !printed || (compared > 0 && found == 0) {
			continue
		}
		hint := fmt.Sprintf("Page %d shows the requested title and DOI", page)
		if compared > 0 {
			hint += fmt.Sprintf("; %d of %d author names found in the byline", found, compared)
		}
		return hint + "."
	}
	return ""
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
