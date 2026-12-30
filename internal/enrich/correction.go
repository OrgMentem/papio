// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package enrich

import (
	"context"
	"errors"
	"strings"

	"papio/internal/work"
)

// CitationCheck separates a contradiction from a proposed correction. Even
// when the search fails, a known wrong DOI must not reach the cache or PDF.
type CitationCheck struct {
	Conflict bool
	DOI      string
	Reason   string
}

// CheckCitation checks the DOI's own record first. Only a contradictory
// title AND disjoint authors warrant a search. Search is a lead, never an
// attestation: the new DOI must echo itself and the submitted bibliography
// on its own record. admit charges each request separately.
func (e *Enricher) CheckCitation(ctx context.Context, w work.Work, allowReplacement bool, admit func() error) (CitationCheck, error) {
	doi, err := work.NormalizeDOI(w.DOI)
	if err != nil || normalizeTitle(w.Title) == "" || len(w.Authors) == 0 {
		return CitationCheck{Reason: "insufficient_bibliography"}, nil
	}
	if err := admit(); err != nil {
		return CitationCheck{}, err
	}
	original, err := e.doiResponse(ctx, doi, true)
	if errors.Is(err, ErrPublicationSourceUnsupported) {
		return CitationCheck{Reason: "no_registry_record"}, nil
	}
	if err != nil {
		return CitationCheck{}, err
	}
	if original == nil || !original.Message.contradicts(w) {
		return CitationCheck{Reason: "no_contradiction"}, nil
	}
	result := CitationCheck{Conflict: true, Reason: "conflicting_identifier_or_target"}
	if !allowReplacement {
		return result, nil
	}
	if err := admit(); err != nil {
		return result, err
	}
	w.DOI = ""
	lead, found, err := e.search(ctx, w, true)
	if err != nil {
		return result, err
	}
	if !found || lead.DOI == doi {
		result.Reason = "no_unique_match"
		return result, nil
	}
	if err := admit(); err != nil {
		return result, err
	}
	verified, err := e.doiResponse(ctx, lead.DOI, true)
	if err != nil {
		return result, err
	}
	if verified == nil || !verified.Message.corroborates(lead) {
		result.Reason = "unconfirmed_match"
		return result, nil
	}
	result.DOI, result.Reason = lead.DOI, "unique_title_authors_doi_echo"
	return result, nil
}

// DOIRecordCheck says what the registry record of one exact DOI spelling says
// about a citation. It explains a review and never grants an identity.
type DOIRecordCheck string

const (
	DOIRecordMatches      DOIRecordCheck = "matches"      // title, authors and any given year agree
	DOIRecordConflicts    DOIRecordCheck = "conflicts"    // another title by other authors
	DOIRecordInconclusive DOIRecordCheck = "inconclusive" // neither of the two
	DOIRecordMissing      DOIRecordCheck = "missing"      // Crossref has no record; another agency can
)

// CheckDOIRecord reads one DOI's own record, slash runs preserved, and compares
// it with w's title, authors and year. w.DOI plays no part. A record that echoes
// any other spelling is an error, never an answer for this one. It makes at most
// one request, which admit charges.
func (e *Enricher) CheckDOIRecord(ctx context.Context, doi string, w work.Work, admit func() error) (DOIRecordCheck, error) {
	doi, err := work.NormalizeDOI(doi)
	if err != nil {
		return "", err
	}
	if normalizeTitle(w.Title) == "" || len(w.Authors) == 0 {
		return DOIRecordInconclusive, nil
	}
	if work.HasDotSegment(doi) {
		return "", errors.New("enrich: DOI has a dot path segment")
	}
	if err := admit(); err != nil {
		return "", err
	}
	payload, err := e.doiResponse(ctx, doi, true)
	switch {
	case errors.Is(err, ErrPublicationSourceUnsupported):
		return DOIRecordMissing, nil
	case err != nil:
		return "", err
	case payload.Message.corroborates(w):
		return DOIRecordMatches, nil
	case payload.Message.contradicts(w):
		return DOIRecordConflicts, nil
	}
	return DOIRecordInconclusive, nil
}

// Crossref can split the citation at the colon. Require the complete title
// in both records; neither the prefix nor the subtitle alone suffices.
func (r record) correctionTitle() string {
	if len(r.Title) != 1 || len(r.Subtitle) > 1 {
		return ""
	}
	title := strings.TrimSpace(r.Title[0])
	if title != "" && len(r.Subtitle) == 1 {
		if subtitle := strings.TrimSpace(r.Subtitle[0]); subtitle != "" {
			title = strings.TrimSuffix(title, ":") + ": " + subtitle
		}
	}
	return normalizeTitle(title)
}

func (r record) contradicts(w work.Work) bool {
	title := r.correctionTitle()
	if title == "" || title == normalizeTitle(w.Title) || len(r.Author) == 0 {
		return false
	}
	for _, name := range w.Authors {
		family := authorFamily(name)
		if family == "" {
			return false
		}
		for _, a := range r.Author {
			if other := normalizeTitle(a.Family); other == "" || other == family {
				return false
			}
		}
	}
	return true
}

// Require the supplied byline in order. One named lead author may stand
// for a longer list. A surname alone also needs an attested year.
func (r record) corroborates(w work.Work) bool {
	if r.correctionTitle() != normalizeTitle(w.Title) ||
		len(w.Authors) > len(r.Author) || (w.Year != 0 && r.year() != w.Year) {
		return false
	}
	for i, name := range w.Authors {
		a := r.Author[i]
		if family := authorFamily(name); family == "" || family != normalizeTitle(a.Family) {
			return false
		}
		given := authorGivenNames(name)
		if len(given) == 0 {
			if w.Year == 0 {
				return false
			}
		} else if !authorsCorroborate(name, a.Family+", "+a.Given) {
			return false
		}
	}
	return true
}

func uniqueCorrection(w work.Work, records []record) (work.Work, bool, error) {
	var lead work.Work
	for _, r := range records {
		if r.correctionTitle() != normalizeTitle(w.Title) {
			continue
		}
		// A second same-title hit with incomplete data cannot disambiguate
		// the first. Never choose by rank or ignore a malformed duplicate.
		if !r.corroborates(w) {
			return w, false, nil
		}
		doi, err := work.NormalizeDOI(strings.TrimSpace(r.DOI))
		if err != nil || (lead.DOI != "" && (lead.DOI != doi || lead.Year != r.year())) {
			return w, false, nil
		}
		lead = w
		lead.DOI, lead.Year = doi, r.year()
	}
	return lead, lead.DOI != "", nil
}
