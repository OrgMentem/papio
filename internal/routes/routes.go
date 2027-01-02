// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package routes contains the daemon's compiled-in provider direct-route table.
package routes

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"papio/internal/work"
)

// Candidate is one provider-direct route for a canonical work identifier.
// Identifier is a work-scheme value such as "doi:10.1234/example" or
// "pii:S1234567890123456".
type Candidate struct {
	RouteRevision string
	URL           string
	AllowedOrigin string
	PathFamily    string
	TermsPolicy   string
	Identifier    string
}

const (
	termsPolicyNone = "none"
	identifierDOI   = "doi"
	identifierPII   = "pii"
)

type routeTemplate struct {
	routeRevision string
	provider      string
	identifier    string
	origin        string
	pathFamily    string
	pathPrefix    string
	pathSuffix    string
	query         string
}

// routeTable is deliberately data, not user-editable configuration. The
// compiler below has one expansion case per identifier kind; no caller can
// interpolate arbitrary text into a URL template.
var routeTable = []routeTemplate{
	{
		routeRevision: "wiley-doi-pdfdirect/1",
		provider:      "wiley-doi-pdfdirect",
		identifier:    identifierDOI,
		origin:        "https://onlinelibrary.wiley.com",
		pathFamily:    "/doi/pdfdirect/{doi}",
		pathPrefix:    "/doi/pdfdirect/",
		query:         "download=true",
	},
	{
		routeRevision: "sage-doi-pdf/1",
		provider:      "sage-doi-pdf",
		identifier:    identifierDOI,
		origin:        "https://journals.sagepub.com",
		pathFamily:    "/doi/pdf/{doi}",
		pathPrefix:    "/doi/pdf/",
		query:         "download=true",
	},
	{
		routeRevision: "sciencedirect-pii-pdfft/1",
		provider:      "sciencedirect-pii-pdfft",
		identifier:    identifierPII,
		origin:        "https://www.sciencedirect.com",
		pathFamily:    "/science/article/pii/{pii}/pdfft",
		pathPrefix:    "/science/article/pii/",
		pathSuffix:    "/pdfft",
	},
	{
		routeRevision: "cell-pii-showpdf/1",
		provider:      "cell-pii-showpdf",
		identifier:    identifierPII,
		origin:        "https://www.cell.com",
		pathFamily:    "/action/showPdf",
		pathPrefix:    "/action/showPdf",
		query:         "pii={pii}",
	},
}

// publisherFirstTable names DOI registrant prefixes whose publisher page a
// packaged extension adapter drives from https://doi.org/<doi>, and whose
// institutional resolver route cannot reach that page reliably. For these
// prefixes the DOI is the first browser handoff and the institution's resolver
// is the fallback. It is compiled-in data, like routeTable: an entry is a claim
// about a packaged adapter, not a user preference.
//
// Measured 2026-09-23: one library's Primo sent AJP (10.1176) to the psychiatryonline
// journal homepage (identity_missing), while `papio actions retry-publisher`
// reached the correct PDF through doi.org 3/3 times. ACS (10.1021) now has the
// packaged `acs` adapter for the same DOI landing page. The same day Primo sent
// both Science (10.1126) attempts to the journal archive, /loi/science, while
// doi.org reached the article the packaged `science` adapter reads.
var publisherFirstTable = []struct {
	doiPrefix string
	adapterID string
}{
	{doiPrefix: "10.1176", adapterID: "psychiatryonline"},
	{doiPrefix: "10.1021", adapterID: "acs"},
	{doiPrefix: "10.1126", adapterID: "science"},
}

// openAthensFirstTable names the packaged adapters for DOI prefixes that
// qualify for a publisher-first offer when the institution has an OpenAthens
// domain or an EZproxy prefix. The measurements below are the redirector's; no
// EZproxy has been measured. Since 2026-12-10, delegated jobs with that route
// get the offer for every valid DOI: generic extraction and the decision model
// can drive pages without a packaged adapter. Assisted jobs keep the two
// prefix lists.
//
// On 2026-10-14, the redirector started publisher single sign-on for the
// listed prefixes, with 10.1111 sharing Wiley's host with 10.1002. Without
// single sign-on setup, as measured for 10.1007 and 10.1287, the offer lands
// on the plain publisher page and falls back to the resolver after one failed
// drive.
var openAthensFirstTable = []struct {
	doiPrefix string
	adapterID string
}{
	{doiPrefix: "10.1016", adapterID: "sciencedirect"},
	{doiPrefix: "10.1080", adapterID: "tandfonline"},
	{doiPrefix: "10.1177", adapterID: "sage"},
	{doiPrefix: "10.1037", adapterID: "psycnet"},
	{doiPrefix: "10.1002", adapterID: "wiley"},
	{doiPrefix: "10.1111", adapterID: "wiley"},
	{doiPrefix: "10.1093", adapterID: "oup"},
	{doiPrefix: "10.1017", adapterID: "cambridge"},
	{doiPrefix: "10.1038", adapterID: "nature"},
}

// The chapter rules are narrower than a publisher's journal platform. Offer
// these DOIs directly only for a registered chapter in delegated mode.
var chapterFirstTable = []struct {
	doiPrefix string
	adapterID string
}{
	{doiPrefix: "10.1007", adapterID: "springer"},
	{doiPrefix: "10.1017", adapterID: "cambridge"},
	{doiPrefix: "10.1093", adapterID: "oup"},
	{doiPrefix: "10.4324", adapterID: "taylorfrancis"},
	{doiPrefix: "10.1201", adapterID: "taylorfrancis"},
}

// GenericPublisherFirstAdapter labels a publisher-first offer with no prefix
// in either table. It is not the ID of a packaged adapter.
const GenericPublisherFirstAdapter = "generic"

// PublisherFirstAdapter reports the adapter ID for a DOI to offer before the
// institutional resolver. institutionalLogin says the DOI link goes through the
// institution's own sign-in: a valid OpenAthens domain or EZproxy prefix.
// Since 2026-12-10, with that route and delegated access, every valid DOI
// without a dot segment qualifies. Listed prefixes keep their packaged IDs;
// the rest use generic extraction and the decision model. Without redirector
// single sign-on setup (measured 2026-10-14 for 10.1007 and 10.1287), the
// offer lands on the plain publisher page and falls back to the resolver
// after one failed drive. Other jobs still use only the listed prefixes.
func PublisherFirstAdapter(w work.Work, institutionalLogin, delegated bool) (string, bool) {
	doi := w.DOI
	genericEligible := institutionalLogin && delegated
	canonical, err := work.NormalizeDOI(doi)
	if err != nil || work.HasDotSegment(canonical) {
		return "", false
	}
	// Keep the legacy prefix rules outside delegated sign-in routes. The
	// redirector or proxy builds an escaped URL path, not a direct route template.
	if !genericEligible && (!safeIdentifier(doi) || !safeIdentifier(canonical)) {
		return "", false
	}
	prefix, _, _ := strings.Cut(canonical, "/")
	if delegated && w.Book.IsChapter() {
		for _, route := range chapterFirstTable {
			if prefix == route.doiPrefix {
				return route.adapterID, true
			}
		}
	}
	for _, route := range publisherFirstTable {
		if prefix == route.doiPrefix {
			return route.adapterID, true
		}
	}
	if institutionalLogin {
		for _, route := range openAthensFirstTable {
			if prefix == route.doiPrefix {
				return route.adapterID, true
			}
		}
		if genericEligible {
			return GenericPublisherFirstAdapter, true
		}
	}
	return "", false
}

// PublisherSite names the packaged adapter whose site serves a registrant
// prefix, or "" when no table lists the prefix. Prefixes that share a site,
// such as 10.1002 and 10.1111, share the name.
func PublisherSite(prefix string) string {
	for _, route := range publisherFirstTable {
		if prefix == route.doiPrefix {
			return route.adapterID
		}
	}
	for _, route := range openAthensFirstTable {
		if prefix == route.doiPrefix {
			return route.adapterID
		}
	}
	for _, route := range chapterFirstTable {
		if prefix == route.doiPrefix {
			return route.adapterID
		}
	}
	return ""
}

// DOIRegistrantPrefix reports the registrant prefix ("10.1016") of a valid
// DOI. Route memory is scoped by it: a publisher's access for an institution
// is a property of the registrant, not of one work. A DOI that does not
// normalize has no prefix and gets no route memory.
func DOIRegistrantPrefix(doi string) (string, bool) {
	canonical, err := work.NormalizeDOI(doi)
	if err != nil {
		return "", false
	}
	prefix, _, ok := strings.Cut(canonical, "/")
	return prefix, ok && prefix != ""
}

// Validate checks every compiled-in route's declared URL envelope. It is
// intentionally exported so release tests can fail closed when a seed row is
// edited incorrectly.
func Validate() error {
	if len(routeTable) == 0 {
		return fmt.Errorf("route table is empty")
	}
	seenRevisions := make(map[string]struct{}, len(routeTable))
	for i, route := range routeTable {
		if route.routeRevision == "" || !strings.Contains(route.routeRevision, "/") {
			return fmt.Errorf("route %d has invalid revision %q", i, route.routeRevision)
		}
		if _, exists := seenRevisions[route.routeRevision]; exists {
			return fmt.Errorf("route %d duplicates revision %q", i, route.routeRevision)
		}
		seenRevisions[route.routeRevision] = struct{}{}
		revisionParts := strings.Split(route.routeRevision, "/")
		if len(revisionParts) != 2 || revisionParts[0] != route.provider {
			return fmt.Errorf("route %q has invalid provider/revision", route.routeRevision)
		}
		revision, err := strconv.Atoi(revisionParts[1])
		if err != nil || revision < 1 {
			return fmt.Errorf("route %q has invalid revision number", route.routeRevision)
		}
		if route.origin == "" || route.identifier == "" || route.pathFamily == "" {
			return fmt.Errorf("route %q has an incomplete declaration", route.routeRevision)
		}
		origin, err := url.Parse(route.origin)
		if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
			return fmt.Errorf("route %q has invalid allowed origin %q", route.routeRevision, route.origin)
		}
		placeholder := "{" + route.identifier + "}"
		pathCount := strings.Count(route.pathFamily, placeholder)
		queryCount := strings.Count(route.query, placeholder)
		if pathCount+queryCount != 1 {
			return fmt.Errorf("route %q must contain exactly one named identifier slot", route.routeRevision)
		}
		if strings.ContainsAny(strings.Replace(route.pathFamily, placeholder, "", 1)+strings.Replace(route.query, placeholder, "", 1), "{}") {
			return fmt.Errorf("route %q must contain exactly one named identifier slot", route.routeRevision)
		}
		if queryCount == 1 {
			if route.identifier != identifierPII || route.query != "pii={pii}" {
				return fmt.Errorf("route %q has an unsupported query", route.routeRevision)
			}
			if route.pathFamily != route.pathPrefix+route.pathSuffix {
				return fmt.Errorf("route %q path family does not match its compiler", route.routeRevision)
			}
		} else {
			if route.query != "" && route.query != "download=true" {
				return fmt.Errorf("route %q has an unsupported query", route.routeRevision)
			}
			if route.pathPrefix+placeholder+route.pathSuffix != route.pathFamily {
				return fmt.Errorf("route %q path family does not match its compiler", route.routeRevision)
			}
		}
		if !strings.HasPrefix(route.pathPrefix, "/") || strings.Contains(route.pathPrefix, "?") || strings.Contains(route.pathSuffix, "?") {
			return fmt.Errorf("route %q has an invalid path family", route.routeRevision)
		}

		identifier := "10.1234/route-check"
		if route.identifier == identifierPII {
			identifier = "S1234567890123456"
		}
		candidate, err := expand(route, identifier)
		if err != nil {
			return fmt.Errorf("route %q does not compile: %w", route.routeRevision, err)
		}
		if err := ValidateCandidate(candidate); err != nil {
			return fmt.Errorf("route %q violates its envelope: %w", route.routeRevision, err)
		}
	}
	return nil
}

// ProviderHintNames returns every namespace accepted by CandidatesFor's
// providerHint argument: the packaged provider family and its exact revision.
// The returned slice is a copy so callers cannot mutate route-package state.
func ProviderHintNames() []string {
	names := make([]string, 0, len(routeTable)*2)
	seen := make(map[string]struct{}, len(routeTable)*2)
	for _, route := range routeTable {
		for _, name := range []string{route.provider, route.routeRevision} {
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	return names
}

// IsProviderHint reports whether name is a packaged provider-family or exact
// route-revision hint. Configuration uses this same namespace rather than
// duplicating route-table knowledge.
func IsProviderHint(name string) bool {
	for _, route := range routeTable {
		if name == route.provider || name == route.routeRevision {
			return true
		}
	}
	return false
}

// CandidatesFor returns DOI-based direct routes. providerHint may be empty,
// a provider family (for example "sage-doi-pdf"), or a full route revision.
// ScienceDirect's PII route is intentionally absent here: callers with a PII
// must use CandidatesForIdentifiers.
func CandidatesFor(doi string, providerHint string) []Candidate {
	return candidatesFor(doi, "", providerHint)
}

// CandidatesForIdentifiers returns direct routes from a public identifier map.
// The supported keys are "doi" and "pii". PII is required for the
// ScienceDirect route; a DOI is not substituted for it. Values must be
// canonical public identifiers and are never treated as URL templates.
func CandidatesForIdentifiers(identifiers map[string]string, providerHint string) []Candidate {
	return candidatesFor(identifiers[identifierDOI], identifiers[identifierPII], providerHint)
}

func candidatesFor(doi, pii, providerHint string) []Candidate {
	canonicalDOI, doiOK := canonicalDOI(doi)
	pii, piiOK := canonicalIdentifier(pii)
	candidates := make([]Candidate, 0, len(routeTable))
	for _, route := range routeTable {
		if !matchesProvider(route, providerHint) {
			continue
		}
		var identifier string
		switch route.identifier {
		case identifierDOI:
			if !doiOK {
				continue
			}
			identifier = canonicalDOI
		case identifierPII:
			if !piiOK {
				continue
			}
			identifier = pii
		default:
			continue
		}
		candidate, err := expand(route, identifier)
		if err != nil {
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

func matchesProvider(route routeTemplate, hint string) bool {
	if hint == "" {
		return true
	}
	return hint == route.provider || hint == route.routeRevision
}

func canonicalDOI(raw string) (string, bool) {
	if !safeIdentifier(raw) {
		return "", false
	}
	doi, err := work.NormalizeDOI(raw)
	if err != nil || !safeIdentifier(doi) {
		return "", false
	}
	return doi, true
}

func canonicalIdentifier(raw string) (string, bool) {
	if !safeIdentifier(raw) {
		return "", false
	}
	return raw, raw != ""
}

func safeIdentifier(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '#' || r == '?' || r == '\\' || r == '@' {
			return false
		}
	}
	return true
}

func expand(route routeTemplate, identifier string) (Candidate, error) {
	if !safeIdentifier(identifier) {
		return Candidate{}, fmt.Errorf("identifier contains a forbidden character")
	}
	placeholder := "{" + route.identifier + "}"
	if strings.Contains(route.query, placeholder) {
		if route.identifier != identifierPII || route.query != "pii={pii}" {
			return Candidate{}, fmt.Errorf("unsupported query slot %q", route.query)
		}
		if strings.Count(route.query, placeholder) != 1 {
			return Candidate{}, fmt.Errorf("unsupported query slot %q", route.query)
		}
		escapedQuery := url.QueryEscape(identifier)
		expandedQuery := strings.Replace(route.query, placeholder, escapedQuery, 1)
		path := route.pathFamily
		u := url.URL{Scheme: "https", Host: strings.TrimPrefix(route.origin, "https://"), Path: path, RawQuery: expandedQuery}
		candidate := Candidate{
			RouteRevision: route.routeRevision,
			URL:           u.String(),
			AllowedOrigin: route.origin,
			PathFamily:    route.pathFamily,
			TermsPolicy:   termsPolicyNone,
			Identifier:    route.identifier + ":" + identifier,
		}
		if err := ValidateCandidate(candidate); err != nil {
			return Candidate{}, err
		}
		return candidate, nil
	}
	var escaped string
	switch route.identifier {
	case identifierDOI, identifierPII:
		escaped = escapePathIdentifier(identifier)
	default:
		return Candidate{}, fmt.Errorf("unsupported identifier slot %q", route.identifier)
	}
	path := route.pathPrefix + identifier + route.pathSuffix
	rawPath := route.pathPrefix + escaped + route.pathSuffix
	u := url.URL{Scheme: "https", Host: strings.TrimPrefix(route.origin, "https://"), Path: path, RawPath: rawPath, RawQuery: route.query}
	candidate := Candidate{
		RouteRevision: route.routeRevision,
		URL:           u.String(),
		AllowedOrigin: route.origin,
		PathFamily:    route.pathFamily,
		TermsPolicy:   termsPolicyNone,
		Identifier:    route.identifier + ":" + identifier,
	}
	if err := ValidateCandidate(candidate); err != nil {
		return Candidate{}, err
	}
	return candidate, nil
}

// ValidateCandidate checks a compiled candidate against its declared route
// envelope. It is the single emission-boundary validator for callers that
// carry a Candidate outside this package; in particular, it computes the
// escaped path with the same segment-preserving encoder used by the compiler.
func ValidateCandidate(candidate Candidate) error {
	var route *routeTemplate
	for i := range routeTable {
		if routeTable[i].routeRevision == candidate.RouteRevision {
			route = &routeTable[i]
			break
		}
	}
	if route == nil {
		return fmt.Errorf("unknown route revision %q", candidate.RouteRevision)
	}
	if candidate.AllowedOrigin != route.origin {
		return fmt.Errorf("allowed origin does not match packaged route %q", candidate.RouteRevision)
	}
	if candidate.PathFamily != route.pathFamily {
		return fmt.Errorf("path family does not match packaged route %q", candidate.RouteRevision)
	}
	if candidate.TermsPolicy != termsPolicyNone {
		return fmt.Errorf("terms envelope mismatch")
	}

	kind, identifier, ok := strings.Cut(candidate.Identifier, ":")
	if !ok || kind != route.identifier || identifier == "" || !safeIdentifier(identifier) {
		return fmt.Errorf("candidate identifier is invalid for route %q", candidate.RouteRevision)
	}
	placeholder := "{" + route.identifier + "}"
	pathCount := strings.Count(route.pathFamily, placeholder)
	queryCount := strings.Count(route.query, placeholder)
	if pathCount+queryCount != 1 {
		return fmt.Errorf("packaged path family is invalid for route %q", candidate.RouteRevision)
	}
	if strings.ContainsAny(strings.Replace(route.pathFamily, placeholder, "", 1)+strings.Replace(route.query, placeholder, "", 1), "{}?#\\") {
		return fmt.Errorf("packaged path family is invalid for route %q", candidate.RouteRevision)
	}
	if queryCount == 1 {
		if route.identifier != identifierPII || route.query != "pii={pii}" {
			return fmt.Errorf("packaged path family is invalid for route %q", candidate.RouteRevision)
		}
		if route.pathFamily != route.pathPrefix+route.pathSuffix {
			return fmt.Errorf("packaged path family is invalid for route %q", candidate.RouteRevision)
		}
	} else {
		if strings.Count(route.pathFamily, placeholder) != 1 || route.pathPrefix+placeholder+route.pathSuffix != route.pathFamily {
			return fmt.Errorf("packaged path family is invalid for route %q", candidate.RouteRevision)
		}
	}

	origin, err := url.Parse(route.origin)
	if err != nil || origin.Scheme != "https" || origin.Host == "" ||
		origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return fmt.Errorf("packaged origin is invalid for route %q", candidate.RouteRevision)
	}
	u, err := url.Parse(candidate.URL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "https" || u.User != nil || u.Host == "" || u.Fragment != "" {
		return fmt.Errorf("URL is outside HTTPS/origin envelope")
	}

	if queryCount == 1 {
		expectedQuery := strings.Replace(route.query, placeholder, url.QueryEscape(identifier), 1)
		if u.EscapedPath() != route.pathFamily {
			return fmt.Errorf("path %q is outside %q", u.EscapedPath(), route.pathFamily)
		}
		if u.RawQuery != expectedQuery {
			return fmt.Errorf("query is duplicated or unexpected")
		}
		expectedURL := (&url.URL{
			Scheme:   origin.Scheme,
			Host:     origin.Host,
			Path:     route.pathFamily,
			RawQuery: expectedQuery,
		}).String()
		if candidate.URL != expectedURL {
			return fmt.Errorf("URL is not the canonical encoding for route %q", candidate.RouteRevision)
		}
		return nil
	}

	escapedIdentifier := escapePathIdentifier(identifier)
	expectedPath := strings.Replace(route.pathFamily, placeholder, escapedIdentifier, 1)
	expectedRawPath := route.pathPrefix + escapedIdentifier + route.pathSuffix
	if expectedPath != expectedRawPath {
		return fmt.Errorf("packaged route path family does not match its compiler")
	}
	if u.EscapedPath() != expectedPath {
		return fmt.Errorf("path %q is outside %q", u.EscapedPath(), route.pathFamily)
	}
	if u.RawQuery != route.query {
		return fmt.Errorf("query is duplicated or unexpected")
	}
	expectedURL := (&url.URL{
		Scheme:   origin.Scheme,
		Host:     origin.Host,
		Path:     route.pathPrefix + identifier + route.pathSuffix,
		RawPath:  expectedRawPath,
		RawQuery: route.query,
	}).String()
	if candidate.URL != expectedURL {
		return fmt.Errorf("URL is not the canonical encoding for route %q", candidate.RouteRevision)
	}
	return nil
}

func escapePathIdentifier(identifier string) string {
	var b strings.Builder
	for segmentIndex, segment := range strings.Split(identifier, "/") {
		if segmentIndex > 0 {
			b.WriteByte('/')
		}
		if segment == "." || segment == ".." {
			for i := range len(segment) {
				writePercentByte(&b, segment[i])
			}
			continue
		}
		for i := range len(segment) {
			c := segment[i]
			if isRFC3986Unreserved(c) {
				b.WriteByte(c)
			} else {
				writePercentByte(&b, c)
			}
		}
	}
	return b.String()
}

func isRFC3986Unreserved(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
}

func writePercentByte(b *strings.Builder, c byte) {
	const hex = "0123456789ABCDEF"
	b.WriteByte('%')
	b.WriteByte(hex[c>>4])
	b.WriteByte(hex[c&0x0f])
}
