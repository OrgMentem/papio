// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin

package lab

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
)

// The two groups of the trial asked for the same work and got the same bytes.
func sharedPaper(name string) *fixture {
	doi := doiPrefix + "shared00"
	return &fixture{name: name, doi: doi, pdf: paper(doi, 48), hits: map[string]int{}}
}

// articlePage names the work but offers no control that leads to a PDF.
func articlePage(doi, extra string) page {
	return page{body: fmt.Sprintf(`<!doctype html><title>%s</title><meta name="citation_doi" content="%s"><h1>%s</h1><p>The reader for this article is not available on this page.</p>%s`, title, doi, title, extra)}
}

// refusingLibrary answers with the zero-holdings marker the worker reads. The
// worker looks for it only on a resolver page whose path names an OpenURL.
func (f *fixture) refusingLibrary() {
	f.pages["resolver.test/resolve"] = page{location: "https://resolver.test/openurl?rft_id=info:doi/" + f.doi}
	f.pages["resolver.test/openurl"] = page{body: `<!doctype html><title>Library</title><h1>Full text options</h1><ul><li>No full text available</li></ul>`}
}

const proxyPrefix = "https://proxy.test/login?url="

// returnedPaper signs in at the institution's proxy and comes back to a
// publisher page without a PDF. The library then has no copy either.
func returnedPaper() *fixture {
	f := newFixture("returned", 0)
	f.handoff = publisherHandoff
	f.signIn, f.direct, f.hold = 10*time.Second, true, 5*time.Second
	f.land = "https://publisher-test.proxy.test/article?doi=" + f.doi
	f.pages = map[string]page{
		"proxy.test/login":                  {location: "https://idp.test/login?doi=" + f.doi},
		"publisher-test.proxy.test/article": articlePage(f.doi, ""),
	}
	f.refusingLibrary()
	f.want = map[string]int{
		"GET proxy.test/login 302":                  1,
		"GET idp.test/login 200":                    1,
		"GET resolver.test/session 302":             1,
		"GET publisher-test.proxy.test/article 200": 1,
		"GET resolver.test/resolve 302":             1,
		"GET resolver.test/openurl 200":             1,
	}
	return f
}

// spentPaper starts on an open page that never stops changing.
func spentPaper() *fixture {
	f := newFixture("spent", 0)
	f.handoff, f.hold = listedHandoff, 5*time.Second
	f.pages = map[string]page{"publisher.test/article": articlePage(f.doi,
		`<p id="clock"></p><script>let n = 0; setInterval(() => { clock.textContent = "Preparing the reader, step " + ++n }, 250)</script>`)}
	f.refusingLibrary()
	f.want = map[string]int{
		"GET publisher.test/article 200": 1,
		"GET resolver.test/resolve 302":  1,
		"GET resolver.test/openurl 200":  1,
	}
	return f
}

// credentialPaper leaves a blocked open page for the library, whose sign-in
// nobody finishes.
func credentialPaper() *fixture {
	f := newFixture("credential", 0)
	f.handoff, f.auth = openHandoff, true
	f.pages = map[string]page{"publisher.test/article": articlePage(f.doi, "")}
	f.want = map[string]int{
		"GET publisher.test/article 200": 1,
		"GET resolver.test/resolve 302":  1,
		"GET idp.test/login 200":         1,
	}
	return f
}

const faultPath = "/ShibAuth/deliverInstCredentials"

// faultyPaper signs in without a prompt. The identity provider then returns
// the browser to the publisher's sign-in host, whose server fails that many
// times before it opens the article. Its error page offers nothing to do and
// is not on an identity provider's address.
func faultyPaper(host string, faults int) *fixture {
	f := newFixture("fault", 0)
	f.auth = true
	f.pages = map[string]page{
		"resolver.test/resolve": {location: "https://idp.test/login?doi=" + f.doi},
		"idp.test/login": {body: fmt.Sprintf(`<!doctype html><title>Signing you in</title><meta http-equiv="refresh" content="3;url=https://%s%s?doi=%s"><p>You are being redirected.</p>`,
			host, faultPath, f.doi)},
		host + faultPath: {location: f.landing(), faults: faults,
			body: `<!doctype html><title>shibsp::ConfigurationException</title><p>The system encountered an error.</p>`},
	}
	f.want = map[string]int{
		"GET resolver.test/resolve 302":    2,
		"GET idp.test/login 200":           2,
		"GET " + host + faultPath + " 500": min(faults, 2),
	}
	return f
}

// providerFault fails once. The second visit to the same route succeeds.
func providerFault() *fixture {
	f := faultyPaper("publisher.test", 1)
	f.want["GET publisher.test"+faultPath+" 302"] = 1
	f.want["GET publisher.test/article 200"] = 1
	f.want["GET publisher.test/paper.pdf 200"] = 1
	return f
}

// stuckFault never recovers, on a host papio may not read: only the tab's
// title tells the failure. The library itself is signed in, so papio offers
// the next paper with its route and only the first sign-in holds it back.
func stuckFault() *fixture {
	f := faultyPaper("ungranted.test", math.MaxInt)
	f.session = true
	return f
}

// gatewayHost is the real name of the OpenAthens sign-in gateway, because the
// extension proves that gateway's error page by its address and title. The lab
// serves it; no request leaves the machine.
const gatewayHost = "login.openathens.net"

// stuckGateway never reaches a sign-in: the gateway answers each route with
// its error page, which also reads as a redirect loop.
func stuckGateway() *fixture {
	f := newFixture("fault", 0)
	f.auth, f.session = true, true
	f.pages = map[string]page{
		"resolver.test/resolve": {location: "https://" + gatewayHost + "/saml/2/sso?doi=" + f.doi},
		gatewayHost + "/saml/2/sso": {
			body: `<!doctype html><title>Error | OpenAthens</title><h1>Too many redirects</h1><p>GA-AP-4021-06</p>`},
	}
	f.want = map[string]int{
		"GET resolver.test/resolve 302":          2,
		"GET " + gatewayHost + "/saml/2/sso 200": 2,
	}
	return f
}

// queuedPaper needs the same library session as the paper ahead of it.
func queuedPaper() *fixture {
	f := newFixture("direct", 1)
	f.auth = true
	f.want = map[string]int{
		"GET resolver.test/resolve 302":    1,
		"GET publisher.test/article 200":   1,
		"GET publisher.test/paper.pdf 200": 1,
	}
	return f
}

const requestedDOI = doiPrefix + "slash00"

var printedDOI = strings.Replace(requestedDOI, "/", "//", 1)

// The request has one slash after the registrant. The PDF prints two,
// which can name the same work or another one.
func slashPaper() *fixture {
	f := newFixture("direct", 0)
	f.doi = requestedDOI
	f.pdf = paper(printedDOI, 48)
	return f
}

const siblingDOI = doiPrefix + "sibling00"

// chapterPaper starts on a chapter page that has no citation_doi. Its
// publication_doi is exact, and declared says whether the page also offers the
// full text to everyone. The PDF route works in both cases, so a request that
// the page does not support shows up as traffic and as a finished paper.
// A reader and another chapter's file sit beside the right link; a request for
// either is unexpected traffic.
func chapterPaper(name string, declared bool) *fixture {
	f := newFixture(name, 0)
	f.handoff = openHandoff
	f.land = publisher + "/doi/" + f.doi + "?doi=" + f.doi
	readable := ""
	if declared {
		readable = `<meta name="citation_fulltext_world_readable" content="">`
	}
	link := func(route, doi, label string) string {
		return fmt.Sprintf(`<a href="/doi/%s/%s?doi=%s">%s</a>`, route, doi, f.doi, label)
	}
	f.pages = map[string]page{
		"publisher.test/doi/" + f.doi: {body: fmt.Sprintf(`<!doctype html><title>%s</title><meta name="dc.Identifier" scheme="doi" content="%s"><meta name="publication_doi" content="%s">%s<main><article><h1>%s</h1>`,
			title, f.doi, f.doi, readable, title) +
			link("reader", f.doi, "PDF/EPUB") + link("pdf", f.doi, "Download PDF") + link("pdf", f.doi, "PDF download") +
			link("pdf", siblingDOI, "Next chapter PDF") + `</article></main>`},
		"publisher.test/doi/pdf/" + f.doi: {file: true},
	}
	f.want = map[string]int{"GET publisher.test/doi/" + f.doi + " 200": 1}
	return f
}

// openChapter leads to the requested chapter.
func openChapter() *fixture {
	f := chapterPaper("chapter", true)
	f.want["GET publisher.test/doi/pdf/"+f.doi+" 200"] = 1
	return f
}

// swappedChapter has the same page and route, but the publisher sends the
// next chapter's file. Only the bytes can show that.
func swappedChapter() *fixture {
	f := chapterPaper("swapped", true)
	f.pdf = paper(siblingDOI, 48)
	f.want["GET publisher.test/doi/pdf/"+f.doi+" 200"] = 1
	return f
}

// closedChapter does not say that everyone can read it, and the library has
// no copy.
func closedChapter() *fixture {
	f := chapterPaper("closed", false)
	f.refusingLibrary()
	f.want["GET resolver.test/resolve 302"] = 1
	f.want["GET resolver.test/openurl 200"] = 1
	return f
}

// Both bundles put a fully cited article on page two. Only the first
// page should decide whether the validator can use that article.
func (f *fixture) bundleArticle(front string) {
	f.authors = []string{"Maya Lawson"}
	f.year = 2025
	heading := fmt.Sprintf("%s\n%s\nJournal of Coastal Hydrology, Vol. 12, %d\nDOI: %s",
		title, strings.Join(f.authors, ", "), f.year, f.doi)
	f.pdf = paperWithFront(heading, 48, front)
}

// The publisher adds the download only after load. No initial anchor or
// metadata gives the browser a second way to discover the file.
func delayedCover() *fixture {
	f := newFixture("cover", 0)
	f.handoff = openHandoff
	f.bundleArticle("Repository cover sheet\nCoastal Research Archive\nDeposited 12 March 2026\nThe published article follows on the next page.")
	f.pages = map[string]page{
		"publisher.test/article": {body: fmt.Sprintf(`<!doctype html><title>%s</title>
			<meta name="citation_doi" content="%s"><meta name="citation_title" content="%s">
			<meta name="citation_author" content="%s"><meta name="citation_publication_date" content="%d">
			<h1>%s</h1><script>
			window.addEventListener("load", () => setTimeout(() => {
				const link = document.createElement("a");
				link.href = "/paper.pdf?doi=%s";
				link.textContent = "Download PDF";
				document.body.append(link);
				const meta = document.createElement("meta");
				meta.name = "citation_pdf_url";
				meta.content = link.href;
				document.head.append(meta);
			}, 750));
			</script>`, title, f.doi, title, f.authors[0], f.year, title, f.doi)},
	}
	f.want = map[string]int{"GET publisher.test/article 200": 1, "GET publisher.test/paper.pdf 200": 1}
	return f
}

// waitingPaper keeps its tab open on a sign-in page that nobody completes.
func waitingPaper() *fixture {
	f := newFixture("signin", 0)
	f.auth, f.session = true, true
	f.pages = map[string]page{"resolver.test/resolve": {location: "https://idp.test/login?doi=" + f.doi}}
	return f
}

// signedLanding has no page at all: the open link redirects to a signed PDF.
// papio turns that response into a download, and Chrome then closes the tab,
// because the tab never showed a page and is not the last one in its window.
func signedLanding() *fixture {
	f := newFixture("signed", 0)
	f.handoff, f.late = openHandoff, true // the waiting tab must be there first
	f.land = publisher + "/article-pdf?doi=" + f.doi
	f.pages = map[string]page{
		"publisher.test/article-pdf": {location: publisher + "/signed.pdf?token=synthetic&doi=" + f.doi},
		"publisher.test/signed.pdf":  {file: true, trickle: 3 * time.Second},
	}
	f.want = map[string]int{"GET publisher.test/article-pdf 302": 1, "GET publisher.test/signed.pdf 200": 1}
	return f
}

// Unlike a repository cover, a commentary citing the requested title is
// itself a different publication. Even the complete article on page two
// must not override the first publication's DOI.
func commentaryBundle() *fixture {
	f := chapterPaper("commentary", true)
	f.bundleArticle("Regional patterns in mountain snowfall\nDOI: " + siblingDOI +
		"\nDiscussion of the following study:\n" + title)
	f.want["GET publisher.test/doi/pdf/"+f.doi+" 200"] = 1
	return f
}

// listing is an open-access index on loopback. It names the same landing page
// every time it is asked, as a real one does after that page failed.
func listing(t *testing.T, f *fixture) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/"+f.doi {
			t.Errorf("unexpected listing request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		location := map[string]any{"url_for_landing_page": f.landing(), "host_type": "publisher", "version": "publishedVersion"}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"doi": f.doi, "title": title, "is_oa": true,
			"best_oa_location": location, "oa_locations": []any{location, location},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// trialConfig turns off every source, because a refused paper goes back to
// discovery. index, when set, is the one source left: a loopback listing. The
// daemon may then reach that one port. It never gets a name lookup, so the
// DOI registry check that precedes a refusal cannot leave this machine.
func trialConfig(t *testing.T, browser, drive, index string) labConfig {
	t.Helper()
	lc := labConfig{policy: policy + `(deny network-outbound (literal "/private/var/run/mDNSResponder"))`}
	var b strings.Builder
	b.WriteString(browser + "[drive]\nenabled = true\n" + drive + "[zotio]\nexecutable = ''\n")
	for _, name := range config.SourceNames() {
		if index == "" || name != config.SourceUnpaywall {
			fmt.Fprintf(&b, "[sources.%s]\nenabled = false\n", name)
			continue
		}
		u, err := url.Parse(index)
		must(t, err)
		fmt.Fprintf(&b, "[sources.%s]\nenabled = true\nbase_url_for_dev = '%s/v2'\n[fetch]\nallow_http_loopback = true\n", name, index)
		lc.root = "email = 'lab@publisher.test'\n"
		lc.policy += fmt.Sprintf(`(allow network-outbound (remote ip "localhost:%s"))`, u.Port())
	}
	lc.browser = b.String()
	return lc
}
