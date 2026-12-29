// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package lab

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"papio/internal/pdf"
)

const title = "Seasonal variation in synthetic coastal rainfall observations"
const resolver = "https://resolver.test/resolve"
const publisher = "https://publisher.test"

// Use a complete text-bearing PDF so the real structural and identity workers run.
func paper(doi string, stations int) []byte {
	var stream strings.Builder
	fmt.Fprintf(&stream, "BT /F1 10 Tf 36 750 Td 14 TL (%s) Tj T* (DOI: %s) Tj T*\n", title, doi)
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

type collection map[string]*fixture

func (c collection) serve(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return fmt.Errorf("unexpected %s %s%s", r.Method, r.Host, r.URL.Path)
	}
	// The extension's keepalive opens the resolver origin independently of
	// any paper. It supplies neither an article nor evidence of sign-in.
	if r.Host == "resolver.test" && r.RequestURI == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, err := fmt.Fprint(w, "<!doctype html><title>Library</title>")
		return err
	}
	if r.URL.Path == "/favicon.ico" {
		w.WriteHeader(204)
		return nil
	}
	doi := r.URL.Query().Get("doi")
	if r.Host == "resolver.test" {
		doi = strings.TrimPrefix(r.URL.Query().Get("rft_id"), "info:doi/")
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

type fixture struct {
	name, doi string
	pdf       []byte
	mu        sync.Mutex
	hits      map[string]int
	bytes     int
}

func (f *fixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	route := r.Host + r.URL.Path
	w.Header().Set("Cache-Control", "no-store")
	status := 200
	var body []byte
	switch route {
	case "resolver.test/resolve":
		if r.URL.Query().Get("rft_id") != "info:doi/"+f.doi {
			status = 400
			break
		}
		status = 302
		w.Header().Set("Location", publisher+"/article?doi="+f.doi)
	case "publisher.test/article", "publisher.test/viewer":
		if r.URL.Path == "/article" && f.hits["GET resolver.test/resolve 302"] == 0 {
			status = 404
			break
		}
		if r.URL.Path == "/viewer" && (f.name != "viewer" || f.hits["GET publisher.test/article 200"] == 0) {
			status = 404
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
	key := fmt.Sprintf("%s %s %d", r.Method, route, status)
	f.hits[key]++
	if f.hits[key] > 4 {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	w.WriteHeader(status)
	n, _ := w.Write(body)
	f.bytes += n
}

func (f *fixture) check(t *testing.T) {
	t.Logf("%s traffic: %v response_body_bytes=%d", f.doi, f.hits, f.bytes)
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
