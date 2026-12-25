// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package discovery

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"papio/internal/work"
)

const (
	// openAlexSeedChunk bounds the work IDs OR-joined into one cites filter,
	// and the DOIs OR-joined into one seed lookup. It stays under OpenAlex's
	// limit on alternatives in one filter and keeps the request URL short.
	openAlexSeedChunk = 50
	// MaxCitesWorks bounds the seeds of one collection citation search, and so
	// the requests of its first page: one for each chunk of openAlexSeedChunk.
	MaxCitesWorks = 500
	// followSort lists the newest papers first. A followed author, venue or
	// collection has no relevance order, and a scheduled scan looks for new
	// papers on the first page.
	followSort = "publication_date:desc"
)

var (
	orcidRE            = regexp.MustCompile(`^\d{4}-\d{4}-\d{4}-\d{3}[\dX]$`)
	issnRE             = regexp.MustCompile(`^\d{4}-?\d{3}[\dX]$`)
	openAlexAuthorIDRE = regexp.MustCompile(`^A\d{1,19}$`)
	openAlexSourceIDRE = regexp.MustCompile(`^S\d{1,19}$`)
)

// AuthorRef identifies one author of a discovered work, so the hit can seed an
// author watch. A display name alone cannot: names are not unique.
type AuthorRef struct {
	Name       string `json:"name"`
	OpenAlexID string `json:"openalex_id,omitempty"`
	ORCID      string `json:"orcid,omitempty"`
}

// VenueRef identifies the journal or repository of a discovered work, so the
// hit can seed a venue watch.
type VenueRef struct {
	Name       string `json:"name"`
	OpenAlexID string `json:"openalex_id,omitempty"`
	ISSN       string `json:"issn,omitempty"`
}

// authorRef keeps only identifiers that a watch would accept.
func authorRef(name string, authorship authorship) AuthorRef {
	ref := AuthorRef{Name: name}
	if id, err := NormalizeAuthorID(authorship.Author.ID); err == nil {
		ref.OpenAlexID = id
	}
	if id, err := NormalizeAuthorID(authorship.Author.ORCID); err == nil {
		ref.ORCID = id
	}
	return ref
}

func venueRef(name string, venue source) *VenueRef {
	ref := VenueRef{Name: name}
	if id, err := NormalizeVenueID(venue.ID); err == nil {
		ref.OpenAlexID = id
	}
	if id, err := NormalizeVenueID(venue.ISSNL); err == nil {
		ref.ISSN = id
	}
	if ref.OpenAlexID == "" && ref.ISSN == "" {
		return nil
	}
	return &ref
}

// WithoutFollowIDs returns works without the author and venue identifiers. The
// result shapes of discovery.search and discovery.search_unowned_v1 predate
// them, and an older CLI rejects a response with a field it does not know.
func WithoutFollowIDs(works []DiscoveredWork) []DiscoveredWork {
	if works == nil {
		return nil
	}
	stripped := slices.Clone(works)
	for i := range stripped {
		stripped[i].AuthorIDs, stripped[i].Venue = nil, nil
	}
	return stripped
}

// HasFollowTarget reports whether the parameters follow an author, a venue or
// a set of cited works. Only OpenAlex answers these.
func (params SearchParams) HasFollowTarget() bool {
	return strings.TrimSpace(params.AuthorID) != "" || strings.TrimSpace(params.SourceISSN) != "" || len(params.CitesWorks) > 0
}

// NormalizeAuthorID returns the canonical form of an ORCID iD
// (0000-0002-1825-0097) or an OpenAlex author ID (A5023888391). It accepts
// either as a URL.
func NormalizeAuthorID(value string) (string, error) {
	trimmed := strings.ToUpper(trimIDURL(value, "orcid.org/", "openalex.org/authors/", "openalex.org/"))
	if openAlexAuthorIDRE.MatchString(trimmed) {
		return trimmed, nil
	}
	if !orcidRE.MatchString(trimmed) {
		return "", fmt.Errorf("author %q is not an ORCID iD (0000-0002-1825-0097) or an OpenAlex author ID (A5023888391)", strings.TrimSpace(value))
	}
	if !validORCIDCheckDigit(trimmed) {
		return "", fmt.Errorf("ORCID iD %q has a wrong check digit", trimmed)
	}
	return trimmed, nil
}

// NormalizeVenueID returns the canonical form of an ISSN (2167-8359) or an
// OpenAlex source ID (S1983995261). It accepts the latter as a URL.
func NormalizeVenueID(value string) (string, error) {
	trimmed := strings.ToUpper(trimIDURL(value, "openalex.org/sources/", "openalex.org/"))
	if openAlexSourceIDRE.MatchString(trimmed) {
		return trimmed, nil
	}
	if !issnRE.MatchString(trimmed) {
		return "", fmt.Errorf("venue %q is not an ISSN (2167-8359) or an OpenAlex source ID (S1983995261)", strings.TrimSpace(value))
	}
	digits := strings.ReplaceAll(trimmed, "-", "")
	if !validISSNCheckDigit(digits) {
		return "", fmt.Errorf("ISSN %q has a wrong check digit", trimmed)
	}
	return digits[:4] + "-" + digits[4:], nil
}

// trimIDURL removes an http(s) scheme followed by one of the prefixes.
func trimIDURL(value string, prefixes ...string) string {
	value = strings.TrimSpace(value)
	lower := strings.ToLower(value)
	for _, scheme := range []string{"https://", "http://"} {
		for _, prefix := range prefixes {
			if strings.HasPrefix(lower, scheme+prefix) {
				return value[len(scheme)+len(prefix):]
			}
		}
	}
	return value
}

// validORCIDCheckDigit applies ISO 7064 MOD 11-2 to a hyphenated ORCID iD.
func validORCIDCheckDigit(orcid string) bool {
	digits := strings.ReplaceAll(orcid, "-", "")
	total := 0
	for _, digit := range digits[:15] {
		total = (total + int(digit-'0')) * 2
	}
	return checkCharacter((12-total%11)%11) == digits[15]
}

// validISSNCheckDigit checks the weighted modulus 11 of eight ISSN characters.
func validISSNCheckDigit(digits string) bool {
	total := 0
	for i, digit := range digits[:7] {
		total += int(digit-'0') * (8 - i)
	}
	return checkCharacter((11-total%11)%11) == digits[7]
}

func checkCharacter(value int) byte {
	if value == 10 {
		return 'X'
	}
	return byte('0' + value)
}

// followFilters renders the author and venue targets as OpenAlex filters.
func followFilters(params SearchParams) ([]string, error) {
	var filters []string
	if strings.TrimSpace(params.AuthorID) != "" {
		id, err := NormalizeAuthorID(params.AuthorID)
		if err != nil {
			return nil, fmt.Errorf("discovery: %w", err)
		}
		if id[0] == 'A' {
			filters = append(filters, "authorships.author.id:"+id)
		} else {
			filters = append(filters, "author.orcid:https://orcid.org/"+id)
		}
	}
	if strings.TrimSpace(params.SourceISSN) != "" {
		id, err := NormalizeVenueID(params.SourceISSN)
		if err != nil {
			return nil, fmt.Errorf("discovery: %w", err)
		}
		if id[0] == 'S' {
			filters = append(filters, "primary_location.source.id:"+id)
		} else {
			filters = append(filters, "primary_location.source.issn:"+id)
		}
	}
	return filters, nil
}

// citesChunks checks the seed work IDs and splits them into OR filters.
func citesChunks(ids []string) ([]string, error) {
	if len(ids) > MaxCitesWorks {
		return nil, fmt.Errorf("discovery: %d cited works exceed the limit of %d", len(ids), MaxCitesWorks)
	}
	filters := make([]string, 0, (len(ids)+openAlexSeedChunk-1)/openAlexSeedChunk)
	for chunk := range slices.Chunk(ids, openAlexSeedChunk) {
		for _, id := range chunk {
			if !validOpenAlexWorkID(id) {
				return nil, fmt.Errorf("discovery: %q is not an OpenAlex work ID", id)
			}
		}
		filters = append(filters, "cites:"+strings.Join(chunk, "|"))
	}
	return filters, nil
}

// citingPage is SearchPage for a set of cited works. The first page asks once
// for each chunk of seeds, because a new citation can appear in any of them,
// and merges the answers newest first. Later pages walk the chunks that had
// more results, using the cursor returned by each individual chunk.
func (c *Client) citingPage(ctx context.Context, params SearchParams, query, rawToken string) (Page, error) {
	if params.HasCitationSnowball() {
		return Page{}, errors.New("discovery: a set of cited works cannot be combined with a citation snowball DOI")
	}
	chunks, err := citesChunks(params.CitesWorks)
	if err != nil {
		return Page{}, err
	}
	if rawToken != "" {
		token, err := decodePageToken(rawToken, c.Name(), params)
		if err != nil {
			return Page{}, err
		}
		if err := validateCitingToken(token, len(chunks)); err != nil {
			return Page{}, err
		}
		position := &token.Pending[0]
		works, next, err := c.fetchCursorPage(ctx, params, query, []string{chunks[position.Chunk]}, position.Cursor)
		if err != nil {
			return Page{}, err
		}
		page := Page{Works: works, State: PageExhausted}
		if next == "" || len(works) < pageSize(params) {
			token.Pending = token.Pending[1:]
		} else {
			position.Cursor = next
		}
		if len(token.Pending) > 0 {
			page.State, page.Next = PageMore, encodePageToken(token)
		}
		return page, nil
	}
	answers := make([][]DiscoveredWork, 0, len(chunks))
	var pending []citingPosition
	for i, chunk := range chunks {
		works, next, err := c.fetchCursorPage(ctx, params, query, []string{chunk}, "*")
		if err != nil {
			return Page{}, err
		}
		answers = append(answers, works)
		// OpenAlex can send a cursor with the last page. A short page is the
		// end, so do not spend a request of the deeper scan to learn that.
		if next != "" && len(works) == pageSize(params) {
			pending = append(pending, citingPosition{Chunk: i, Cursor: next})
		}
	}
	// One paper can cite works in several chunks.
	page := Page{Works: mergeWorks(answers), State: PageExhausted}
	sort.SliceStable(page.Works, func(i, j int) bool {
		a, b := page.Works[i], page.Works[j]
		if a.Work.Year != b.Work.Year {
			return a.Work.Year > b.Work.Year
		}
		return a.publicationDate > b.publicationDate
	})
	if len(pending) > 0 {
		page.State, page.Next = PageMore, encodePageToken(pageToken{Backend: c.Name(), Fingerprint: searchFingerprint(params), Pending: pending})
	}
	return page, nil
}

func validateCitingToken(token pageToken, chunks int) error {
	if token.Offset != 0 || token.Seeds != nil || token.Cursor != "" || len(token.Pending) == 0 {
		return fmt.Errorf("%w: openalex token needs a cursor and pending seed chunks", ErrInvalidPageToken)
	}
	previous := -1
	for _, position := range token.Pending {
		chunk := position.Chunk
		if position.Cursor == "" || position.Cursor == "*" || len(position.Cursor) > maxOpenAlexCursorBytes || chunk <= previous || chunk >= chunks {
			return fmt.Errorf("%w: openalex token names an unknown seed chunk", ErrInvalidPageToken)
		}
		previous = chunk
	}
	return nil
}

// ResolveWorkIDs maps DOIs to OpenAlex work IDs, openAlexSeedChunk to a
// request. A DOI that OpenAlex does not know, or that its filter syntax cannot
// carry, is absent from the result.
func (c *Client) ResolveWorkIDs(ctx context.Context, dois []string) (map[string]string, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("discovery: HTTP client is not configured")
	}
	if c.email == "" {
		return nil, errors.New("discovery: contact email is required for the OpenAlex polite pool")
	}
	wanted := make([]string, 0, len(dois))
	seen := make(map[string]bool, len(dois))
	for _, raw := range dois {
		doi, err := work.NormalizeDOI(raw)
		// A comma ends an OpenAlex filter and a pipe separates its values.
		if err != nil || seen[doi] || strings.ContainsAny(doi, ",|") {
			continue
		}
		seen[doi] = true
		wanted = append(wanted, doi)
	}
	resolved := make(map[string]string, len(wanted))
	for chunk := range slices.Chunk(wanted, openAlexSeedChunk) {
		endpoint, err := c.openAlexBaseURL()
		if err != nil {
			return nil, err
		}
		values := endpoint.Query()
		values.Set("filter", "doi:"+strings.Join(chunk, "|"))
		values.Set("select", "id,doi")
		values.Set("per-page", strconv.Itoa(openAlexSeedChunk))
		values.Set("mailto", c.email)
		c.authenticate(values)
		endpoint.RawQuery = values.Encode()
		payload, err := c.fetchWorksBounded(ctx, endpoint)
		if err != nil {
			return resolved, err
		}
		for _, record := range payload.Results {
			doi, err := work.NormalizeDOI(record.DOI)
			id := openAlexWorkID(record.ID)
			if err == nil && seen[doi] && validOpenAlexWorkID(id) && resolved[doi] == "" {
				resolved[doi] = id
			}
		}
	}
	return resolved, nil
}

// fetchWorksBounded gives one request its own timeout, for a call that makes
// several of them.
func (c *Client) fetchWorksBounded(ctx context.Context, endpoint *url.URL) (searchResponse, error) {
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.fetchWorks(requestCtx, endpoint)
}

// HasSource reports whether a backend of this name is configured.
func (m *Multi) HasSource(name string) bool {
	return m.source(name) != nil
}

func (m *Multi) source(name string) Source {
	if m == nil {
		return nil
	}
	for _, source := range m.sources {
		if source != nil && source.Name() == name {
			return source
		}
	}
	return nil
}

// ResolveWorkIDs resolves DOIs through the OpenAlex backend and, like a
// search, records whether that backend answered.
func (m *Multi) ResolveWorkIDs(ctx context.Context, dois []string) (map[string]string, error) {
	resolver, ok := m.source(SourceOpenAlex).(interface {
		ResolveWorkIDs(context.Context, []string) (map[string]string, error)
	})
	if !ok {
		return nil, errors.New("discovery: the openalex discovery source is not configured")
	}
	resolved, err := resolver.ResolveWorkIDs(ctx, dois)
	if err != nil {
		if ctx.Err() == nil {
			m.recordFailure(SourceOpenAlex, err)
		}
		return resolved, err
	}
	m.clearFailure(SourceOpenAlex)
	return resolved, nil
}
