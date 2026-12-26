// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package libkey asks Third Iron's article lookup what one library offers for
// a work, before papio opens a browser (ADR-0016 api mode).
//
// Only the Authorization header carries the access token. No error, log line
// or result may carry it. Third Iron's article ids are unstable, so a resolution
// lives in memory only and is looked up again rather than stored.
package libkey

import (
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"

	"papio/internal/config"
	"papio/internal/resolver"
	"papio/internal/work"
)

// Integrity notice kinds LibKey reports.
const (
	NoticeRetraction         = "retraction"
	NoticeConcern            = "concern"
	NoticeProblematicJournal = "problematic_journal"
)

// BrowserRoute is an address on the library's side of the wall. It may hold a
// Third Iron article id, so it must never be persisted.
type BrowserRoute struct{ URL string }

// DeliveryRoute is the library's document-delivery request page for the work.
// It never holds a Third Iron article id.
type DeliveryRoute struct{ URL string }

// InstitutionResolution keeps apart the answers Third Iron ranks into one
// "best" link (ADR-0016 Decision 3). Nil fields were not offered, or named an
// address the route policy refuses.
type InstitutionResolution struct {
	// Only carry identifiers the matched article actually names.
	DOI              string
	PMID             string
	Title            string
	IntegrityNotices []string
	OpenCandidate    *resolver.Candidate
	FullTextRoute    *BrowserRoute
	LandingRoute     *BrowserRoute
	ResolverRoute    *BrowserRoute
	DeliveryRoute    *DeliveryRoute
	// RejectedRoutes counts offered addresses that failed the route policy.
	RejectedRoutes int
}

// BrowserURL is the route a handoff opens: the full text, then the article
// page, then the library's own link-resolver address. Empty means LibKey knows
// nothing better than the profile's OpenURL.
func (r InstitutionResolution) BrowserURL() string {
	for _, route := range []*BrowserRoute{r.FullTextRoute, r.LandingRoute, r.ResolverRoute} {
		if route != nil {
			return route.URL
		}
	}
	return ""
}

var (
	errMalformed        = errors.New("libkey: response is not an article record")
	errIdentityMismatch = errors.New("libkey: response names another work")
)

// article is the subset of the article record papio reads. bestIntegratorLink
// is left out on purpose: Third Iron ranks an alert page ahead of the article
// there, and papio decides from the separate fields instead.
type article struct {
	Type                   string     `json:"type"`
	DOI                    string     `json:"doi"`
	PMID                   flexString `json:"pmid"`
	Title                  string     `json:"title"`
	OpenAccess             bool       `json:"openAccess"`
	FullTextFile           string     `json:"fullTextFile"`
	ContentLocation        string     `json:"contentLocation"`
	RetractionNotice       string     `json:"retractionNoticeUrl"`
	ConcernNotice          string     `json:"expressionOfConcernNoticeUrl"`
	ProblematicNotice      string     `json:"problematicJournalArticleNoticeUrl"`
	LinkResolver           string     `json:"linkResolverOpenUrl"`
	DocumentDeliveryFilled string     `json:"documentDeliveryFulfillmentUrl"`
	ILLURL                 string     `json:"ILLURL"`
}

// flexString accepts a JSON string or number.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var text string
	if json.Unmarshal(data, &text) == nil {
		*f = flexString(text)
		return nil
	}
	var number json.Number
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*f = flexString(number)
	return nil
}

// decode reads one bounded article response and applies the route policy.
func decode(body io.Reader, maxBody int64, requested work.Work, inst config.Institution, token string) (InstitutionResolution, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil || int64(len(data)) > maxBody {
		return InstitutionResolution{}, errMalformed
	}
	var envelope struct {
		Data *article `json:"data"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.Data == nil {
		return InstitutionResolution{}, errMalformed
	}
	record := *envelope.Data
	if record.Type != "" && record.Type != "articles" {
		return InstitutionResolution{}, errMalformed
	}
	doi, err := echoedDOI(record, requested)
	if err != nil {
		return InstitutionResolution{}, err
	}
	policy := routePolicy{inst: inst, token: token}
	pmid, _ := work.NormalizePMID(string(record.PMID))
	if policy.carriesToken(doi) || policy.carriesToken(pmid) {
		return InstitutionResolution{}, errMalformed
	}
	res := InstitutionResolution{DOI: doi, PMID: pmid, Title: boundedTitle(record.Title)}
	if policy.carriesToken(res.Title) || policy.carriesToken(record.Title) {
		res.Title = ""
	}
	for _, notice := range []struct{ value, kind string }{
		{record.RetractionNotice, NoticeRetraction},
		{record.ConcernNotice, NoticeConcern},
		{record.ProblematicNotice, NoticeProblematicJournal},
	} {
		if strings.TrimSpace(notice.value) != "" {
			res.IntegrityNotices = append(res.IntegrityNotices, notice.kind)
		}
	}
	accept := func(raw string, allowed func(*url.URL) bool) string {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		target, ok := policy.accept(raw, allowed)
		if !ok {
			res.RejectedRoutes++
		}
		return target
	}
	if record.OpenAccess {
		// An open copy takes the same fetch and validation path as any other
		// source's, and may sit on any https host that path accepts.
		anywhere := func(*url.URL) bool { return true }
		if file := accept(record.FullTextFile, anywhere); file != "" {
			res.OpenCandidate = openCandidate(file, requested, true)
		} else if page := accept(record.ContentLocation, anywhere); page != "" {
			res.OpenCandidate = openCandidate(page, requested, false)
		}
	} else {
		if file := accept(record.FullTextFile, policy.libraryPage); file != "" {
			res.FullTextRoute = &BrowserRoute{URL: file}
		}
		if page := accept(record.ContentLocation, policy.libraryPage); page != "" {
			res.LandingRoute = &BrowserRoute{URL: page}
		}
	}
	if link := accept(record.LinkResolver, policy.resolverPage); link != "" {
		res.ResolverRoute = &BrowserRoute{URL: link}
	}
	// API++ can also name a library ILL form. Never use a mailto: request.
	for _, raw := range []string{record.DocumentDeliveryFilled, record.ILLURL} {
		if form := accept(raw, policy.deliveryPage); form != "" {
			res.DeliveryRoute = &DeliveryRoute{URL: form}
			break
		}
	}
	return res, nil
}

// echoedDOI requires the response to name the requested work. LibKey answers an
// exact identifier lookup, so a record that echoes none of the requested
// identifiers, or a different one, is not evidence about this work.
func echoedDOI(record article, requested work.Work) (string, error) {
	gotDOI, doiErr := work.NormalizeDOI(record.DOI)
	if want, err := work.NormalizeDOI(requested.DOI); err == nil {
		if doiErr != nil || !strings.EqualFold(gotDOI, want) {
			return "", errIdentityMismatch
		}
		if pmid, err := work.NormalizePMID(requested.PMID); err == nil && record.PMID != "" {
			if got, err := work.NormalizePMID(string(record.PMID)); err != nil || got != pmid {
				return "", errIdentityMismatch
			}
		}
		return want, nil
	}
	want, err := work.NormalizePMID(requested.PMID)
	if err != nil {
		return "", errIdentityMismatch
	}
	if got, err := work.NormalizePMID(string(record.PMID)); err != nil || got != want {
		return "", errIdentityMismatch
	}
	if doiErr != nil || work.HasDotSegment(gotDOI) {
		return "", nil
	}
	return gotDOI, nil
}

// openCandidate builds the ordinary open-access candidate. The landing page is
// the DOI, not the LibKey address: the landing is what a browser handoff keeps.
func openCandidate(target string, requested work.Work, direct bool) *resolver.Candidate {
	landing := ""
	if doi, err := work.NormalizeDOI(requested.DOI); err == nil && !work.HasDotSegment(doi) {
		landing = (&url.URL{Scheme: "https", Host: "doi.org", Path: "/" + doi}).String()
	} else if pmid, err := work.NormalizePMID(requested.PMID); err == nil {
		landing = "https://pubmed.ncbi.nlm.nih.gov/" + pmid + "/"
	}
	candidate := resolver.Candidate{
		Source: config.SourceLibKey, URL: target, Landing: landing,
		// LibKey does not say which version the open copy is.
		Version:      resolver.VersionUnknown,
		AccessBasis:  resolver.AccessOpen,
		ReuseLicense: "unknown", ExpectedMIME: "application/pdf",
		Direct:             direct,
		IdentityConfidence: 1,
		Evidence:           []string{"libkey lookup=exact_identifier", "libkey open_access=true"},
	}
	if !direct {
		candidate.ExpectedMIME = "text/html"
	}
	if resolver.ValidateCandidate(candidate) != nil {
		return nil
	}
	return &candidate
}

func boundedTitle(title string) string {
	runes := []rune(strings.Join(strings.Fields(title), " "))
	if len(runes) > 500 {
		runes = runes[:500]
	}
	return string(runes)
}

// routePolicy decides which addresses from a response papio may open.
type routePolicy struct {
	inst  config.Institution
	token string
}

const maxRouteBytes = 4000

func (p routePolicy) accept(raw string, allowed func(*url.URL) bool) (string, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxRouteBytes || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", false
	}
	// The host rules name hosts, so an unexpected port is another service.
	if port := u.Port(); port != "" && port != "443" {
		return "", false
	}
	// A configured host or allowlist cannot extend the library's scope.
	if IsHost(u.Hostname()) && !p.libraryPage(u) {
		return "", false
	}
	if work.HasDotSegment(u.Path) || strings.Contains(u.Path, `\`) || p.carriesToken(raw) || !allowed(u) {
		return "", false
	}
	return u.String(), true
}

func (p routePolicy) carriesToken(raw string) bool {
	// Check nested redirect targets as well as plain URLs and metadata.
	for depth := 0; ; depth++ {
		if (p.token != "" && strings.Contains(raw, p.token)) || strings.Contains(strings.ToLower(raw), "access_token=") {
			return true
		}
		if !strings.Contains(raw, "%") {
			return false
		}
		if depth == 4 {
			return true
		}
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			return false
		}
		raw = decoded
	}
}

// IsHost reports whether host is one of Third Iron's reader-facing hosts.
func IsHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	for _, base := range []string{"libkey.io", "browzine.com"} {
		if host == base || strings.HasSuffix(host, "."+base) {
			return true
		}
	}
	return false
}

// libraryPage accepts a LibKey or BrowZine page of the configured library.
// Another library's number is another institution's entitlement.
func (p routePolicy) libraryPage(u *url.URL) bool {
	return IsHost(u.Hostname()) &&
		strings.HasPrefix(u.EscapedPath(), "/libraries/"+strconv.FormatInt(p.inst.LibKeyLibraryID, 10)+"/")
}

func (p routePolicy) resolverPage(u *url.URL) bool {
	return p.libraryPage(u) || sameHost(u, p.inst.OpenURLBase)
}

// deliveryPage also refuses an address with an article id, because a delivery
// address is kept in the human action.
func (p routePolicy) deliveryPage(u *url.URL) bool {
	if strings.Contains(strings.ToLower(u.Path), "/articles/") {
		return false
	}
	dd := p.inst.DocumentDelivery
	if dd != nil && len(dd.AllowedHosts) != 0 {
		return dd.AllowsForm(u.String())
	}
	return p.libraryPage(u) || dd != nil && sameHost(u, dd.BaseURL)
}

func sameHost(u *url.URL, base string) bool {
	parsed, err := url.Parse(strings.TrimSpace(base))
	return err == nil && parsed.Scheme == "https" && (parsed.Port() == "" || parsed.Port() == "443") &&
		strings.EqualFold(parsed.Hostname(), u.Hostname())
}
