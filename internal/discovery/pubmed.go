// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"papio/internal/work"
)

const (
	defaultPubMedBaseURL = "https://eutils.ncbi.nlm.nih.gov/entrez/eutils"
	// pubmedTool is the registered-software name NCBI asks every E-utilities
	// client to send, beside a contact email.
	pubmedTool = "papio"
	// pubmedMaxBody bounds one response. A summary lists every author, and a
	// consortium paper names thousands, so the shared 1 MiB default would let
	// one such record fail a whole page.
	pubmedMaxBody = int64(8 << 20)
)

// pubmedResultWindow is how many records ESearch pages through for one PubMed
// query; results past it are unreachable.
const pubmedResultWindow = 9999

// PubMed requires both ends of a date range, so an open end is sent as a year
// outside any publication date.
const (
	pubmedEarliestYear = 1000
	pubmedLatestYear   = 3000
)

// PubMedOptions configures a bounded PubMed discovery client. ContactEmail and
// APIKey are optional: NCBI serves anonymous callers at a lower rate.
type PubMedOptions struct {
	Client           HTTPClient
	ContactEmail     string
	APIKey           string
	BaseURL          string
	MaxResponseBytes int64
}

// PubMed searches PubMed through NCBI E-utilities without creating acquisition
// jobs. Each search is one ESearch request for the matching PMIDs, then, unless
// nothing matched, one ESummary request for that page of records.
type PubMed struct {
	client  HTTPClient
	email   string
	apiKey  string
	baseURL string
	maxBody int64
}

// NewPubMedWithOptions constructs a PubMed discovery client.
func NewPubMedWithOptions(opts PubMedOptions) *PubMed {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultPubMedBaseURL
	}
	maxBody := opts.MaxResponseBytes
	if maxBody <= 0 {
		maxBody = pubmedMaxBody
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &PubMed{
		client: client, email: strings.TrimSpace(opts.ContactEmail),
		apiKey: strings.TrimSpace(opts.APIKey), baseURL: baseURL, maxBody: maxBody,
	}
}

// Name identifies the PubMed discovery backend.
func (*PubMed) Name() string { return "pubmed" }

// Search performs a bounded PubMed query and maps the matching records.
func (p *PubMed) Search(ctx context.Context, params SearchParams) ([]DiscoveredWork, error) {
	works, _, _, err := p.search(ctx, params, 0, pageSize(params))
	return works, err
}

// SearchPage is the paged form of Search, using ESearch's retstart offset.
// Completeness comes from ESearch's count and ID list, not the mapped works,
// because a record without a usable summary is dropped from Works but still
// occupies a position.
//
// Ordering stability: a scheduled search (Slim) is newest first, so a new
// paper pushes older results deeper and a persisted offset re-delivers rows
// rather than skipping them. An interactive search is ranked by relevance,
// which can shift as PubMed grows. Both stop at the first 9,999 results,
// reported as PageTruncated.
func (p *PubMed) SearchPage(ctx context.Context, params SearchParams, token string) (Page, error) {
	if _, err := p.searchTerm(params); err != nil {
		return Page{}, err
	}
	offset := 0
	if token != "" {
		decoded, err := decodePageToken(token, p.Name(), params)
		if err != nil {
			return Page{}, err
		}
		if err := decoded.requireOffset(pubmedResultWindow); err != nil {
			return Page{}, err
		}
		offset = decoded.Offset
	}
	works, returned, total, err := p.search(ctx, params, offset, min(pageSize(params), pubmedResultWindow-offset))
	if err != nil {
		return Page{}, err
	}
	page := Page{Works: works, State: PageExhausted}
	end := offset + returned
	switch {
	case end >= total:
		return page, nil
	case end >= pubmedResultWindow:
		page.State = PageTruncated
		return page, nil
	}
	page.State = PageMore
	page.Next = offsetPageToken(p.Name(), params, end)
	return page, nil
}

// search runs one ESearch and, when it matched, one ESummary for the same
// page. It returns the mapped works, how many PMIDs the page held, and how
// many records the query matched.
func (p *PubMed) search(ctx context.Context, params SearchParams, offset, size int) ([]DiscoveredWork, int, int, error) {
	term, err := p.searchTerm(params)
	if err != nil {
		return nil, 0, 0, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ids, total, err := p.findIDs(requestCtx, params, term, offset, size)
	if err != nil {
		return nil, 0, 0, err
	}
	if len(ids) == 0 {
		if total > offset {
			return nil, 0, 0, fmt.Errorf("pubmed: empty page at offset %d before the reported %d results", offset, total)
		}
		return []DiscoveredWork{}, 0, total, nil
	}
	works, err := p.summaries(requestCtx, ids, params.OAOnly)
	if err != nil {
		return nil, 0, 0, err
	}
	return works, len(ids), total, nil
}

// searchTerm checks the client and parameters every search shares and returns
// the PubMed query. The user's text passes through unescaped so PubMed's own
// syntax (field tags, MeSH terms, Boolean operators) works; the parentheses
// keep its operators from absorbing the free-full-text filter.
func (p *PubMed) searchTerm(params SearchParams) (string, error) {
	if p == nil || p.client == nil {
		return "", errors.New("pubmed: HTTP client is not configured")
	}
	if params.HasCitationSnowball() {
		return "", fmt.Errorf("pubmed: citation snowball is not supported: %w", ErrUnsupportedParams)
	}
	query := strings.TrimSpace(params.Query)
	if query == "" {
		return "", errors.New("pubmed: query is required")
	}
	if params.OAOnly {
		return "(" + query + ") AND free full text[sb]", nil
	}
	return query, nil
}

func (p *PubMed) findIDs(ctx context.Context, params SearchParams, term string, offset, size int) ([]string, int, error) {
	values := url.Values{}
	values.Set("term", term)
	values.Set("retmax", strconv.Itoa(size))
	if offset > 0 {
		values.Set("retstart", strconv.Itoa(offset))
	}
	// A person searching wants the best match first. A watch reads its first
	// page to find new papers, so it needs them there.
	if params.Slim {
		values.Set("sort", "pub_date")
	} else {
		values.Set("sort", "relevance")
	}
	if params.YearFrom > 0 || params.YearTo > 0 {
		from, to := pubmedEarliestYear, pubmedLatestYear
		if params.YearFrom > 0 {
			from = params.YearFrom
		}
		if params.YearTo > 0 {
			to = params.YearTo
		}
		values.Set("datetype", "pdat")
		values.Set("mindate", fmt.Sprintf("%04d", from))
		values.Set("maxdate", fmt.Sprintf("%04d", to))
	}
	var payload struct {
		Error  string `json:"error"`
		Result *struct {
			Error  string   `json:"ERROR"`
			Count  string   `json:"count"`
			IDList []string `json:"idlist"`
		} `json:"esearchresult"`
	}
	if err := p.fetchJSON(ctx, "esearch.fcgi", values, &payload); err != nil {
		return nil, 0, err
	}
	if message := strings.TrimSpace(payload.Error); message != "" {
		return nil, 0, fmt.Errorf("pubmed: search refused: %s", message)
	}
	if payload.Result == nil {
		return nil, 0, errors.New("pubmed: invalid response: no search result")
	}
	if message := strings.TrimSpace(payload.Result.Error); message != "" {
		return nil, 0, fmt.Errorf("pubmed: search failed: %s", message)
	}
	total, err := strconv.Atoi(strings.TrimSpace(payload.Result.Count))
	if err != nil || total < 0 {
		return nil, 0, fmt.Errorf("pubmed: invalid result count %q", payload.Result.Count)
	}
	if len(payload.Result.IDList) > size {
		return nil, 0, fmt.Errorf("pubmed: returned %d results for a page of %d", len(payload.Result.IDList), size)
	}
	ids := make([]string, len(payload.Result.IDList))
	for i, raw := range payload.Result.IDList {
		if ids[i], err = work.NormalizePMID(raw); err != nil {
			return nil, 0, fmt.Errorf("pubmed: invalid response: %w", err)
		}
	}
	return ids, total, nil
}

// summaries fetches one batch of records and maps them in ids order. A record
// PubMed cannot summarize is dropped; a batch with none is a failure, so a
// broken answer never reads as an empty result.
func (p *PubMed) summaries(ctx context.Context, ids []string, freeFullText bool) ([]DiscoveredWork, error) {
	values := url.Values{}
	values.Set("id", strings.Join(ids, ","))
	var payload struct {
		Error  string                     `json:"error"`
		Result map[string]json.RawMessage `json:"result"`
	}
	if err := p.fetchJSON(ctx, "esummary.fcgi", values, &payload); err != nil {
		return nil, err
	}
	if message := strings.TrimSpace(payload.Error); message != "" {
		return nil, fmt.Errorf("pubmed: summaries refused: %s", message)
	}
	works := make([]DiscoveredWork, 0, len(ids))
	for _, id := range ids {
		raw, ok := payload.Result[id]
		if !ok {
			continue
		}
		var summary pubmedSummary
		if err := json.Unmarshal(raw, &summary); err != nil {
			return nil, fmt.Errorf("pubmed: invalid summary for PMID %s: %w", id, err)
		}
		if summary.Error != "" {
			continue
		}
		works = append(works, summary.discovered(id, freeFullText))
	}
	if len(works) == 0 {
		return nil, fmt.Errorf("pubmed: invalid response: no usable summary for %d results", len(ids))
	}
	return works, nil
}

func (p *PubMed) fetchJSON(ctx context.Context, utility string, values url.Values, into any) error {
	base, err := url.Parse(p.baseURL)
	if err != nil || base.Scheme == "" || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return errors.New("pubmed: invalid endpoint configuration")
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + utility
	values.Set("db", "pubmed")
	values.Set("retmode", "json")
	values.Set("tool", pubmedTool)
	if p.email != "" {
		values.Set("email", p.email)
	}
	if p.apiKey != "" {
		values.Set("api_key", p.apiKey)
	}
	base.RawQuery = values.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return errors.New("pubmed: could not construct request")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("pubmed: request failed: %w", err)
	}
	if resp == nil {
		return errors.New("pubmed: returned an empty response")
	}
	if resp.Body == nil {
		return errors.New("pubmed: response body is missing")
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return errors.New("pubmed: returned HTTP 429 (NCBI rate limit)")
	case resp.StatusCode == http.StatusBadRequest && p.apiKey != "":
		// NCBI answers an unknown key with 400, not 401.
		return errors.New("pubmed: returned HTTP 400 (check the configured NCBI API key)")
	case resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices:
		return fmt.Errorf("pubmed: returned HTTP %d", resp.StatusCode)
	}
	if err := decodeBoundedJSON(resp.Body, p.maxBody, into); err != nil {
		return fmt.Errorf("pubmed: invalid response: %w", err)
	}
	return nil
}

type pubmedSummary struct {
	Error           string `json:"error"`
	Title           string `json:"title"`
	PubDate         string `json:"pubdate"`
	EPubDate        string `json:"epubdate"`
	Source          string `json:"source"`
	FullJournalName string `json:"fulljournalname"`
	ISSN            string `json:"issn"`
	ESSN            string `json:"essn"`
	Authors         []struct {
		Name     string `json:"name"`
		AuthType string `json:"authtype"`
	} `json:"authors"`
	ArticleIDs []struct {
		IDType string `json:"idtype"`
		Value  string `json:"value"`
	} `json:"articleids"`
}

func (s pubmedSummary) discovered(pmid string, freeFullText bool) DiscoveredWork {
	authors := make([]string, 0, len(s.Authors))
	for _, author := range s.Authors {
		name := pubmedText(author.Name)
		switch author.AuthType {
		case "Author":
			name = pubmedAuthorName(name)
		case "", "CollectiveName":
		default:
			// Investigators and editors did not write the paper.
			continue
		}
		if name != "" {
			authors = append(authors, name)
		}
	}
	doi := ""
	for _, id := range s.ArticleIDs {
		if id.IDType != "doi" {
			continue
		}
		if normalized, err := work.NormalizeDOI(html.UnescapeString(id.Value)); err == nil {
			doi = normalized
			break
		}
	}
	year := pubmedYear(s.PubDate)
	if year == 0 {
		year = pubmedYear(s.EPubDate)
	}
	container := pubmedText(s.FullJournalName)
	if container == "" {
		container = pubmedText(s.Source)
	}
	issn := strings.TrimSpace(s.ISSN)
	if issn == "" {
		issn = strings.TrimSpace(s.ESSN)
	}
	return DiscoveredWork{
		Work: work.Work{
			DOI: doi, PMID: pmid, Title: pubmedText(s.Title), Authors: authors,
			Year: year, Container: container,
		},
		ISSN: issn,
		// A summary does not say whether the full text is free, so only the
		// filter's own promise can set this.
		IsOA:      freeFullText,
		Source:    "pubmed",
		MatchKind: MatchUnscored,
	}
}

var (
	pubmedMarkupRE = regexp.MustCompile(`(?i)</?(?:i|b|u|em|strong|sup|sub)>`)
	pubmedYearRE   = regexp.MustCompile(`\b(?:1[5-9]|2[01])[0-9]{2}\b`)
)

// pubmedText turns a summary value into plain text: PubMed sends inline
// formatting as escaped tags ("&lt;i&gt;Escherichia coli&lt;/i&gt;").
func pubmedText(value string) string {
	value = pubmedMarkupRE.ReplaceAllString(html.UnescapeString(value), "")
	return strings.Join(strings.Fields(html.UnescapeString(value)), " ")
}

// pubmedYear reads the first year in a publication date such as
// "2024 Jan 15", "2023 Dec-2024 Jan" or "Winter 1998".
func pubmedYear(date string) int {
	year, _ := strconv.Atoi(pubmedYearRE.FindString(date))
	return year
}

var pubmedNameSuffixes = []string{"Jr", "Sr", "2nd", "3rd", "4th", "5th", "6th"}

// pubmedAuthorName rewrites a MEDLINE name ("van der Berg JK", "King ML Jr")
// with a comma after the surname. Other sources write given names first, and
// papio's author matching would read the initials in "Smith JA" as a surname;
// with the comma it reads the order correctly. A name without trailing
// initials is returned unchanged.
func pubmedAuthorName(name string) string {
	tokens := strings.Fields(name)
	initials := len(tokens) - 1
	if initials > 1 && slices.Contains(pubmedNameSuffixes, tokens[initials]) {
		initials--
	}
	if initials < 1 || utf8.RuneCountInString(tokens[initials]) > 4 ||
		strings.ContainsFunc(tokens[initials], func(r rune) bool { return !unicode.IsUpper(r) }) {
		return name
	}
	return strings.Join(tokens[:initials], " ") + ", " + strings.Join(tokens[initials:], " ")
}
