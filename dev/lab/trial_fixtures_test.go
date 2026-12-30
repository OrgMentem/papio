// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin

package lab

import (
	"encoding/json"
	"fmt"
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
func trialConfig(t *testing.T, browser, index string) labConfig {
	t.Helper()
	lc := labConfig{policy: policy + `(deny network-outbound (literal "/private/var/run/mDNSResponder"))`}
	var b strings.Builder
	b.WriteString(browser + "[drive]\nenabled = true\n[zotio]\nexecutable = ''\n")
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
