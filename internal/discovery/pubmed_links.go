// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package discovery

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"papio/internal/typedid"
)

// CitationPMID recognizes the PMID forms accepted at the CLI, including a
// PubMed link. An ambiguous ten-digit number still needs its PMID: prefix.
func CitationPMID(seed string) string {
	if seed != "" {
		if id, err := typedid.Classify(seed); err == nil {
			return id.PMID
		}
	}
	return ""
}

// HasPMIDSeed reports whether a citation flag selects PubMed by identifier.
func (params SearchParams) HasPMIDSeed() bool {
	return CitationPMID(params.Cites) != "" || CitationPMID(params.CitedBy) != "" || CitationPMID(params.RelatedTo) != ""
}

// linkedTerm asks ELink to put the selected neighbors on Entrez's history
// server. ESearch can then filter and page even a large citation set without
// fetching every link or sending an unbounded list of IDs. Only the offset
// survives the call: a stored watch cannot depend on a temporary WebEnv.
func (p *PubMed) linkedTerm(ctx context.Context, params SearchParams, filter string) (string, string, error) {
	var seed, link string
	for _, target := range [...]struct{ value, name string }{
		{params.Cites, "pubmed_pubmed_citedin"},
		{params.CitedBy, "pubmed_pubmed_refs"},
		{params.RelatedTo, "pubmed_pubmed"},
	} {
		if value := strings.TrimSpace(target.value); value != "" {
			if seed != "" {
				return "", "", fmt.Errorf("pubmed: supply exactly one citation seed: %w", ErrUnsupportedParams)
			}
			seed, link = value, target.name
		}
	}
	id, err := typedid.Classify(seed)
	if err != nil || (id.PMID == "" && id.DOI == "") {
		return "", "", errors.New("pubmed: use a DOI or PMID:12345678 as the citation seed")
	}
	pmid := id.PMID
	if id.DOI != "" {
		pmid, err = p.pmidForDOI(ctx, id.DOI)
		if err != nil || pmid == "" {
			return "", "", err
		}
	}
	values := url.Values{
		"dbfrom": {"pubmed"}, "id": {pmid}, "linkname": {link},
		"cmd": {"neighbor_history"}, "retmode": {"xml"},
	}
	data, err := p.fetch(ctx, "elink.fcgi", values)
	if err != nil {
		return "", "", err
	}
	var reply struct {
		XMLName xml.Name `xml:"eLinkResult"`
		Error   string   `xml:"ERROR"`
		Sets    []struct {
			Error   string   `xml:"ERROR"`
			From    string   `xml:"DbFrom"`
			IDs     []string `xml:"IdList>Id"`
			WebEnv  string   `xml:"WebEnv"`
			History []struct {
				To   string `xml:"DbTo"`
				Name string `xml:"LinkName"`
				Key  string `xml:"QueryKey"`
			} `xml:"LinkSetDbHistory"`
		} `xml:"LinkSet"`
	}
	if err := xml.Unmarshal(data, &reply); err != nil {
		return "", "", fmt.Errorf("pubmed: invalid ELink response: %w", err)
	}
	if reply.Error != "" || len(reply.Sets) != 1 {
		return "", "", errors.New("pubmed: ELink did not return the requested link set")
	}
	set := reply.Sets[0]
	if set.Error != "" || set.From != "pubmed" || len(set.IDs) != 1 || set.IDs[0] != pmid {
		return "", "", fmt.Errorf("pubmed: ELink failed for PMID %s", pmid)
	}
	if len(set.History) == 0 {
		return "", "", nil // No neighbors for this link type.
	}
	history := set.History[0]
	key, err := strconv.Atoi(history.Key)
	if len(set.History) != 1 || history.To != "pubmed" || history.Name != link || err != nil || key < 1 || strings.TrimSpace(set.WebEnv) == "" {
		return "", "", errors.New("pubmed: invalid ELink history")
	}
	// Similar-article links can include the seed itself.
	term := fmt.Sprintf("(#%d NOT %s[uid])", key, pmid)
	if filter != "" {
		term += " AND (" + filter + ")"
	}
	return term, set.WebEnv, nil
}

// The article identifier field includes publisher IDs as well as DOIs.
// Confirm the DOI on the source record before following its links. The
// filters on the citing papers must never apply to the seed itself.
func (p *PubMed) pmidForDOI(ctx context.Context, doi string) (string, error) {
	if strings.Contains(doi, `"`) {
		return "", errors.New("pubmed: cannot search a DOI containing a quotation mark; supply the PMID instead")
	}
	ids, total, err := p.findIDs(ctx, SearchParams{}, `"`+doi+`"[AID]`, "", 0, 2)
	if err != nil || total == 0 {
		return "", err
	}
	if total != 1 || len(ids) != 1 {
		return "", errors.New("pubmed: the DOI does not identify a single record; supply its PMID instead")
	}
	works, err := p.summaries(ctx, ids, false)
	if err != nil {
		return "", err
	}
	if works[0].Work.DOI != doi {
		return "", errors.New("pubmed: the seed DOI does not match the record; supply its PMID instead")
	}
	return ids[0], nil
}
