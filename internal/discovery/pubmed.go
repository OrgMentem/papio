// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package discovery

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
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
// jobs. ESearch selects a page of PMIDs and ESummary retrieves the records.
// Citation searches first build a set of linked PMIDs with ELink.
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
// Ordering stability: a scheduled search (Slim) lists the most recently added
// record first, so a new record pushes older ones deeper and a persisted
// offset re-delivers rows rather than skipping them. An interactive search is ranked by relevance,
// which can shift as PubMed grows. Both stop at the first 9,999 results,
// reported as PageTruncated.
func (p *PubMed) SearchPage(ctx context.Context, params SearchParams, token string) (Page, error) {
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

// search returns the mapped works, the number of PMIDs on this page, and
// the total number of matching records.
func (p *PubMed) search(ctx context.Context, params SearchParams, offset, size int) ([]DiscoveredWork, int, int, error) {
	term, err := p.searchTerm(params)
	if err != nil {
		return nil, 0, 0, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var webEnv string
	if params.HasCitationSnowball() {
		term, webEnv, err = p.linkedTerm(requestCtx, params, term)
		if err != nil {
			return nil, 0, 0, err
		}
		if webEnv == "" {
			return []DiscoveredWork{}, 0, 0, nil
		}
	}
	ids, total, err := p.findIDs(requestCtx, params, term, webEnv, offset, size)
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
	if params.HasFollowTarget() {
		return "", fmt.Errorf("pubmed: follow targets are not supported: %w", ErrUnsupportedParams)
	}
	query := strings.TrimSpace(params.Query)
	if query == "" {
		if !params.HasCitationSnowball() {
			return "", errors.New("pubmed: query or citation seed is required")
		}
		if params.OAOnly {
			return "free full text[sb]", nil
		}
		return "", nil
	}
	if params.OAOnly {
		return "(" + query + ") AND free full text[sb]", nil
	}
	return query, nil
}

func (p *PubMed) findIDs(ctx context.Context, params SearchParams, term, webEnv string, offset, size int) ([]string, int, error) {
	values := url.Values{}
	if webEnv != "" {
		values.Set("WebEnv", webEnv)
		values.Set("usehistory", "y")
	}
	values.Set("term", term)
	values.Set("retmax", strconv.Itoa(size))
	if offset > 0 {
		values.Set("retstart", strconv.Itoa(offset))
	}
	// A person searching wants the best match first. A watch reads its first
	// page to find new records, so it keeps ESearch's default order, most
	// recently added first: a newly indexed record with an older publication
	// date would sit deep in a date sort.
	if !params.Slim {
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
	// ESearch answers in XML here because its JSON form leaves the unknown
	// field tags out of its error list.
	values.Set("retmode", "xml")
	data, err := p.fetch(ctx, "esearch.fcgi", values)
	if err != nil {
		return nil, 0, err
	}
	var payload struct {
		XMLName        xml.Name `xml:"eSearchResult"`
		Error          string   `xml:"ERROR"`
		Count          string   `xml:"Count"`
		IDs            []string `xml:"IdList>Id"`
		FieldsNotFound []string `xml:"ErrorList>FieldNotFound"`
	}
	if err := xml.Unmarshal(data, &payload); err != nil {
		return nil, 0, fmt.Errorf("pubmed: invalid response: %w", err)
	}
	if message := strings.TrimSpace(payload.Error); message != "" {
		return nil, 0, fmt.Errorf("pubmed: search failed: %s", message)
	}
	// PubMed drops a tag it does not know and searches the bare words, which
	// is a broader query than the one asked for.
	if len(payload.FieldsNotFound) != 0 {
		return nil, 0, fmt.Errorf("pubmed: invalid query: unknown field tag [%s]", strings.Join(payload.FieldsNotFound, "], ["))
	}
	total, err := strconv.Atoi(strings.TrimSpace(payload.Count))
	if err != nil || total < 0 {
		return nil, 0, fmt.Errorf("pubmed: invalid result count %q", payload.Count)
	}
	if len(payload.IDs) > size {
		return nil, 0, fmt.Errorf("pubmed: returned %d results for a page of %d", len(payload.IDs), size)
	}
	ids := make([]string, len(payload.IDs))
	for i, raw := range payload.IDs {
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
	values.Set("retmode", "json")
	data, err := p.fetch(ctx, "esummary.fcgi", values)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Error  string                     `json:"error"`
		Result map[string]json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("pubmed: invalid response: %w", err)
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

// fetch requests one E-utility and returns its bounded response body.
func (p *PubMed) fetch(ctx context.Context, utility string, values url.Values) ([]byte, error) {
	base, err := url.Parse(p.baseURL)
	if err != nil || base.Scheme == "" || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, errors.New("pubmed: invalid endpoint configuration")
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + utility
	values.Set("db", "pubmed")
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
		return nil, errors.New("pubmed: could not construct request")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pubmed: request failed: %w", err)
	}
	if resp == nil {
		return nil, errors.New("pubmed: returned an empty response")
	}
	if resp.Body == nil {
		return nil, errors.New("pubmed: response body is missing")
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, errors.New("pubmed: returned HTTP 429 (NCBI rate limit)")
	case resp.StatusCode == http.StatusBadRequest && p.apiKey != "":
		// NCBI answers an unknown key with 400, not 401.
		return nil, errors.New("pubmed: returned HTTP 400 (check the configured NCBI API key)")
	case resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices:
		return nil, fmt.Errorf("pubmed: returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, p.maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("pubmed: invalid response: %w", err)
	}
	if int64(len(data)) > p.maxBody {
		return nil, errors.New("pubmed: invalid response: response exceeds configured limit")
	}
	return data, nil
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
	var doi, pmcid string
	for _, id := range s.ArticleIDs {
		switch strings.ToLower(id.IDType) {
		case "doi":
			if doi == "" {
				doi, _ = work.NormalizeDOI(html.UnescapeString(id.Value))
			}
		case "pmc", "pmcid":
			if pmcid == "" {
				pmcid, _ = work.NormalizePMCID(id.Value)
			}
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
			DOI: doi, PMID: pmid, PMCID: pmcid, Title: pubmedText(s.Title), Authors: authors,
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
