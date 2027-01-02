// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin

package lab

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"papio/internal/pdf"
)

const title = "Seasonal variation in synthetic coastal rainfall observations"
const resolver = "https://resolver.test/resolve"
const publisher = "https://publisher.test"

// Use a complete text-bearing PDF so the real structural and identity workers run.
func paper(doi string, stations int) []byte {
	return paperWithFront(title+"\nDOI: "+doi, stations, "")
}

// An optional first leaf must be a physical page: the text worker supplies
// page breaks, not the PDF's text strings.
func paperWithFront(heading string, stations int, front string) []byte {
	lines := func(text string) string { return strings.ReplaceAll(text, "\n", ") Tj T* (") }
	var stream strings.Builder
	fmt.Fprintf(&stream, "BT /F1 10 Tf 36 750 Td 14 TL (%s) Tj T*\n", lines(heading))
	for i := 1; i <= stations; i++ {
		fmt.Fprintf(&stream, "(Station %02d recorded %d mm in winter and %d mm in summer across twelve synthetic observation periods.) Tj T*\n", i, 130+i, 30+i%17)
	}
	stream.WriteString("ET\n")
	text := stream.String()
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(text), text),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	if front != "" {
		objects[1] = "<< /Type /Pages /Kids [6 0 R 3 0 R] /Count 2 >>"
		leaf := "BT /F1 10 Tf 36 750 Td 14 TL (" + lines(front) + ") Tj ET\n"
		objects = append(objects,
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 7 0 R >>",
			fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(leaf), leaf))
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	var offsets []int
	for i, obj := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	start := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, start)
	return b.Bytes()
}

func TestSmallPaperRejected(t *testing.T) {
	b := paper("10.9999/lab.small", 35)
	if len(b) >= pdf.MinimumPayloadBytes || pdf.ValidatePayload(b, "application/pdf").OK {
		t.Fatalf("expected rejection below %d bytes, got %d", pdf.MinimumPayloadBytes, len(b))
	}
}

const doiPrefix = "10.9999/lab."

var fixtureHosts = map[string]bool{"resolver.test:443": true, "publisher.test:443": true, "idp.test:443": true, "ungranted.test:443": true,
	"proxy.test:443": true, "publisher-test.proxy.test:443": true, gatewayHost + ":443": true}

func newFixture(name string, i int) *fixture {
	doi := fmt.Sprintf("%s%s%02d", doiPrefix, name, i)
	return &fixture{name: name, doi: doi, pdf: paper(doi, 48), hits: map[string]int{}}
}

type collection map[string]*fixture

func (c collection) serve(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return fmt.Errorf("unexpected %s %s%s", r.Method, r.Host, r.URL.Path)
	}
	// The extension's keepalive opens the resolver origin independently of
	// any paper. It supplies neither an article nor evidence of sign-in.
	if r.Host == "resolver.test" && r.RequestURI == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Like a library app, an open page notices a sign-in in another tab.
		// A stale page would read as signed out and withdraw the session.
		for _, f := range c {
			if f.session {
				http.SetCookie(w, &http.Cookie{Name: "library", Value: "synthetic", Path: "/", Secure: true})
				break
			}
		}
		_, err := fmt.Fprint(w, `<!doctype html><title>Library</title><a id="account" href="/account"></a><script>
			const show = () => { account.textContent = document.cookie.includes("library=synthetic") ? "Sign out" : "Sign in" }
			show(); setInterval(show, 200)</script>`)
		return err
	}
	if r.URL.Path == "/favicon.ico" {
		w.WriteHeader(204)
		return nil
	}
	doi := r.URL.Query().Get("doi")
	if r.Host == "resolver.test" && r.URL.Path != "/session" {
		doi = strings.TrimPrefix(r.URL.Query().Get("rft_id"), "info:doi/")
	}
	if r.Host == "proxy.test" {
		doi = strings.TrimPrefix(r.URL.Query().Get("url"), "https://doi.org/")
	}
	f := c[doi]
	if f == nil {
		return fmt.Errorf("unexpected %s %s%s for DOI %q", r.Method, r.Host, r.URL.Path, doi)
	}
	f.ServeHTTP(w, r)
	return nil
}

func TestFixtureRejectsUnattributedAndBypassedDownloads(t *testing.T) {
	const doi = "10.9999/lab.redirect01"
	papers := collection{doi: {name: "redirect", doi: doi, pdf: paper(doi, 48), hits: map[string]int{}}}
	request := func(path string) (*httptest.ResponseRecorder, error) {
		w := httptest.NewRecorder()
		err := papers.serve(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w, err
	}
	for _, path := range []string{"/resolve", "/?doi=" + doi} {
		if _, err := request("https://resolver.test" + path); err == nil {
			t.Fatalf("unattributed resolver request passed: %s", path)
		}
	}
	landing := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "resolver.test"
	if err := papers.serve(landing, req); err != nil || landing.Code != http.StatusOK || len(papers[doi].hits) != 0 {
		t.Fatalf("keepalive reached a paper route: %v %d %v", err, landing.Code, papers[doi].hits)
	}
	if _, err := request(publisher + "/paper.pdf?doi=10.9999/missing"); err == nil {
		t.Fatal("unattributed download did not report a traffic error")
	}
	if w, err := request(publisher + "/redirect?doi=" + doi); err != nil || w.Code != http.StatusNotFound {
		t.Fatalf("redirect before handoff: got %d, %v", w.Code, err)
	}
	w, err := request(resolver + "?rft_id=info:doi/" + doi)
	if err != nil || w.Code != http.StatusFound {
		t.Fatalf("resolver: got %d, %v", w.Code, err)
	}
	if w, err = request(w.Header().Get("Location")); err != nil || w.Code != http.StatusOK {
		t.Fatalf("article: got %d, %v", w.Code, err)
	}
	for _, path := range []string{"/viewer", "/paper.pdf"} {
		if w, err := request(publisher + path + "?doi=" + doi); err != nil || w.Code != http.StatusNotFound {
			t.Fatalf("bypass via %s: got %d, %v", path, w.Code, err)
		}
	}
	w, err = request(publisher + "/redirect?doi=" + doi)
	if err != nil || w.Code != http.StatusFound {
		t.Fatalf("redirect: got %d, %v", w.Code, err)
	}
	w, err = request(publisher + w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), papers[doi].pdf) {
		t.Fatalf("redirect target: got %d, %v", w.Code, err)
	}
}

func signedIn(r *http.Request) bool {
	c, err := r.Cookie("library")
	return err == nil && c.Value == "synthetic"
}

// handoff is the browser route a paper starts on.
type handoff int

const (
	libraryHandoff   handoff = iota
	publisherHandoff         // the DOI through the institution's proxy, before the library
	openHandoff              // an open-access landing page
	listedHandoff            // stays queued; the daemon finds the open page in a loopback listing
)

// page replaces one default route: a redirect when location is set, the
// fixture's own PDF when file is set, else HTML. The first faults requests
// get a server error with the HTML instead. A trickle sends half of the
// response at once and the rest after that time.
type page struct {
	location, body string
	file           bool
	faults         int
	trickle        time.Duration
}

// auth sends the paper through the library's sign-in. signIn is how long the
// synthetic person takes; zero means nobody ever finishes. hold delays the
// article response, as a slow publisher does.
type fixture struct {
	name, doi string
	authors   []string
	year      int
	auth      bool
	late      bool // submitted by the test after the browser starts
	session   bool // the library's own page is signed in from the start
	signIn    time.Duration
	direct    bool // the sign-in returns to the publisher, not the library
	hold      time.Duration
	pdfHold   time.Duration // delays the PDF response in the same way
	handoff   handoff
	land      string          // overrides where a finished route lands
	pages     map[string]page // by host and path
	want      map[string]int  // when set, the exact traffic the paper may cause
	pdf       []byte
	mu        sync.Mutex
	hits      map[string]int
	bytes     int
}

func (f *fixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var hold time.Duration
	switch r.URL.Path {
	case "/article":
		hold = f.hold
	case "/paper.pdf":
		hold = f.pdfHold
	}
	if hold > 0 {
		select {
		case <-time.After(hold):
		case <-r.Context().Done():
			return
		}
	}
	route := r.Host + r.URL.Path
	w.Header().Set("Cache-Control", "no-store")
	f.mu.Lock()
	defer f.mu.Unlock()
	status, body := f.respond(w, r, route)
	key := fmt.Sprintf("%s %s %d", r.Method, route, status)
	f.hits[key]++
	if f.hits[key] > 4 {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	if trickle := f.pages[route].trickle; trickle > 0 {
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(status)
		n, _ := w.Write(body[:len(body)/2])
		f.bytes += n
		body = body[len(body)/2:]
		_ = http.NewResponseController(w).Flush()
		f.mu.Unlock()
		select {
		case <-time.After(trickle):
		case <-r.Context().Done():
		}
		f.mu.Lock()
	} else {
		w.WriteHeader(status)
	}
	n, _ := w.Write(body)
	f.bytes += n
}

// respond sets the headers of one route. The caller holds f.mu.
func (f *fixture) respond(w http.ResponseWriter, r *http.Request, route string) (status int, body []byte) {
	status = 200
	if custom, ok := f.pages[route]; ok {
		if f.hits["GET "+route+" 500"] < custom.faults {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			return http.StatusInternalServerError, []byte(custom.body)
		}
		if custom.location != "" {
			w.Header().Set("Location", custom.location)
			return 302, nil
		}
		if custom.file {
			w.Header().Set("Content-Type", "application/pdf")
			return status, f.pdf
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		return status, []byte(custom.body)
	}
	switch route {
	case "resolver.test/resolve":
		if r.URL.Query().Get("rft_id") != "info:doi/"+f.doi {
			status = 400
			break
		}
		status = 302
		w.Header().Set("Location", f.landing())
		if f.auth && !signedIn(r) {
			w.Header().Set("Location", "https://idp.test/login?doi="+f.doi)
		}
	case "idp.test/login":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		refresh := ""
		if f.signIn > 0 {
			refresh = fmt.Sprintf(`<meta http-equiv="refresh" content="%d;url=https://resolver.test/session?doi=%s">`, int(f.signIn.Seconds()), f.doi)
		}
		body = []byte(`<!doctype html><title>Sign in</title>` + refresh + `<form method="post"><input name="username" autocomplete="username"><input type="password" name="password"><button>Sign in</button></form>`)
	case "resolver.test/session":
		if f.hits["GET idp.test/login 200"] == 0 {
			status = 404
			break
		}
		http.SetCookie(w, &http.Cookie{Name: "library", Value: "synthetic", Path: "/", Secure: true})
		if f.direct {
			status = 302
			w.Header().Set("Location", f.landing())
			break
		}
		// The library's own page proves the session. A publisher page alone
		// must not release other papers.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		body = []byte(fmt.Sprintf(`<!doctype html><title>Library</title><meta http-equiv="refresh" content="6;url=%s"><a href="/signout">Sign out</a>`, f.landing()))
	case "ungranted.test/article":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		body = []byte("<!doctype html><title>Article</title>")
	case "publisher.test/article", "publisher.test/viewer":
		if r.URL.Path == "/article" && f.hits["GET resolver.test/resolve 302"] == 0 {
			status = 404
			break
		}
		if r.URL.Path == "/viewer" && (f.name != "viewer" || f.hits["GET publisher.test/article 200"] == 0) {
			status = 404
			break
		}
		if f.name == "refused" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			body = []byte(fmt.Sprintf(`<!doctype html><title>%s</title><meta name="citation_doi" content="%s"><h1>%s</h1><p>Your institution does not have access to this article.</p><a href="/purchase">Purchase access</a>`, title, f.doi, title))
			break
		}
		target := "/paper.pdf"
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/article" && f.name == "viewer" {
			body = []byte(fmt.Sprintf(`<!doctype html><title>%s</title><meta http-equiv="refresh" content="0;url=/viewer?doi=%s">`, title, f.doi))
			break
		}
		if f.name == "redirect" {
			target = "/redirect"
		}
		target += "?doi=" + f.doi
		body = []byte(fmt.Sprintf(`<!doctype html><title>%s</title><meta name="citation_doi" content="%s"><meta name="citation_title" content="%s"><meta name="citation_pdf_url" content="%s%s"><h1>%s</h1><a href="%s">Download PDF</a>`, title, f.doi, title, publisher, target, title, target))
	case "publisher.test/redirect":
		if f.name != "redirect" || f.hits["GET publisher.test/article 200"] == 0 {
			status = 404
			break
		}
		status = 302
		w.Header().Set("Location", "/paper.pdf?doi="+f.doi)
	case "publisher.test/paper.pdf":
		// A later probe of the landing page must not make an earlier
		// direct download look like a successful redirect or viewer flow.
		via := "GET publisher.test/article 200"
		switch f.name {
		case "redirect":
			via = "GET publisher.test/redirect 302"
		case "viewer":
			via = "GET publisher.test/viewer 200"
		}
		if r.Method == http.MethodGet && f.hits[via] == 0 {
			status = 404
			break
		}
		w.Header().Set("Content-Type", "application/pdf")
		body = f.pdf
	default:
		status = 404
	}
	return status, body
}

func (f *fixture) landing() string {
	if f.land != "" {
		return f.land
	}
	if f.name == "ungranted" {
		return "https://ungranted.test/article?doi=" + f.doi
	}
	return publisher + "/article?doi=" + f.doi
}

func (f *fixture) traffic() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.hits)
}

func (f *fixture) runnable() bool {
	return f.name != "refused" && f.name != "ungranted" && f.name != "signin"
}

func (f *fixture) check(t *testing.T) {
	t.Logf("%s traffic: %v response_body_bytes=%d", f.doi, f.hits, f.bytes)
	if f.want != nil {
		if !maps.Equal(f.hits, f.want) {
			t.Errorf("%s traffic %v, want exactly %v", f.doi, f.hits, f.want)
		}
		return
	}
	if !f.runnable() {
		if f.hits["GET publisher.test/paper.pdf 200"] != 0 {
			t.Error("a blocked paper reached a PDF")
		}
		for key, n := range f.hits {
			if n > 1 {
				t.Errorf("repeated dispatch: %s x%d", key, n)
			}
		}
		return
	}
	for _, key := range []string{"GET resolver.test/resolve 302", "GET publisher.test/article 200", "GET publisher.test/paper.pdf 200"} {
		if f.hits[key] == 0 {
			t.Errorf("missing %s", key)
		}
	}
	if f.name == "viewer" && f.hits["GET publisher.test/viewer 200"] == 0 {
		t.Error("viewer skipped")
	}
	if f.name == "redirect" && f.hits["GET publisher.test/redirect 302"] == 0 {
		t.Error("redirect skipped")
	}
	for key, n := range f.hits {
		if strings.HasSuffix(key, " 404") || strings.HasSuffix(key, " 400") || n > 4 {
			t.Errorf("unexpected traffic: %s x%d", key, n)
		}
	}
}
