// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package discovery searches OpenAlex for works without creating acquisition jobs.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"papio/internal/work"
)

const (
	defaultBaseURL   = "https://api.openalex.org/works"
	defaultVersion   = "0.1.0-dev"
	defaultLimit     = 20
	maxLimit         = 50
	defaultMaxBody   = int64(1 << 20)
	maxAbstractWords = 20_000
)

// DefaultLimit and MaxLimit are normalizeParams's own effective-limit clamp
// bounds, exported as aliases (not a second definition) so a caller outside
// this package — internal/cli's truncation-honesty computation — can compute
// the same effective limit discovery.search will actually use instead of
// duplicating these numbers and risking drift. See internal/agentjson.Capped
// and its callers.
const (
	DefaultLimit = defaultLimit
	MaxLimit     = maxLimit
)

// ErrWorkNotFound means the source answered the DOI lookup with no record.
var ErrWorkNotFound = errors.New("discovery: DOI was not found")

const slimFields = "id,doi,title,display_name,publication_year,publication_date,authorships,primary_location,open_access,cited_by_count"

// HTTPClient is the injected HTTP dependency used to call OpenAlex.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Options configures a Client. ContactEmail is required for OpenAlex's polite
// pool. APIKey is the account credential; without it this client stays on the
// anonymous per-IP quota even when the resolver holds a key, which splits
// papio's OpenAlex traffic across two budgets that the budget manager counts
// as one source. BaseURL exists only for an explicitly configured loopback
// development endpoint.
type Options struct {
	Client           HTTPClient
	ContactEmail     string
	APIKey           string
	BaseURL          string
	Version          string
	MaxResponseBytes int64
}

// ErrUnsupportedParams marks a search capability the backend does not offer,
// not a backend outage. Multi skips it unless no selected source can answer.
var ErrUnsupportedParams = errors.New("discovery: unsupported search parameters")

// SearchParams selects works from configured sources. Slim is an internal-only
// mode for callers that do not need abstract_inverted_index and must keep
// response sizes bounded on broad scheduled searches.
type SearchParams struct {
	Query     string `json:"query,omitempty"`
	Limit     int    `json:"limit"`
	YearFrom  int    `json:"year_from,omitempty"`
	YearTo    int    `json:"year_to,omitempty"`
	OAOnly    bool   `json:"oa_only,omitempty"`
	Cites     string `json:"cites,omitempty"`
	CitedBy   string `json:"cited_by,omitempty"`
	RelatedTo string `json:"related_to,omitempty"`
	Source    string `json:"source,omitempty"`
	Slim      bool   `json:"-"`
	// AuthorID (ORCID iD or OpenAlex author ID), SourceISSN (ISSN or OpenAlex
	// source ID) and CitesWorks (OpenAlex work IDs, any of which a hit cites)
	// follow a target. They are internal-only, like Slim: the params of
	// discovery.search are strict, so an older daemon would refuse them.
	AuthorID   string   `json:"-"`
	SourceISSN string   `json:"-"`
	CitesWorks []string `json:"-"`
}

// HasCitationSnowball reports whether the parameters select a citation-based
// search, which can run without a free-text query.
func (params SearchParams) HasCitationSnowball() bool {
	return strings.TrimSpace(params.Cites) != "" ||
		strings.TrimSpace(params.CitedBy) != "" ||
		strings.TrimSpace(params.RelatedTo) != ""
}

// DiscoveredWork is the durable, acquisition-neutral description returned by
// a discovery search. It intentionally contains no request credentials.
//
// MatchScore and MatchKind are always present, including as a zero and
// MatchUnscored when no title judgement applied, so the shape never varies by
// invocation.
type DiscoveredWork struct {
	publicationDate string    // Full OpenAlex date for ordering citation batches; not a wire field.
	Work            work.Work `json:"work"`
	OpenAlexID      string    `json:"openalex_id"`
	IsOA            bool      `json:"is_oa"`
	OAURL           string    `json:"oa_url"`
	CitedBy         int       `json:"cited_by"`
	Abstract        string    `json:"abstract"`
	Owned           bool      `json:"owned"`
	OwnedItemKey    string    `json:"owned_item_key,omitempty"`
	Source          string    `json:"source,omitempty"`
	// ISSN is the journal's ISSN when the backend reports one (PubMed). It
	// describes the container, not the work, so it is not an identifier. It is
	// omitted when empty because IPC results decode strictly.
	ISSN string `json:"issn,omitempty"`
	// MatchScore is how well this work's title answers the query, 0..1.
	MatchScore float64 `json:"match_score"`
	// MatchKind explains the score: see the Match* constants. Confident
	// reports which kinds mean the work is very likely the one asked for.
	MatchKind string `json:"match_kind"`
	// AuthorIDs and Venue carry the identifiers that seed an author or venue
	// watch. Only OpenAlex supplies them, and only the _v2 search methods
	// return them (WithoutFollowIDs).
	AuthorIDs []AuthorRef `json:"author_ids,omitempty"`
	Venue     *VenueRef   `json:"venue,omitempty"`
}

// Client searches OpenAlex works.
type Client struct {
	client  HTTPClient
	email   string
	apiKey  string
	baseURL string
	version string
	maxBody int64
}

// SourceOpenAlex and its siblings are the backend names a search or a watch
// can pin.
const (
	SourceOpenAlex        = "openalex"
	SourceSemanticScholar = "semanticscholar"
	SourceArxiv           = "arxiv"
)

// Name identifies the OpenAlex backend.
func (c *Client) Name() string {
	return SourceOpenAlex
}

// NewWithOptions constructs a client with a bounded ten-second default HTTP
// client. Tests may inject a transport through Options.Client.
func NewWithOptions(opts Options) *Client {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = defaultVersion
	}
	maxBody := opts.MaxResponseBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBody
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{
		client: client, email: strings.TrimSpace(opts.ContactEmail),
		apiKey: strings.TrimSpace(opts.APIKey), baseURL: baseURL,
		version: version, maxBody: maxBody,
	}
}

// Search performs bounded OpenAlex requests and returns the mapped works. It
// never creates or mutates an acquisition job.
func (c *Client) Search(ctx context.Context, params SearchParams) ([]DiscoveredWork, error) {
	query, err := c.searchQuery(params)
	if err != nil {
		return nil, err
	}
	if len(params.CitesWorks) > 0 {
		page, err := c.citingPage(ctx, params, query, "")
		return page.Works, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	citationFilters, err := c.citationFilters(requestCtx, params)
	if err != nil {
		return nil, err
	}
	endpoint, err := c.searchURL(params, query, citationFilters)
	if err != nil {
		return nil, err
	}
	payload, err := c.fetchWorks(requestCtx, endpoint)
	if err != nil {
		return nil, err
	}
	return payload.works(), nil
}

// SearchPage is the paged form of Search, using OpenAlex cursor paging: the
// first page sends cursor=* and each later page sends the meta.next_cursor the
// previous page returned. Cursor paging has no result window, unlike OpenAlex's
// page=N paging, which stops at 10,000 results.
//
// Ordering stability: pages keep Search's ordering, which is OpenAlex's default
// sort — relevance_score descending when a free-text query is present, and
// OpenAlex's own default order for a citation-only search. The cursor encodes
// the last row's sort values, not a server-side session, so a persisted token
// stays usable across days; but relevance scores and the corpus both drift as
// OpenAlex reindexes, so a resumed walk can skip works that moved above the
// cursor or repeat ones that moved below it. Callers treating a walk as
// coverage should restart from an empty token once it is exhausted.
func (c *Client) SearchPage(ctx context.Context, params SearchParams, token string) (Page, error) {
	query, err := c.searchQuery(params)
	if err != nil {
		return Page{}, err
	}
	if len(params.CitesWorks) > 0 {
		return c.citingPage(ctx, params, query, token)
	}
	cursor := "*"
	var seeds map[string]string
	if token != "" {
		decoded, err := decodePageToken(token, c.Name(), params)
		if err != nil {
			return Page{}, err
		}
		if err := validateOpenAlexPageToken(decoded, params); err != nil {
			return Page{}, err
		}
		cursor, seeds = decoded.Cursor, decoded.Seeds
	}
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if token == "" {
		if seeds, err = c.resolveSeeds(requestCtx, params); err != nil {
			return Page{}, err
		}
	}
	works, next, err := c.fetchCursorPage(requestCtx, params, query, seedFilters(seeds), cursor)
	if err != nil {
		return Page{}, err
	}
	page := Page{Works: works, State: PageExhausted}
	if next == "" {
		return page, nil
	}
	page.State = PageMore
	page.Next = encodePageToken(pageToken{
		Backend: c.Name(), Fingerprint: searchFingerprint(params), Cursor: next, Seeds: seeds,
	})
	return page, nil
}

// fetchCursorPage requests one cursor page and returns its works with the next
// cursor, which is empty at the end of the result set.
func (c *Client) fetchCursorPage(ctx context.Context, params SearchParams, query string, filters []string, cursor string) ([]DiscoveredWork, string, error) {
	endpoint, err := c.searchURL(params, query, filters)
	if err != nil {
		return nil, "", err
	}
	values := endpoint.Query()
	values.Set("cursor", cursor)
	endpoint.RawQuery = values.Encode()
	payload, err := c.fetchWorksBounded(ctx, endpoint)
	if err != nil {
		return nil, "", err
	}
	next := strings.TrimSpace(payload.Meta.NextCursor)
	// OpenAlex ends a cursor walk with a null next_cursor, and an empty page
	// means nothing is left even if a cursor came back with it.
	if next == "" || len(payload.Results) == 0 {
		return payload.works(), "", nil
	}
	if next == cursor {
		return nil, "", errors.New("discovery: OpenAlex cursor did not advance")
	}
	if len(next) > maxOpenAlexCursorBytes {
		return nil, "", fmt.Errorf("discovery: OpenAlex cursor exceeds %d bytes", maxOpenAlexCursorBytes)
	}
	return payload.works(), next, nil
}

// maxOpenAlexCursorBytes bounds a cursor carried in a page token. Real cursors
// are about a hundred bytes; the bound keeps an issued token decodable.
const maxOpenAlexCursorBytes = 1024

// validateOpenAlexPageToken checks a decoded token's cursor and that it carries
// a well-formed resolved work ID for exactly the citation seeds params names.
func validateOpenAlexPageToken(token pageToken, params SearchParams) error {
	if token.Offset != 0 || len(token.Pending) != 0 || token.Cursor == "" || token.Cursor == "*" || len(token.Cursor) > maxOpenAlexCursorBytes {
		return fmt.Errorf("%w: openalex token needs a continuation cursor", ErrInvalidPageToken)
	}
	wanted := 0
	for _, seed := range openAlexSeeds(params) {
		if strings.TrimSpace(seed.doi) == "" {
			continue
		}
		wanted++
		if id, ok := token.Seeds[seed.filter]; !ok || !validOpenAlexWorkID(id) {
			return fmt.Errorf("%w: openalex token lacks a valid %s seed", ErrInvalidPageToken, seed.filter)
		}
	}
	if len(token.Seeds) != wanted {
		return fmt.Errorf("%w: openalex token carries unexpected seeds", ErrInvalidPageToken)
	}
	return nil
}

func validOpenAlexWorkID(id string) bool {
	if openAlexWorkID(id) != id {
		return false
	}
	for _, r := range id[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// searchQuery checks the client and parameters every search shares and
// returns the trimmed free-text query.
func (c *Client) searchQuery(params SearchParams) (string, error) {
	if c == nil || c.client == nil {
		return "", errors.New("discovery: HTTP client is not configured")
	}
	if c.email == "" {
		return "", errors.New("discovery: contact email is required for the OpenAlex polite pool")
	}
	query := strings.TrimSpace(params.Query)
	if query == "" && !params.HasCitationSnowball() && !params.HasFollowTarget() {
		return "", errors.New("discovery: query is required unless a citation snowball DOI is supplied")
	}
	return query, nil
}

func (c *Client) fetchWorks(ctx context.Context, endpoint *url.URL) (searchResponse, error) {
	resp, err := c.do(ctx, endpoint)
	if err != nil {
		return searchResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return searchResponse{}, fmt.Errorf("discovery: OpenAlex returned HTTP %d", resp.StatusCode)
	}
	var payload searchResponse
	if err := decodeBoundedJSON(resp.Body, c.maxBody, &payload); err != nil {
		return searchResponse{}, fmt.Errorf("discovery: invalid OpenAlex response: %w", err)
	}
	return payload, nil
}

// LookupWork retrieves one OpenAlex work by DOI using the same bounded,
// polite request path as Search.
func (c *Client) LookupWork(ctx context.Context, doi string) (DiscoveredWork, error) {
	if c == nil || c.client == nil {
		return DiscoveredWork{}, errors.New("discovery: HTTP client is not configured")
	}
	if c.email == "" {
		return DiscoveredWork{}, errors.New("discovery: contact email is required for the OpenAlex polite pool")
	}
	normalized, err := work.NormalizeDOI(doi)
	if err != nil {
		return DiscoveredWork{}, fmt.Errorf("discovery: invalid DOI: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint, err := c.seedURL(normalized)
	if err != nil {
		return DiscoveredWork{}, err
	}
	resp, err := c.do(requestCtx, endpoint)
	if err != nil {
		return DiscoveredWork{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return DiscoveredWork{}, fmt.Errorf("discovery: OpenAlex DOI %q was not found: %w", normalized, ErrWorkNotFound)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return DiscoveredWork{}, fmt.Errorf("discovery: OpenAlex returned HTTP %d looking up DOI %q", resp.StatusCode, normalized)
	}
	var record workRecord
	if err := decodeBoundedJSON(resp.Body, c.maxBody, &record); err != nil {
		return DiscoveredWork{}, fmt.Errorf("discovery: invalid OpenAlex work response: %w", err)
	}
	return discoveredWork(record), nil
}

func (c *Client) do(ctx context.Context, endpoint *url.URL) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("discovery: could not construct request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", fmt.Sprintf("papio/%s (mailto:%s)", c.version, c.email))
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("discovery: OpenAlex request failed: %w", err)
	}
	if resp == nil {
		return nil, errors.New("discovery: OpenAlex returned an empty response")
	}
	if resp.Body == nil {
		return nil, errors.New("discovery: OpenAlex response body is missing")
	}
	return resp, nil
}

type citationSeed struct {
	filter string
	doi    string
}

// openAlexSeeds lists the citation seeds in the fixed order their filters are
// written, so filter strings stay deterministic.
func openAlexSeeds(params SearchParams) []citationSeed {
	return []citationSeed{
		{filter: "cites", doi: params.Cites},
		{filter: "cited_by", doi: params.CitedBy},
		{filter: "related_to", doi: params.RelatedTo},
	}
}

func (c *Client) citationFilters(ctx context.Context, params SearchParams) ([]string, error) {
	seeds, err := c.resolveSeeds(ctx, params)
	if err != nil {
		return nil, err
	}
	return seedFilters(seeds), nil
}

// resolveSeeds maps each supplied citation filter to its OpenAlex work ID,
// resolving each distinct DOI once. It returns nil when no seed is supplied.
func (c *Client) resolveSeeds(ctx context.Context, params SearchParams) (map[string]string, error) {
	var seeds map[string]string
	resolved := make(map[string]string, 3)
	for _, seed := range openAlexSeeds(params) {
		if strings.TrimSpace(seed.doi) == "" {
			continue
		}
		doi, err := work.NormalizeDOI(seed.doi)
		if err != nil {
			return nil, fmt.Errorf("discovery: invalid DOI for %s: %w", seed.filter, err)
		}
		workID, ok := resolved[doi]
		if !ok {
			workID, err = c.resolveDOI(ctx, doi)
			if err != nil {
				return nil, err
			}
			resolved[doi] = workID
		}
		if seeds == nil {
			seeds = make(map[string]string, 3)
		}
		seeds[seed.filter] = workID
	}
	return seeds, nil
}

// seedFilters renders resolved seeds as OpenAlex filter clauses in
// openAlexSeeds order.
func seedFilters(seeds map[string]string) []string {
	filters := make([]string, 0, len(seeds))
	for _, seed := range openAlexSeeds(SearchParams{}) {
		if workID, ok := seeds[seed.filter]; ok {
			filters = append(filters, seed.filter+":"+workID)
		}
	}
	return filters
}

func (c *Client) resolveDOI(ctx context.Context, doi string) (string, error) {
	endpoint, err := c.seedURL(doi)
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, endpoint)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("discovery: OpenAlex seed DOI %q was not found", doi)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("discovery: OpenAlex returned HTTP %d resolving DOI %q", resp.StatusCode, doi)
	}
	var seed workRecord
	if err := decodeBoundedJSON(resp.Body, c.maxBody, &seed); err != nil {
		return "", fmt.Errorf("discovery: invalid OpenAlex seed response: %w", err)
	}
	workID := openAlexWorkID(seed.ID)
	if workID == "" {
		return "", fmt.Errorf("discovery: OpenAlex returned no work ID for DOI %q", doi)
	}
	return workID, nil
}

func (c *Client) seedURL(doi string) (*url.URL, error) {
	base, err := c.openAlexBaseURL()
	if err != nil {
		return nil, err
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/doi:" + doi
	base.RawPath = ""
	values := base.Query()
	values.Set("mailto", c.email)
	c.authenticate(values)
	base.RawQuery = values.Encode()
	return base, nil
}

// authenticate presents the OpenAlex account credential. Every request this
// client makes goes through here or it silently draws on the anonymous per-IP
// quota, which is shared with every other tool on the machine and is the
// budget a 309-work cohort exhausted twice in one day.
func (c *Client) authenticate(values url.Values) {
	if c.apiKey != "" {
		values.Set("api_key", c.apiKey)
	}
}

func openAlexWorkID(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "https://openalex.org/")
	value = strings.TrimPrefix(value, "http://openalex.org/")
	if len(value) < 2 || value[0] != 'W' {
		return ""
	}
	return value
}

func (c *Client) searchURL(params SearchParams, query string, citationFilters []string) (*url.URL, error) {
	base, err := c.openAlexBaseURL()
	if err != nil {
		return nil, err
	}
	targets, err := followFilters(params)
	if err != nil {
		return nil, err
	}
	normalized := normalizeParams(params)
	values := base.Query()
	if query != "" {
		values.Set("search", query)
	}
	values.Set("per-page", strconv.Itoa(normalized.Limit))
	values.Set("mailto", c.email)
	c.authenticate(values)
	if normalized.Slim {
		values.Set("select", slimFields)
	}
	if normalized.HasFollowTarget() {
		values.Set("sort", followSort)
	}
	filters := make([]string, 0, 3+len(targets)+len(citationFilters))
	if normalized.YearFrom > 0 {
		filters = append(filters, fmt.Sprintf("from_publication_date:%04d-01-01", normalized.YearFrom))
	}
	if normalized.YearTo > 0 {
		filters = append(filters, fmt.Sprintf("to_publication_date:%04d-12-31", normalized.YearTo))
	}
	if normalized.OAOnly {
		filters = append(filters, "open_access.is_oa:true")
	}
	filters = append(filters, targets...)
	filters = append(filters, citationFilters...)
	if len(filters) > 0 {
		values.Set("filter", strings.Join(filters, ","))
	}
	base.RawQuery = values.Encode()
	return base, nil
}

func (c *Client) openAlexBaseURL() (*url.URL, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Scheme == "" || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, errors.New("discovery: invalid OpenAlex endpoint configuration")
	}
	return base, nil
}

func normalizeParams(params SearchParams) SearchParams {
	// Only PubMed accepts PMID seeds. Do not send them to DOI-only sources
	// or let a refusal there stop a --new-only scan before it reaches PubMed.
	if params.Source == "" && params.HasPMIDSeed() {
		params.Source = "pubmed"
	}
	if params.Limit == 0 {
		params.Limit = defaultLimit
	} else if params.Limit < 1 {
		params.Limit = 1
	} else if params.Limit > maxLimit {
		params.Limit = maxLimit
	}
	return params
}

type searchResponse struct {
	Meta struct {
		NextCursor string `json:"next_cursor"`
	} `json:"meta"`
	Results []workRecord `json:"results"`
}

func (payload searchResponse) works() []DiscoveredWork {
	works := make([]DiscoveredWork, 0, len(payload.Results))
	for _, record := range payload.Results {
		works = append(works, discoveredWork(record))
	}
	return works
}

type workRecord struct {
	ID                    string           `json:"id"`
	DOI                   string           `json:"doi"`
	Title                 string           `json:"title"`
	PublicationYear       int              `json:"publication_year"`
	PublicationDate       string           `json:"publication_date"`
	Authorships           []authorship     `json:"authorships"`
	PrimaryLocation       *primaryLocation `json:"primary_location"`
	OpenAccess            openAccess       `json:"open_access"`
	CitedByCount          int              `json:"cited_by_count"`
	AbstractInvertedIndex map[string][]int `json:"abstract_inverted_index"`
}

type authorship struct {
	Author struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		ORCID       string `json:"orcid"`
	} `json:"author"`
}

type primaryLocation struct {
	Source *source `json:"source"`
}

type source struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	ISSNL       string `json:"issn_l"`
}

type openAccess struct {
	IsOA  bool   `json:"is_oa"`
	OAURL string `json:"oa_url"`
}

func discoveredWork(record workRecord) DiscoveredWork {
	authors := make([]string, 0, len(record.Authorships))
	var authorIDs []AuthorRef
	for _, authorship := range record.Authorships {
		if name := strings.TrimSpace(authorship.Author.DisplayName); name != "" {
			authors = append(authors, name)
			if ref := authorRef(name, authorship); ref.OpenAlexID != "" || ref.ORCID != "" {
				authorIDs = append(authorIDs, ref)
			}
		}
	}
	container := ""
	var venue *VenueRef
	if record.PrimaryLocation != nil && record.PrimaryLocation.Source != nil {
		container = strings.TrimSpace(record.PrimaryLocation.Source.DisplayName)
		venue = venueRef(container, *record.PrimaryLocation.Source)
	}
	doi := ""
	if normalized, err := work.NormalizeDOI(record.DOI); err == nil {
		doi = normalized
	}
	return DiscoveredWork{
		Work: work.Work{
			DOI: doi, Title: strings.TrimSpace(record.Title), Authors: authors,
			Year: record.PublicationYear, Container: container,
		},
		OpenAlexID:      strings.TrimSpace(record.ID),
		publicationDate: record.PublicationDate,
		IsOA:            record.OpenAccess.IsOA,
		OAURL:           strings.TrimSpace(record.OpenAccess.OAURL),
		CitedBy:         record.CitedByCount,
		Abstract:        invertAbstract(record.AbstractInvertedIndex),
		Source:          SourceOpenAlex,
		AuthorIDs:       authorIDs,
		Venue:           venue,
		// MatchScore/MatchKind are not judged here — Search and LookupWork
		// return this straight to the caller without going through rank, so
		// this is the only place their zero value is set. MatchUnscored keeps
		// the DiscoveredWork.MatchKind invariant true unconditionally, instead
		// of just for rows rank has touched.
		MatchKind: MatchUnscored,
	}
}

type abstractToken struct {
	position int
	word     string
}

func invertAbstract(index map[string][]int) string {
	if len(index) == 0 {
		return ""
	}
	count := 0
	for _, positions := range index {
		count += len(positions)
		if count > maxAbstractWords {
			return ""
		}
	}
	tokens := make([]abstractToken, 0, count)
	for word, positions := range index {
		for _, position := range positions {
			if position >= 0 {
				tokens = append(tokens, abstractToken{position: position, word: word})
			}
		}
	}
	sort.Slice(tokens, func(i, j int) bool {
		if tokens[i].position == tokens[j].position {
			return tokens[i].word < tokens[j].word
		}
		return tokens[i].position < tokens[j].position
	})
	words := make([]string, len(tokens))
	for i, token := range tokens {
		words[i] = token.word
	}
	return strings.Join(words, " ")
}

func decodeBoundedJSON(body io.Reader, maxBody int64, into any) error {
	reader := io.LimitReader(body, maxBody+1)
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	if int64(len(data)) > maxBody {
		return errors.New("response exceeds configured limit")
	}
	return json.Unmarshal(data, into)
}
