// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package unpaywall resolves DOI records from the Unpaywall v2 API.
package unpaywall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"papio/internal/redact"
	"papio/internal/resolver"
	"papio/internal/resolvers"
	"papio/internal/resolvers/oalocation"
	"papio/internal/work"
)

const (
	defaultBaseURL = "https://api.unpaywall.org/v2"
	defaultMaxBody = int64(1 << 20)
)

// HTTPClient is the injected HTTP dependency used to call Unpaywall.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Options configures a Resolver. BaseURL is the v2 endpoint root and is
// intended for tests or explicitly configured development endpoints.
type Options struct {
	Client           HTTPClient
	ContactEmail     string
	BaseURL          string
	MaxResponseBytes int64
	CacheDir         string // Parent for a private metadata cache. Empty disables disk reuse.
}

// Resolver implements resolver.Resolver using Unpaywall's DOI-only API.
type Resolver struct {
	client  HTTPClient
	email   string
	baseURL string
	maxBody int64
	disk    diskCache
	lookups lookupCache
}

var _ resolver.Resolver = (*Resolver)(nil)

// NewWithOptions constructs a resolver with injected dependencies.
func NewWithOptions(opts Options) *Resolver {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	maxBody := opts.MaxResponseBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBody
	}
	email := strings.TrimSpace(opts.ContactEmail)
	return &Resolver{
		client:  opts.Client,
		email:   email,
		baseURL: baseURL,
		maxBody: maxBody,
		disk:    newDiskCache(opts.CacheDir, baseURL, email, maxBody),
	}
}

// Name identifies this adapter to the resolver registry.
func (*Resolver) Name() string { return "unpaywall" }

// Resolve returns open PDFs in preference order, or one legal landing page.
func (r *Resolver) Resolve(ctx context.Context, requested work.Work) ([]resolver.Candidate, error) {
	if r.client == nil {
		return nil, errors.New("unpaywall: HTTP client is not configured")
	}
	if r.email == "" {
		return nil, errors.New("unpaywall: contact email is required; configure an address accepted by Unpaywall")
	}
	if !validHTTPURL(r.baseURL) {
		return nil, errors.New("unpaywall: invalid endpoint configuration")
	}
	if strings.TrimSpace(requested.DOI) == "" {
		return nil, nil
	}
	doi, err := work.NormalizeDOI(requested.DOI)
	if err != nil {
		return nil, nil
	}

	record, err := r.lookup(ctx, doi)
	if err != nil || record == nil {
		return nil, err
	}
	return candidatesFor(ctx, *record), nil
}

func (r *Resolver) fetch(ctx context.Context, doi string, prior *entry) (*entry, error) {
	endpoint, err := r.endpointURL(doi)
	if err != nil {
		return nil, errors.New("unpaywall: invalid endpoint configuration")
	}
	query := endpoint.Query()
	query.Set("email", r.email)
	endpoint.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("unpaywall: could not construct request")
	}
	req.Header.Set("Accept", "application/json")
	if prior != nil && prior.ETag != "" {
		req.Header.Set("If-None-Match", prior.ETag)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, resolvers.RequestFailure(r.Name(), err)
	}
	if resp == nil {
		return nil, &resolver.TemporaryError{Err: errors.New("unpaywall: empty HTTP response")}
	}
	if resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	// A validator describes the final resource, not a redirect that led
	// there. Never send it to the original DOI endpoint on the next lookup.
	redirected := resp.Request != nil && resp.Request.URL != nil && *resp.Request.URL != *req.URL
	switch {
	case resp.StatusCode == http.StatusNotModified && prior != nil && prior.ETag != "":
		tags := resp.Header.Values("ETag")
		if redirected || len(tags) > 1 || (len(tags) == 1 && strings.TrimPrefix(tags[0], "W/") != strings.TrimPrefix(prior.ETag, "W/")) {
			return nil, &resolver.TemporaryError{Err: errors.New("unpaywall: validator mismatch")}
		}
		return newEntry(prior.Record, resp.Header, prior), nil
	case resp.StatusCode == http.StatusNotFound:
		if redirected || !cleanMiss(resp, r.maxBody, doi) {
			return &entry{}, nil
		}
		return newEntry(nil, resp.Header, nil), nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, errors.New("unpaywall: request was rejected (check the configured contact email and API access)")
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests:
		return nil, temporaryStatus("unpaywall", resp)
	case resp.StatusCode >= 500 && resp.StatusCode <= 599:
		return nil, temporaryStatus("unpaywall", resp)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, fmt.Errorf("unpaywall: unexpected HTTP status %d", resp.StatusCode)
	}
	if resp.Body == nil {
		return &entry{}, errors.New("unpaywall: response body is missing")
	}

	var payload struct {
		response
		Error  json.RawMessage `json:"error"`
		Status int             `json:"HTTP_status_code"`
	}
	if err := decodeBoundedJSON(resp.Body, r.maxBody, &payload); err != nil {
		return &entry{}, fmt.Errorf("unpaywall: invalid response: %w", err)
	}
	record := &payload.response
	if !matchesDOI(*record, doi) || record.IsOA == nil || (payload.Status != 0 && payload.Status != http.StatusOK) {
		return &entry{}, nil
	}
	if len(payload.Error) != 0 && string(payload.Error) != "false" && string(payload.Error) != "null" {
		return &entry{}, nil
	}
	// Keep the provider's best copy first, but do not let publisher variants
	// crowd a repository copy out of the three available PDF slots.
	if *record.IsOA && record.BestOALocation != nil && record.BestOALocation.HostType == "publisher" && pdfURL(record.BestOALocation) != "" {
		best, _, _ := strings.Cut(pdfURL(record.BestOALocation), "#")
		for i := range record.OALocations {
			loc := &record.OALocations[i]
			if loc.HostType != "repository" {
				continue
			}
			key, _, _ := strings.Cut(pdfURL(loc), "#")
			if key != "" && key != best {
				repo := *loc
				copy(record.OALocations[1:i+1], record.OALocations[:i])
				record.OALocations[0] = repo
				break
			}
		}
	}
	if redirected || resp.StatusCode != http.StatusOK {
		return &entry{Record: record}, nil
	}
	return newEntry(record, resp.Header, nil), nil
}

// A gateway refusal can also arrive as a 404. Only remember an empty
// miss or the API's DOI-not-found response, never the body itself.
func cleanMiss(resp *http.Response, maxBody int64, doi string) bool {
	if resp.Body == nil {
		return false
	}
	limit := min(maxBody, 4096)
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	var miss struct {
		response
		Status  int    `json:"HTTP_status_code"`
		Message string `json:"message"`
		Error   bool   `json:"error"`
	}
	return json.Unmarshal(body, &miss) == nil && miss.Status == http.StatusNotFound && miss.Error &&
		miss.IsOA == nil && ((miss.DOI == "" && miss.DOIURL == "") || matchesDOI(miss.response, doi)) &&
		strings.EqualFold(strings.TrimSuffix(miss.Message, "."), "DOI not found")
}

// Build fresh candidates and report the venue to each caller's own sink.
func candidatesFor(ctx context.Context, record response) []resolver.Candidate {
	// Before the open-access check: a paywalled record still names its journal.
	resolver.ReportVenue(ctx, work.NewVenue(record.JournalName,
		append([]string{record.JournalISSNL}, strings.Split(record.JournalISSNs, ",")...)...))
	if !*record.IsOA {
		return nil
	}

	resolved := resolvedWork(record)
	var candidates []resolver.Candidate
	for choice := range oalocation.Select(record.BestOALocation, record.OALocations, pdfURL, landingURL) {
		loc := choice.Location
		landing := choice.URL
		if choice.Direct {
			landing = firstValidURL(loc.URLForLandingPage, loc.URL, record.DOIURL)
		}
		candidate := resolver.Candidate{
			Source:             "unpaywall",
			URL:                choice.URL,
			Landing:            landing,
			Version:            mapVersion(loc.Version),
			AccessBasis:        resolver.AccessOpen,
			ReuseLicense:       reuseLicense(loc.License),
			ExpectedMIME:       expectedMIME(choice.URL, choice.Direct),
			Direct:             choice.Direct,
			IdentityConfidence: 1,
			Authority:          resolver.AuthorityExactEcho,
			ResolvedWork:       resolved,
			Evidence: []string{
				"unpaywall location=" + choice.Source,
				"unpaywall host_type=" + safeEvidenceValue(loc.HostType),
				"unpaywall url=" + redact.URL(choice.URL),
			},
		}
		if resolver.ValidateCandidate(candidate) == nil {
			candidates = append(candidates, candidate)
		}
	}
	return candidates
}

func (r *Resolver) endpointURL(doi string) (*url.URL, error) {
	base, err := url.Parse(r.baseURL)
	if err != nil || !validHTTPURL(base.String()) {
		return nil, errors.New("invalid endpoint")
	}
	// The v2 API takes the DOI as the path tail. Preserve its slash, which is
	// part of the DOI and accepted by Unpaywall's wildcard route.
	base.Path = strings.TrimRight(base.Path, "/") + "/" + doi
	return base, nil
}

type response struct {
	DOI             string     `json:"doi"`
	DOIURL          string     `json:"doi_url"`
	IsOA            *bool      `json:"is_oa"`
	BestOALocation  *location  `json:"best_oa_location"`
	OALocations     []location `json:"oa_locations"`
	Title           string     `json:"title"`
	Year            int        `json:"year"`
	PublicationYear int        `json:"publication_year"`
	ZAuthors        []author   `json:"z_authors"`
	JournalName     string     `json:"journal_name"`
	JournalISSNL    string     `json:"journal_issn_l"`
	JournalISSNs    string     `json:"journal_issns"` // comma-separated
}

type author struct {
	Given   string `json:"given"`
	Family  string `json:"family"`
	Name    string `json:"name"` // compatibility with historical responses
	RawName string `json:"raw_author_name"`
}

type location struct {
	URLForPDF         string `json:"url_for_pdf"`
	URLForLandingPage string `json:"url_for_landing_page"`
	URL               string `json:"url"`
	HostType          string `json:"host_type"`
	Version           string `json:"version"`
	License           string `json:"license"`
}

func resolvedWork(record response) work.Work {
	resolved := work.Work{
		Title: strings.TrimSpace(record.Title),
		Year:  record.Year,
	}
	if resolved.Year < 1 {
		resolved.Year = record.PublicationYear
	}
	if resolved.Year < 1 {
		resolved.Year = 0
	}
	for _, raw := range []string{record.DOI, record.DOIURL} {
		if doi, err := work.NormalizeDOI(raw); err == nil {
			resolved.DOI = doi
			break
		}
	}
	for _, author := range record.ZAuthors {
		name := strings.TrimSpace(strings.Join([]string{author.Given, author.Family}, " "))
		if name == "" {
			name = strings.TrimSpace(author.Name)
		}
		if name == "" {
			name = strings.TrimSpace(author.RawName)
		}
		if name != "" {
			resolved.Authors = append(resolved.Authors, name)
		}
	}
	return resolved
}

func matchesDOI(record response, requested string) bool {
	for _, raw := range []string{record.DOI, record.DOIURL} {
		if raw == "" {
			continue
		}
		if doi, err := work.NormalizeDOI(raw); err != nil || doi != requested {
			return false
		}
	}
	return record.DOI != "" || record.DOIURL != ""
}

func pdfURL(loc *location) string {
	return firstValidURL(loc.URLForPDF)
}

func landingURL(loc *location) string {
	return firstValidURL(loc.URLForLandingPage, loc.URL)
}

func firstValidURL(values ...string) string {
	for _, value := range values {
		if validHTTPURL(value) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func expectedMIME(candidateURL string, direct bool) string {
	if !direct || candidateURL == "" {
		return ""
	}
	return "application/pdf"
}

func mapVersion(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "publishedversion", "published", "version of record":
		return resolver.VersionPublished
	case "acceptedversion", "accepted", "accepted manuscript":
		return resolver.VersionAccepted
	case "submittedversion", "submitted", "preprint":
		return resolver.VersionPreprint
	default:
		return resolver.VersionUnknown
	}
}

func reuseLicense(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "unknown"
	}
	return value
}

func validHTTPURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func safeEvidenceValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	return strings.ReplaceAll(strings.ReplaceAll(value, "\n", " "), "\r", " ")
}

func decodeBoundedJSON(body io.Reader, max int64, destination any) error {
	payload, err := io.ReadAll(io.LimitReader(body, max+1))
	if err != nil {
		return &resolver.TemporaryError{Err: err}
	}
	if int64(len(payload)) > max {
		return errors.New("response exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("response contains multiple JSON values")
		}
		return err
	}
	return nil
}

func temporaryStatus(source string, resp *http.Response) error {
	return &resolver.TemporaryError{
		Err:        fmt.Errorf("%s: upstream HTTP status %d", source, resp.StatusCode),
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		const maxDuration = time.Duration(1<<63 - 1)
		if seconds > int64(maxDuration/time.Second) {
			return maxDuration
		}
		return time.Duration(seconds) * time.Second
	}
	if deadline, err := http.ParseTime(value); err == nil && deadline.After(now) {
		return deadline.Sub(now)
	}
	return 0
}
