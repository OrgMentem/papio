// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package europepmc

import (
	"context"
	"net/url"
	"strings"

	"papio/internal/resolver"
	"papio/internal/work"
)

// renderedPDFURL is Europe PMC's own PDF endpoint for a PMC article. The
// extension recognises the same route.
const renderedPDFURL = "https://europepmc.org/api/getPdf?pmcid="

// find runs the lookup for the strongest identity the work carries. A PMCID
// names the exact full-text record this source hosts, so it is asked first; a
// PMCID no record echoes, or whose record contradicts the work's DOI or PMID,
// falls back to the query the work would have made without one.
func (r *Resolver) find(ctx context.Context, requested work.Work) (*epmcResult, matchMode, error) {
	asked := false
	if pmcid, err := work.NormalizePMCID(requested.PMCID); err == nil {
		result, err := r.findOne(ctx, "PMCID:"+pmcid, matchPMCID, requested, "core")
		if err != nil {
			return nil, matchPMCID, err
		}
		if result != nil && !result.contradicts(requested) {
			return result, matchPMCID, nil
		}
		asked = true
	}
	queryString, mode := buildQuery(requested)
	if queryString == "" {
		return nil, mode, nil
	}
	if asked && r.admit != nil {
		if err := r.admit(ctx); err != nil {
			return nil, mode, err
		}
	}
	result, err := r.findOne(ctx, queryString, mode, requested, "core")
	return result, mode, err
}

func (r *Resolver) findOne(ctx context.Context, query string, mode matchMode, requested work.Work, resultType string) (*epmcResult, error) {
	record, err := r.search(ctx, query, resultType)
	if err != nil || record == nil {
		return nil, err
	}
	return selectResult(record.ResultList.Result, requested, mode), nil
}

// LookupPMCID is LookupPMID for a PubMed Central article id: the bibliographic
// record that echoes the PMCID, open access or not.
func (r *Resolver) LookupPMCID(ctx context.Context, pmcid string) (work.Work, bool, error) {
	normalized, err := work.NormalizePMCID(pmcid)
	if err != nil {
		return work.Work{}, false, resolver.ErrNotApplicable
	}
	result, err := r.findOne(ctx, "PMCID:"+normalized, matchPMCID, work.Work{PMCID: normalized}, "lite")
	if err != nil || result == nil {
		return work.Work{}, false, err
	}
	resolved := resolvedWork(result)
	resolved.PMCID = normalized
	return resolved, true, nil
}

// contradicts reports whether the record names a different DOI or PMID than the
// work does.
func (result *epmcResult) contradicts(requested work.Work) bool {
	record := resolvedWork(result)
	return (requested.DOI != "" && record.DOI != "" && !strings.EqualFold(requested.DOI, record.DOI)) ||
		(requested.PMID != "" && record.PMID != "" && requested.PMID != record.PMID)
}

// linksPMCCopy reports a link to the copy PubMed Central or Europe PMC hosts.
func linksPMCCopy(link string) bool {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "europepmc.org", "www.europepmc.org", "pmc.ncbi.nlm.nih.gov", "www.ncbi.nlm.nih.gov":
		return true
	}
	return false
}

// pmcid returns the record's own canonical PMCID, or "".
func (result *epmcResult) pmcid() string {
	pmcid, err := work.NormalizePMCID(result.PMCID)
	if err != nil {
		return ""
	}
	return pmcid
}

// pmcVersion labels the manifestation PMC holds: an author manuscript is the
// accepted version, not the version of record.
func (result *epmcResult) pmcVersion() string {
	if strings.EqualFold(strings.TrimSpace(result.AuthMan), "Y") {
		return resolver.VersionAccepted
	}
	return resolver.VersionPublished
}

// withRenderedPDF adds Europe PMC's PDF endpoint for a record that says it has
// a PDF but lists none on Europe PMC itself. The caller has already applied the
// open-access gate to the record.
func (result *epmcResult) withRenderedPDF(entries []fullTextURL) []fullTextURL {
	pmcid := result.pmcid()
	if pmcid == "" || !strings.EqualFold(strings.TrimSpace(result.HasPDF), "Y") {
		return entries
	}
	for _, entry := range entries {
		if parsed, err := url.Parse(strings.TrimSpace(entry.URL)); err == nil {
			if host := strings.ToLower(parsed.Hostname()); host == "europepmc.org" || host == "www.europepmc.org" {
				return entries
			}
		}
	}
	return append(entries, fullTextURL{
		AvailabilityCode: "OA", DocumentStyle: "pdf", Site: "Europe_PMC", URL: renderedPDFURL + pmcid,
	})
}
