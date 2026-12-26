// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package libkey

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/resolver"
	"papio/internal/work"
)

// Every fixture is synthetic. The field names and address shapes follow Third
// Iron's published discovery-service adapters.
const (
	testToken = "synthetic-token-0123456789"
	testDOI   = "10.1000/synthetic.1"
	resolverB = "https://resolver.example.edu/openurl"
)

type fakeCredentials struct {
	source config.Source
	insts  map[string]config.Institution
}

func (f fakeCredentials) SourcePolicy(string) config.Source { return f.source }
func (f fakeCredentials) InstitutionFor(name string) (config.Institution, bool) {
	if name == "" {
		name = "default"
	}
	inst, ok := f.insts[name]
	return inst, ok
}

type fakeBudgets struct {
	err      error
	acquired []string
	deferred []time.Time
}

func (f *fakeBudgets) Acquire(_ context.Context, source string, policy config.Source, _ float64) error {
	f.acquired = append(f.acquired, source+" "+budget.IdentityFor(policy))
	return f.err
}
func (f *fakeBudgets) Defer(_ context.Context, _ string, _ config.Source, until time.Time) error {
	f.deferred = append(f.deferred, until)
	return nil
}

type fakeHTTP struct {
	status  int
	body    string
	header  http.Header
	err     error
	request []*http.Request
}

func (f *fakeHTTP) Do(r *http.Request) (*http.Response, error) {
	f.request = append(f.request, r)
	if f.err != nil {
		return nil, f.err
	}
	header := f.header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: f.status, Header: header, Body: io.NopCloser(strings.NewReader(f.body))}, nil
}

func apiInstitution() config.Institution {
	return config.Institution{OpenURLBase: resolverB, LibKeyMode: config.LibKeyModeAPI, LibKeyLibraryID: 1234}
}

type harness struct {
	router  *Router
	http    *fakeHTTP
	budgets *fakeBudgets
	now     time.Time
}

func newHarness(status int, body string) *harness {
	h := &harness{http: &fakeHTTP{status: status, body: body}, budgets: &fakeBudgets{}, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	h.router = NewRouter(Options{
		Client: h.http, Budgets: h.budgets, Now: func() time.Time { return h.now },
		Credentials: fakeCredentials{
			source: config.Source{Enabled: true, APIKey: testToken},
			insts: map[string]config.Institution{
				"default": apiInstitution(),
				"campus":  {OpenURLBase: "https://campus.example.edu/openurl", LibKeyMode: config.LibKeyModeAPI, LibKeyLibraryID: 77, LibKeyAPIKey: "campus-own-key"},
				"linked":  {OpenURLBase: resolverB, LibKeyMode: config.LibKeyModeLink, LibKeyLibraryID: 9},
				"locked":  {OpenURLBase: resolverB, LibKeyMode: config.LibKeyModeAPI, LibKeyLibraryID: 9, LibKeyCredentialRef: "env:MISSING"},
			},
		},
	})
	return h
}

func record(fields string) string {
	return fmt.Sprintf(`{"data":{"id":555,"type":"articles","doi":%q,"title":"A synthetic article"%s}}`, testDOI, fields)
}

func doiWork() work.Work { return work.Work{DOI: testDOI} }

func TestResolveDecomposesOneResponse(t *testing.T) {
	h := newHarness(200, record(`,
		"openAccess":false,
		"fullTextFile":"https://libkey.io/libraries/1234/articles/555/full-text-file?utm_source=api_1",
		"contentLocation":"https://libkey.io/libraries/1234/articles/555/content-location",
		"retractionNoticeUrl":"https://libkey.io/libraries/1234/10.1000/synthetic.1",
		"expressionOfConcernNoticeUrl":"",
		"problematicJournalArticleNoticeUrl":"https://libkey.io/libraries/1234/10.1000/synthetic.1.problematic",
		"linkResolverOpenUrl":"https://resolver.example.edu/openurl?rft_id=info:doi/10.1000/synthetic.1",
		"documentDeliveryFulfillmentUrl":"https://libkey.io/libraries/1234/10.1000/synthetic.1/document-delivery-fulfillment",
		"bestIntegratorLink":{"bestLink":"https://libkey.io/libraries/1234/10.1000/synthetic.1","linkType":"retraction"}`))
	got := h.router.Resolve(context.Background(), "", doiWork())
	res := got.Resolution
	if got.Outcome != OutcomeResolved || !got.Fresh {
		t.Fatalf("lookup = %+v", got)
	}
	if strings.Join(res.IntegrityNotices, ",") != "retraction,problematic_journal" {
		t.Errorf("notices = %v", res.IntegrityNotices)
	}
	if res.OpenCandidate != nil {
		t.Error("an entitled copy is not an open-access candidate")
	}
	if res.FullTextRoute == nil || res.LandingRoute == nil || res.ResolverRoute == nil || res.DeliveryRoute == nil || res.RejectedRoutes != 0 {
		t.Fatalf("resolution = %+v, want every route kept apart", res)
	}
	// The alert page is what bestIntegratorLink names; the browser gets the article.
	if res.BrowserURL() != "https://libkey.io/libraries/1234/articles/555/full-text-file?utm_source=api_1" {
		t.Errorf("browser route = %s", res.BrowserURL())
	}
	sent := h.http.request[0].URL
	if sent.String() != "https://public-api.thirdiron.com/public/v1/libraries/1234/articles/doi/10.1000%2Fsynthetic.1" ||
		h.http.request[0].Header.Get("Authorization") != "Bearer "+testToken {
		t.Errorf("request does not match the documented lookup path")
	}
}

func TestOpenAccessIsACandidateNotARoute(t *testing.T) {
	h := newHarness(200, record(`,"openAccess":true,"fullTextFile":"https://libkey.io/libraries/1234/articles/555/full-text-file","contentLocation":"https://libkey.io/libraries/1234/articles/555/content-location"`))
	res := h.router.Resolve(context.Background(), "", doiWork()).Resolution
	c := res.OpenCandidate
	if c == nil || !c.Direct || c.AccessBasis != resolver.AccessOpen || c.Source != config.SourceLibKey {
		t.Fatalf("candidate = %+v", c)
	}
	if c.Landing != "https://doi.org/"+testDOI {
		t.Errorf("landing = %q, want the DOI: it is stored, so it must hold no article id", c.Landing)
	}
	if res.BrowserURL() != "" {
		t.Errorf("open access also produced an institutional route %q", res.BrowserURL())
	}
	h = newHarness(200, record(`,"openAccess":true,"contentLocation":"https://libkey.io/libraries/1234/articles/555/content-location"`))
	if c := h.router.Resolve(context.Background(), "", doiWork()).Resolution.OpenCandidate; c == nil || c.Direct {
		t.Fatalf("landing-only candidate = %+v, want a non-direct candidate", c)
	}
}

func TestRoutePolicyRejects(t *testing.T) {
	for name, field := range map[string]string{
		"http":                  `"fullTextFile":"http://libkey.io/libraries/1234/articles/5/full-text-file"`,
		"other host":            `"fullTextFile":"https://libkey.io.evil.example/libraries/1234/articles/5"`,
		"suffix host":           `"contentLocation":"https://notlibkey.io/libraries/1234/articles/5"`,
		"another library":       `"contentLocation":"https://libkey.io/libraries/12345/articles/5"`,
		"userinfo":              `"contentLocation":"https://user@libkey.io/libraries/1234/articles/5"`,
		"other port":            `"contentLocation":"https://libkey.io:8443/libraries/1234/articles/5"`,
		"echoed token":          `"contentLocation":"https://libkey.io/libraries/1234/articles/5?k=` + testToken + `"`,
		"token parameter":       `"contentLocation":"https://libkey.io/libraries/1234/articles/5?access_token=x"`,
		"unknown resolver":      `"linkResolverOpenUrl":"https://other-resolver.example.org/openurl"`,
		"delivery elsewhere":    `"documentDeliveryFulfillmentUrl":"https://forms.example.org/request"`,
		"encoded article":       `"documentDeliveryFulfillmentUrl":"https://libkey.io/libraries/1234/%61rticles/5/form"`,
		"nested token":          `"fullTextFile":"https://libkey.io/libraries/1234/articles/5?redirect=%2561ccess_token%253Dx"`,
		"library escape":        `"fullTextFile":"https://libkey.io/libraries/1234/%2e%2e/12345/articles/5"`,
		"OA wrong library":      `"openAccess":true,"contentLocation":"https://libkey.io/libraries/12345/articles/5"`,
		"delivery with article": `"documentDeliveryFulfillmentUrl":"https://libkey.io/libraries/1234/articles/5/document-delivery-fulfillment"`,
	} {
		t.Run(name, func(t *testing.T) {
			res := newHarness(200, record(","+field)).router.Resolve(context.Background(), "", doiWork()).Resolution
			if res.BrowserURL() != "" || res.DeliveryRoute != nil || res.RejectedRoutes != 1 {
				t.Fatalf("resolution = %+v, want one rejected route", res)
			}
		})
	}
}

func TestLibKeyConfiguredHostsCannotSelectAnotherLibrary(t *testing.T) {
	inst := apiInstitution()
	inst.OpenURLBase = "https://libkey.io/libraries/1234/openurl"
	inst.DocumentDelivery = &config.DocumentDelivery{Kind: "libkey", BaseURL: "https://libkey.io/libraries/1234/request"}
	for _, allowed := range [][]string{nil, {"libkey.io"}} {
		inst.DocumentDelivery.AllowedHosts = allowed
		body := record(`,"documentDeliveryFulfillmentUrl":"https://libkey.io/libraries/9999/request","linkResolverOpenUrl":"https://libkey.io/libraries/9999/openurl"`)
		res, err := decode(strings.NewReader(body), 1<<20, doiWork(), inst, testToken)
		if err != nil || res.ResolverRoute != nil || res.DeliveryRoute != nil || res.RejectedRoutes != 2 {
			t.Fatalf("cross-library routes with allowed hosts %v: %+v, %v", allowed, res, err)
		}
	}
}

func TestDeliveryRouteHonorsExplicitPortAndHosts(t *testing.T) {
	inst := apiInstitution()
	inst.DocumentDelivery = &config.DocumentDelivery{Kind: "libkey", BaseURL: "https://forms.example.edu:8443/", AllowedHosts: []string{"forms.example.edu:8443"}}
	for _, form := range []string{"https://forms.example.edu/request", "https://libkey.io/libraries/1234/request"} {
		res, err := decode(strings.NewReader(record(`,"documentDeliveryFulfillmentUrl":"`+form+`"`)), 1<<20, doiWork(), inst, testToken)
		if err != nil || res.DeliveryRoute != nil || res.RejectedRoutes != 1 {
			t.Fatalf("form %s: %+v, %v", form, res, err)
		}
	}
}

func TestDeliveryRouteMayUseTheProfilesOwnHost(t *testing.T) {
	inst := apiInstitution()
	inst.DocumentDelivery = &config.DocumentDelivery{Kind: "libkey", AllowedHosts: []string{"forms.example.edu"}}
	res, err := decode(strings.NewReader(record(`,"documentDeliveryFulfillmentUrl":"https://forms.example.edu/request"`)), 1<<20, doiWork(), inst, testToken)
	if err != nil || res.DeliveryRoute == nil {
		t.Fatalf("resolution = %+v, %v", res, err)
	}
}

func TestOutcomesFallThrough(t *testing.T) {
	leak := errors.New(`Get "https://public-api.thirdiron.com/x?access_token=` + testToken + `": refused`)
	for _, test := range []struct {
		name   string
		status int
		body   string
		err    error
		want   Outcome
		calls  int // requests after a second identical lookup
	}{
		{name: "unknown work", status: 404, want: OutcomeNotFound, calls: 1},
		{name: "unauthorized", status: 401, want: OutcomeCredentialRejected, calls: 1},
		{name: "forbidden", status: 403, want: OutcomeCredentialRejected, calls: 1},
		{name: "outage", status: 503, want: OutcomeUnavailable, calls: 1},
		{name: "redirect", status: 302, want: OutcomeUnavailable, calls: 1},
		{name: "transport", err: leak, want: OutcomeUnavailable, calls: 1},
		{name: "not json", status: 200, body: "<html>", want: OutcomeInvalidResponse, calls: 1},
		{name: "no record", status: 200, body: `{"data":null}`, want: OutcomeInvalidResponse, calls: 1},
		{name: "another work", status: 200, body: `{"data":{"doi":"10.1000/other"}}`, want: OutcomeInvalidResponse, calls: 1},
		{name: "no echoed identifier", status: 200, body: `{"data":{"fullTextFile":"https://libkey.io/libraries/1234/articles/5"}}`, want: OutcomeInvalidResponse, calls: 1},
		{name: "oversized", status: 200, body: `{"data":{"doi":"10.1000/synthetic.1","title":"` + strings.Repeat("x", 1<<20) + `"}}`, want: OutcomeInvalidResponse, calls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(test.status, test.body)
			h.http.err = test.err
			got := h.router.Resolve(context.Background(), "", doiWork())
			if got.Outcome != test.want || got.Resolution.BrowserURL() != "" || got.Resolution.OpenCandidate != nil {
				t.Fatalf("lookup = %+v, want %s with no route", got, test.want)
			}
			if strings.Contains(fmt.Sprintf("%+v", got), testToken) {
				t.Fatal("the lookup result carries the token")
			}
			h.router.Resolve(context.Background(), "", doiWork())
			if len(h.http.request) != test.calls {
				t.Fatalf("requests = %d, want %d", len(h.http.request), test.calls)
			}
		})
	}
}

func TestRejectedCredentialStopsOnlyThatCredential(t *testing.T) {
	h := newHarness(401, "")
	h.router.Resolve(context.Background(), "", doiWork())
	got := h.router.Resolve(context.Background(), "", work.Work{DOI: "10.1000/second"})
	if got.Outcome != OutcomeCredentialRejected || got.Fresh || len(h.http.request) != 1 {
		t.Fatalf("second work = %+v after %d requests, want no retry loop", got, len(h.http.request))
	}
	h.http.status, h.http.body = 200, record("")
	if got := h.router.Resolve(context.Background(), "campus", doiWork()); got.Outcome != OutcomeResolved {
		t.Fatalf("another profile's own key = %+v, want it still usable", got)
	}
	if h.budgets.acquired[0] == h.budgets.acquired[1] {
		t.Fatal("two keys shared one budget identity")
	}
	if strings.Contains(strings.Join(h.budgets.acquired, " "), testToken) {
		t.Fatal("budget identity carries the key")
	}
}

func TestRateLimitDefersTheSourceBudget(t *testing.T) {
	for header, want := range map[string]time.Duration{"120": 2 * time.Minute, "": defaultRateLimitWait, "999999999999": maxRateLimitWait} {
		h := newHarness(429, "")
		h.http.header = http.Header{"Retry-After": {header}}
		if got := h.router.Resolve(context.Background(), "", doiWork()); got.Outcome != OutcomeRateLimited {
			t.Fatalf("lookup = %+v", got)
		}
		if len(h.budgets.deferred) != 1 || !h.budgets.deferred[0].Equal(h.now.Add(want)) {
			t.Fatalf("Retry-After %q deferred to %v, want %v later", header, h.budgets.deferred, want)
		}
	}
	h := newHarness(200, record(""))
	h.budgets.err = &budget.ErrDeferred{Source: config.SourceLibKey, Until: h.now.Add(time.Hour)}
	if got := h.router.Resolve(context.Background(), "", doiWork()); got.Outcome != OutcomeRateLimited || got.Fresh || len(h.http.request) != 0 {
		t.Fatalf("deferred budget = %+v with %d requests", got, len(h.http.request))
	}
}

func TestLookupIsOffWithoutConsentOrIdentifier(t *testing.T) {
	h := newHarness(200, record(""))
	for _, test := range []struct {
		profile string
		w       work.Work
		want    Outcome
	}{
		{"linked", doiWork(), OutcomeOff},
		{"unknown", doiWork(), OutcomeOff},
		{"locked", doiWork(), OutcomeNoKey},
		{"", work.Work{Title: "Only a title"}, OutcomeNoIdentifier},
		{"", work.Work{DOI: "10.1000/../other"}, OutcomeNoIdentifier},
	} {
		if got := h.router.Resolve(context.Background(), test.profile, test.w); got.Outcome != test.want {
			t.Errorf("%q %+v = %s, want %s", test.profile, test.w, got.Outcome, test.want)
		}
	}
	h.router.credentials = fakeCredentials{source: config.Source{APIKey: testToken}, insts: map[string]config.Institution{"default": apiInstitution()}}
	if got := h.router.Resolve(context.Background(), "", doiWork()); got.Outcome != OutcomeOff {
		t.Errorf("disabled source = %s", got.Outcome)
	}
	if len(h.http.request) != 0 {
		t.Fatalf("%d requests left the machine", len(h.http.request))
	}
}

func TestLibKeyDOILookupKeepsOnlyReportedPMID(t *testing.T) {
	for _, tc := range []struct{ field, want string }{
		{`,"pmid":"001234"`, "1234"},
		{"", ""},
	} {
		req := work.Work{DOI: testDOI, PMID: "1234"}
		res, err := decode(strings.NewReader(record(tc.field)), 1<<20, req, apiInstitution(), testToken)
		if err != nil || res.DOI != testDOI || res.PMID != tc.want {
			t.Fatalf("reported identifiers = %q, %q, %v; want %q, %q", res.DOI, res.PMID, err, testDOI, tc.want)
		}
	}
}

func TestPMIDLookupRequiresTheEchoedPMID(t *testing.T) {
	h := newHarness(200, `{"data":{"pmid":12345,"doi":"10.1000/Synthetic.1","contentLocation":"https://libkey.io/libraries/1234/articles/5"}}`)
	got := h.router.Resolve(context.Background(), "", work.Work{PMID: "12345"})
	if got.Outcome != OutcomeResolved || got.Resolution.DOI != testDOI || got.Resolution.LandingRoute == nil {
		t.Fatalf("lookup = %+v", got)
	}
	if !strings.HasSuffix(h.http.request[0].URL.Path, "/articles/pmid/12345") {
		t.Fatalf("path = %s", h.http.request[0].URL.Path)
	}
	if got := h.router.Resolve(context.Background(), "", work.Work{PMID: "99999"}); got.Outcome != OutcomeInvalidResponse {
		t.Fatalf("mismatched PMID = %+v", got)
	}
}

// The Quick Start Guide and API++ reference show string PMIDs, optional
// links and a bestIntegratorLink object, even when another route is usable.
func TestPublishedResponseShapes(t *testing.T) {
	h := newHarness(200, `{"data":{
		"id":573087326,"type":"articles","doi":"10.1000/Synthetic.1","pmid":"37221494",
		"title":"Synthetic example","date":"2023-05-23","inPress":false,"openAccess":true,
		"availableThroughBrowzine":true,"hasSecondOrderRetractions":false,
		"fullTextFile":"https://libkey.io/libraries/1234/articles/573087326/full-text-file?utm_source=api_2049&allow_speedbump=true",
		"contentLocation":"https://libkey.io/libraries/1234/articles/573087326/content-location?utm_source=api_2049",
		"linkResolverOpenUrl":"https://resolver.example.edu/openurl?doi=10.1000%2FSynthetic.1&sid=LibKey",
		"ILLURL":"https://forms.example.edu/request",
		"bestIntegratorLink":{"bestLink":"https://libkey.io/libraries/1234/articles/573087326/full-text-file","linkType":"fullTextFile","linkCategory":"link","recommendedLinkText":"Download PDF"}
	}}`)
	inst := apiInstitution()
	inst.DocumentDelivery = &config.DocumentDelivery{Kind: "libkey", AllowedHosts: []string{"forms.example.edu"}}
	h.router.credentials.(fakeCredentials).insts["default"] = inst
	got := h.router.Resolve(t.Context(), "", work.Work{PMID: "37221494"})
	res := got.Resolution
	if got.Outcome != OutcomeResolved || res.DOI != testDOI || res.OpenCandidate == nil ||
		!res.OpenCandidate.Direct || !strings.HasSuffix(res.OpenCandidate.URL, "&allow_speedbump=true") ||
		res.DeliveryRoute == nil || res.ResolverRoute == nil || len(res.IntegrityNotices) != 0 {
		t.Fatalf("unexpected routes: %+v", got)
	}
	h.router.Resolve(t.Context(), "", doiWork())
	got = h.router.Resolve(t.Context(), "", work.Work{DOI: testDOI, PMID: "12345"})
	if got.Outcome != OutcomeInvalidResponse {
		t.Fatalf("conflicting PMID served from DOI cache: %+v", got)
	}
}

func TestMetadataCannotEchoCredential(t *testing.T) {
	h := newHarness(200, `{"data":{"pmid":"12345","title":"`+testToken+`","doi":"10.1000/example"}}`)
	w := work.Work{PMID: "12345"}
	got := h.router.Resolve(t.Context(), "", w)
	if got.Outcome != OutcomeResolved || got.Resolution.Title != "" {
		t.Fatal("unsafe metadata reached a lookup")
	}
	h.http.body = `{"data":{"pmid":"12345","doi":"10.1000/` + testToken + `"}}`
	h.now = h.now.Add(resolutionTTL)
	if got := h.router.Resolve(t.Context(), "", w); got.Outcome != OutcomeInvalidResponse {
		t.Fatal("unsafe DOI reached a lookup")
	}
}

func TestLibraryScopeAndCredentialRotation(t *testing.T) {
	h := newHarness(403, `{"status":403,"error":"insufficient_scope"}`)
	creds := h.router.credentials.(fakeCredentials)
	other := apiInstitution()
	other.LibKeyLibraryID++
	creds.insts["other"] = other
	h.router.Resolve(t.Context(), "", doiWork())
	h.http.status, h.http.body = 200, record("")
	if got := h.router.Resolve(t.Context(), "other", doiWork()); got.Outcome != OutcomeResolved {
		t.Fatal("library refusal disabled a valid library")
	}
	creds.source.APIKey = "rotated-key"
	h.router.credentials = creds
	if _, ok := h.router.Cached("other", doiWork()); ok {
		t.Fatal("lookup reused another credential's routes")
	}
	if got := h.router.Resolve(t.Context(), "", doiWork()); got.Outcome != OutcomeResolved || !got.Fresh {
		t.Fatal("credential repair did not permit another lookup")
	}
}

func TestConcurrentLookupsShareOneRequest(t *testing.T) {
	h := newHarness(200, record(""))
	results := make(chan Lookup, 12)
	for range cap(results) {
		go func() { results <- h.router.Resolve(t.Context(), "", doiWork()) }()
	}
	fresh := 0
	for range cap(results) {
		got := <-results
		if got.Outcome != OutcomeResolved {
			t.Fatalf("concurrent result: %+v", got)
		}
		if got.Fresh {
			fresh++
		}
	}
	if len(h.http.request) != 1 || fresh != 1 {
		t.Fatalf("%d fresh results, %d requests", fresh, len(h.http.request))
	}
}

func TestAnswersExpireAndStayPerProfile(t *testing.T) {
	h := newHarness(200, record(`,"contentLocation":"https://libkey.io/libraries/1234/articles/5"`))
	h.router.Resolve(context.Background(), "", doiWork())
	if _, ok := h.router.Cached("default", doiWork()); !ok {
		t.Fatal(`"" and "default" name one profile`)
	}
	if _, ok := h.router.Cached("campus", doiWork()); ok {
		t.Fatal("one library's answer served another profile")
	}
	h.now = h.now.Add(resolutionTTL)
	if _, ok := h.router.Cached("", doiWork()); ok {
		t.Fatal("an expired answer is still served")
	}
	for i := range maxCacheEntries + 5 {
		h.router.store(fmt.Sprint(i), Lookup{}, time.Hour)
	}
	if len(h.router.entries) > maxCacheEntries {
		t.Fatalf("cache holds %d entries", len(h.router.entries))
	}
}

// The production client must never forward a lookup to a redirect target.
func TestProductionClientNeverFollowsARedirect(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		if r.Header.Get("Authorization") != "Bearer "+testToken || r.URL.RawQuery != "" {
			t.Error("expected bearer authentication and no query")
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer server.Close()
	policy := fetch.DefaultPolicy()
	policy.AllowHTTPLoopback = true
	client, err := fetch.NewSecureHTTPClientNoRedirect(policy, nil, fetch.MetadataTransport(true))
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(Options{Client: client, Budgets: &fakeBudgets{}, Credentials: fakeCredentials{
		source: config.Source{Enabled: true, APIKey: testToken, BaseURLForDev: server.URL},
		insts:  map[string]config.Institution{"default": apiInstitution()},
	}})
	if got := router.Resolve(context.Background(), "", doiWork()); got.Outcome != OutcomeUnavailable {
		t.Fatalf("redirect = %+v", got)
	}
	if len(paths) != 1 || paths[0] != "/libraries/1234/articles/doi/10.1000%2Fsynthetic.1" {
		t.Fatalf("requested paths = %v, want the lookup alone", paths)
	}
}
