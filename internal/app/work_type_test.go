// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/enrich"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/work"
)

const (
	testChapterDOI = "10.1093/oso/9780306406157.003.0005"
	testBookDOI    = "10.1093/oso/9780306406157.001.0001"
)

func chapterRequest(id, doi string) protocol.WorkRequest {
	return protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: id,
		Identifiers: &protocol.Identifiers{DOI: doi},
		Title:       "An Example Chapter About Rivers", Authors: []string{"Ada Example"}, Year: 2020,
	}
}

// crossrefFixture serves one synthetic record and counts requests.
func crossrefFixture(t *testing.T, svc *Service, status int, body string) *int {
	t.Helper()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	svc.Enricher = enrich.NewWithOptions(enrich.Options{BaseURL: server.URL})
	return &calls
}

const chapterRecord = `{"message":{"DOI":"` + testChapterDOI + `","type":"book-chapter","container-title":["An Example Book"],"ISBN":["9780306406157"]}}`

func processChapter(t *testing.T, svc *Service, jobs *job.Store, request protocol.WorkRequest) *job.Row {
	t.Helper()
	ctx := context.Background()
	id, err := svc.Submit(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	got, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestChapterPDFPrintingItsBookDOIReachesReady(t *testing.T) {
	for _, test := range []struct{ name, printed, wantState string }{
		{"book and chapter", "Book DOI: " + testBookDOI + "\nChapter DOI: " + testChapterDOI, job.StateReady},
		{"sibling chapter", "Book DOI: " + testBookDOI + "\nChapter DOI: 10.1093/oso/9780306406157.003.0006", job.StateNeedsReview},
		{"book only", "Book DOI: " + testBookDOI, job.StateNeedsReview},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			crossrefFixture(t, svc, 200, chapterRecord)
			svc.Resolvers = []ResolverEntry{{
				Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{conclusiveQueueCandidate("https://example.test/chapter.pdf", 1)}},
				Policy:  config.Source{Enabled: true},
			}}
			fetches := 0
			svc.Fetch = fakeDownload(&fetches)
			excerpt := "An Example Chapter About Rivers\nAda Example\n" + test.printed + "\n"
			svc.Validate = func(_ context.Context, _, _ string, target work.Work) (pdf.ValidationReport, error) {
				return pdf.ValidationReport{
					Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 20},
					Text:     pdf.TextReport{Chars: int64(len(excerpt)), Excerpt: excerpt},
					Identity: pdf.MatchIdentityWithThreshold(excerpt, target, 0.6),
				}, nil
			}
			got := processChapter(t, svc, jobs, chapterRequest("wr_chapter_ready_01", testChapterDOI))
			if got.State != test.wantState {
				t.Fatalf("state = %s, want %s", got.State, test.wantState)
			}
			if want := (work.BookContext{Type: "book-chapter", Title: "An Example Book", ISBN: "9780306406157"}); got.Work.Book != want {
				t.Fatalf("book = %+v, want %+v", got.Work.Book, want)
			}
			if got.Work.ISBN != "" {
				t.Fatalf("the book's ISBN became the chapter's identifier: %q", got.Work.ISBN)
			}
		})
	}
}

func TestChapterFirstHandoffKeepsTheExactDOI(t *testing.T) {
	for _, doi := range []string{
		"10.1007/978-3-319-57379-3_20",
		"10.1017/cbo9780306406157.004",
		"10.1201/b12345-5",
		"10.1093/oxfordhb/9780306406157.013.5",
	} {
		t.Run(doi, func(t *testing.T) {
			svc, jobs := exhaustionService(t)
			calls := crossrefFixture(t, svc, http.StatusOK, `{"message":{"DOI":"`+doi+`",
				"type":"book-chapter","container-title":["Fresh Water"],
				"relation":{"is-part-of":[{"id-type":"doi","id":"10.5555/volume"}]}}}`)
			row := processChapter(t, svc, jobs, chapterRequest("wr_first_chapter", doi))
			actions := handoffActionsForJob(t, jobs, row.ID)
			// One request checks the submitted citation. One reads the version
			// relations, and its record also settles the work type.
			if len(actions) != 1 || actions[0].Detail != job.PublisherFirstHandoffDetail || *calls != 2 {
				t.Fatalf("first handoff = %+v after %d metadata requests", actions, *calls)
			}
			link, ok := ResolveHumanActionURL(actions[0], *row, svc.Config.InstitutionFor)
			if !ok || link != "https://doi.org/"+doi {
				t.Fatalf("publisher handoff = %q, want %s", link, doi)
			}
		})
	}
}

func TestChapterLookupReusesMissingVersionRecord(t *testing.T) {
	svc, jobs := exhaustionService(t)
	calls := crossrefFixture(t, svc, http.StatusNotFound, "")
	row := processChapter(t, svc, jobs, chapterRequest("wr_missing_chapter", testChapterDOI))
	// The citation check, then the version relations. No third request asks
	// for the work type.
	if *calls != 2 || row.Work.Book.Type != work.WorkTypeUnknown || row.State != job.StateAwaitingHuman {
		t.Fatalf("missing record: calls=%d, type=%q, state=%s", *calls, row.Work.Book.Type, row.State)
	}
}

func TestWorkTypeLookupIsBoundedAndOptional(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, doi, body, want string
		status, calls         int
	}{
		{"an article DOI is never looked up", "10.1002/example.42", "", "", 200, 0},
		{"a chapter suffix gets an exact lookup", "10.1002/streams.ch7", `{"message":{"DOI":"10.1002/streams.ch7","type":"book-chapter"}}`, "book-chapter", 200, 1},
		{"a chapter hint cannot overrule a journal record", "10.1007/volume_7", `{"message":{"DOI":"10.1007/volume_7","type":"journal-article"}}`, "journal-article", 200, 1},
		{"an unregistered DOI is asked about once", testChapterDOI, "", work.WorkTypeUnknown, 404, 1},
		{"a refused record leaves the type open", testChapterDOI, "{}", "", 200, 2},
		{"an outage leaves the type open", testChapterDOI, "", "", 503, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			calls := crossrefFixture(t, svc, test.status, test.body)
			id, err := svc.Submit(ctx, chapterRequest("wr_worktype_0001", test.doi))
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				row, err := jobs.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if err := svc.enrichWorkType(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			row, _ := jobs.Get(ctx, id)
			if row.Work.Book.Type != test.want || *calls != test.calls {
				t.Fatalf("type = %q after %d requests, want %q after %d", row.Work.Book.Type, *calls, test.want, test.calls)
			}
		})
	}
}

// A DOI held only in memory came from a title search. Its type must not be
// stored on the submitted work (ADR-0025).
func TestWorkTypeIgnoresAnUnstoredDOI(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	calls := crossrefFixture(t, svc, 200, chapterRecord)
	request := chapterRequest("wr_worktype_0002", "")
	request.Identifiers = nil
	id, err := svc.Submit(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	row, _ := jobs.Get(ctx, id)
	row.Work.DOI = testChapterDOI
	if err := svc.enrichWorkType(ctx, row); err != nil {
		t.Fatal(err)
	}
	if row.Work.Book.Type != "" || *calls != 0 {
		t.Fatalf("type = %q after %d requests, want none", row.Work.Book.Type, *calls)
	}
	if err := jobs.RecordWorkType(ctx, id, testChapterDOI, "", work.BookContext{Type: "book-chapter"}); err != nil {
		t.Fatal(err)
	}
	if stored, _ := jobs.Get(ctx, id); stored.Work.Book.Type != "" {
		t.Fatalf("stored type %q for a DOI the work does not hold", stored.Work.Book.Type)
	}
}

func TestOpaqueChapterHandoffUsesOneCrossrefRecord(t *testing.T) {
	svc, jobs := exhaustionService(t)
	const doi = "10.5555/river-system"
	calls := crossrefFixture(t, svc, 200, `{"message":{"DOI":"10.5555/River-System","type":"book-chapter",
		"title":["Rivers in flood"],"container-title":["Fresh Water"],"ISBN":["9780306406157"],
		"relation":{"is-part-of":[{"id-type":"doi","id":"10.5555/water"}]}}}`)
	request := chapterRequest("wr_opaque_chapter", doi)
	request.Title, request.Authors, request.Year = "", nil, 0
	got := processChapter(t, svc, jobs, request)
	if got.State != job.StateAwaitingHuman || *calls != 1 || got.Work.Book.DOI != "10.5555/water" || got.Work.ISBN != "" {
		t.Fatalf("after %d lookups: %s %+v", *calls, got.State, got.Work)
	}
	open, err := jobs.ListOpenHandoffJobs(context.Background())
	if err != nil || len(open) != 1 || open[0].Row.Work.Book.DOI != got.Work.Book.DOI {
		t.Fatalf("open handoffs: %+v, %v", open, err)
	}
	link := RouteURL(config.Institution{OpenURLBase: svc.Config.Browser.OpenURLBase}, open[0].Row.Work)
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("rft.genre") != "bookitem" || q.Get("rft_id") != "info:doi/"+doi ||
		q.Get("rft.atitle") != "Rivers in flood" || q.Get("rft.btitle") != "Fresh Water" || q.Get("rft.isbn") != "9780306406157" {
		t.Fatalf("chapter handoff: %s", link)
	}
	if got := LibKeyURL(config.Institution{LibKeyMode: "link", LibKeyLibraryID: 123}, open[0].Row.Work); got != "https://libkey.io/libraries/123/"+doi {
		t.Fatalf("LibKey must route the chapter itself: %s", got)
	}
}

func TestOpenURLDescribesChaptersAndBooks(t *testing.T) {
	const base = "https://openurl.example.edu/resolve"
	query := func(w work.Work) url.Values {
		t.Helper()
		u, err := url.Parse(OpenURL(base, w))
		if err != nil {
			t.Fatal(err)
		}
		return u.Query()
	}
	chapter := query(work.Work{DOI: testChapterDOI, Title: "A Chapter",
		Book: work.BookContext{Type: "book-chapter", Title: "An Example Book", ISBN: "9780306406157"}})
	for key, want := range map[string]string{
		"rft_id": "info:doi/" + testChapterDOI, "rft_val_fmt": "info:ofi/fmt:kev:mtx:book", "rft.genre": "bookitem",
		"rft.atitle": "A Chapter", "rft.btitle": "An Example Book", "rft.isbn": "9780306406157",
	} {
		if chapter.Get(key) != want {
			t.Errorf("chapter %s = %q, want %q", key, chapter.Get(key), want)
		}
	}
	book := query(work.Work{DOI: testBookDOI, Title: "An Example Book", Book: work.BookContext{Type: "monograph", ISBN: "9780306406157"}})
	if book.Get("rft.genre") != "book" || book.Get("rft.btitle") != "An Example Book" || book.Has("rft.atitle") || book.Get("rft.isbn") != "9780306406157" {
		t.Errorf("book query = %v", book)
	}
	article := query(work.Work{DOI: "10.1002/example.42", Title: "An Article", Book: work.BookContext{Type: "journal-article"}})
	if article.Get("rft.atitle") != "An Article" || article.Has("rft_val_fmt") || article.Has("rft.genre") || article.Has("rft.isbn") {
		t.Errorf("article query changed: %v", article)
	}
}

func TestStoredChapterTypeReachesHandoffAndBindRows(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id, err := svc.Submit(ctx, chapterRequest("wr_worktype_0003", testChapterDOI))
	if err != nil {
		t.Fatal(err)
	}
	want := work.BookContext{Type: "book-chapter", Title: "An Example Book", ISBN: "9780306406157", DOI: testBookDOI}
	if err := jobs.RecordWorkType(ctx, id, testChapterDOI, "", want); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, "manual_download", "fixture", nil, job.Access(true, "")); err != nil {
		t.Fatal(err)
	}
	eligible, err := jobs.ListCandidateEligibleJobs(ctx)
	if err != nil || len(eligible) != 1 || eligible[0].Work.Book != want || eligible[0].Work.DOI != testChapterDOI {
		t.Fatalf("eligible = %+v, %v", eligible, err)
	}
}

func TestChapterHandoffOpensABookItemRequest(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id, err := svc.Submit(ctx, chapterRequest("wr_worktype_0004", testChapterDOI))
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.RecordWorkType(ctx, id, testChapterDOI, "", work.BookContext{Type: "book-chapter", Title: "An Example Book", ISBN: "9780306406157"}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, "openurl_handoff", "institutional handoff", nil, job.Access(true, "")); err != nil {
		t.Fatal(err)
	}
	open, err := jobs.ListOpenHandoffJobs(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("handoffs = %+v, %v", open, err)
	}
	target, ok := ResolveHumanActionURL(open[0].Action, open[0].Row, func(string) (config.Institution, bool) {
		return config.Institution{OpenURLBase: "https://openurl.example.edu/resolve"}, true
	})
	if !ok || !strings.Contains(target, "rft.genre=bookitem") || !strings.Contains(target, "rft.btitle=An+Example+Book") {
		t.Fatalf("handoff URL = %q, %v", target, ok)
	}
}

// A chapter link carries two titles, and both count against the longest URL a
// browser offer holds.
func TestOpenURLFitsBothChapterTitles(t *testing.T) {
	base := "https://openurl.example.edu/resolve?pad=" + strings.Repeat("x", 3300)
	link := OpenURL(base, work.Work{
		DOI: testChapterDOI, Title: strings.Repeat("\u8ad6", 200),
		Book: work.BookContext{Type: "book-chapter", Title: strings.Repeat("\u66f8", 100), ISBN: "9780306406157"},
	})
	if !validActionURL(link) {
		t.Fatalf("len = %d, want a link a browser offer carries", len(link))
	}
	for _, part := range []string{"rft_id=info%3Adoi", "rft.genre=bookitem", "rft.isbn=9780306406157", "rft.atitle=%E8%AB%96", "rft.btitle=%E6%9B%B8"} {
		if !strings.Contains(link, part) {
			t.Errorf("link lacks %s", part)
		}
	}
}
