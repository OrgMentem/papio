// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/enrich"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/syspause"
	"papio/internal/work"
)

const (
	oneSlashDOI = "10.1037/0021-9010.87.4.611"
	twoSlashDOI = "10.1037//0021-9010.87.4.611"
	slashAdvice = "Check the slash count after the DOI prefix."
)

// spellingRegistry is an offline Crossref that keeps the two spellings apart.
type spellingRegistry struct {
	mu      sync.Mutex
	paths   []string
	replies map[string]func(http.ResponseWriter)
}

func newSpellingRegistry(t *testing.T, svc *Service, replies map[string]func(http.ResponseWriter)) *spellingRegistry {
	t.Helper()
	registry := &spellingRegistry{replies: replies}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doi := strings.TrimPrefix(r.URL.Path, "/works/")
		registry.mu.Lock()
		registry.paths = append(registry.paths, doi)
		registry.mu.Unlock()
		if reply := registry.replies[doi]; reply != nil {
			reply(w)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	svc.Enricher = enrich.NewWithOptions(enrich.Options{BaseURL: server.URL + "/works"})
	return registry
}

func (r *spellingRegistry) requested() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.paths)
}

func spellingRecord(doi string, matching bool) func(http.ResponseWriter) {
	record := `"title":["Unrelated \u001b[31m monograph"],"author":[{"family":"Moreau","given":"Claire"}],"issued":{"date-parts":[[2025]]}`
	if matching {
		record = `"title":["Core reporting practices in structural equation modeling"],"author":[
			{"family":"Schreiber","given":"James B."},{"family":"Nora","given":"Amaury"},{"family":"Stage","given":"Frances K."},
			{"family":"Barlow","given":"Elizabeth A."},{"family":"King","given":"Jamie"}],"issued":{"date-parts":[[2006]]}`
	}
	return func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"message":{"DOI":"`+doi+`",`+record+`}}`)
	}
}

func spellingStatus(status int, retryAfter string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
	}
}

func spellingRequest(id, doi string) protocol.WorkRequest {
	wr := vetoTitleOnlyRequest(id)
	wr.Identifiers = &protocol.Identifiers{DOI: doi}
	return wr
}

// printsDOI validates every file as the requested article under a front DOI, so
// the conclusive veto alone holds it back.
func printsDOI(doi string) ValidateFunc {
	return func(_ context.Context, _, _ string, target work.Work) (pdf.ValidationReport, error) {
		excerpt := foreignDOIFrontMatter(doi, target)
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 8},
			Text:     pdf.TextReport{Chars: int64(len(excerpt)), Excerpt: excerpt},
			Identity: pdf.IdentityDecision{Result: pdf.IdentityPass},
		}, nil
	}
}

func validateSpelling(ctx context.Context, t *testing.T, svc *Service, wr protocol.WorkRequest) (string, bool, bool, error) {
	t.Helper()
	background := context.Background()
	id, err := svc.Submit(background, wr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Jobs.InsertCandidates(background, id, []job.Candidate{{
		JobID: id, Source: "fixture", URLRedacted: "https://example.test/paper.pdf", URLKey: "paper",
		Version: "published", AccessBasis: "open", ReuseLicense: "unknown",
	}}); err != nil {
		t.Fatal(err)
	}
	candidate, err := svc.Jobs.NextPendingCandidate(background, id)
	if err != nil || candidate == nil {
		t.Fatalf("candidate = %+v, %v", candidate, err)
	}
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}, {job.StateFetching, job.StateValidating},
	} {
		if err := svc.Jobs.Transition(background, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	row, err := svc.Jobs.Get(background, id)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := svc.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	body := pdfBytes("spelling")
	path := filepath.Join(dir, "candidate.tmp")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	accepted, parked, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: path, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(body)),
		SniffedMIME: "application/pdf", ContentType: "application/pdf",
	})
	return id, accepted, parked, err
}

// parkedSpellingDetail asserts the unchanged decision and returns the
// explanation, with the exact spellings still in their own fields.
func parkedSpellingDetail(t *testing.T, svc *Service, id, requested, found string) string {
	t.Helper()
	ctx := context.Background()
	row, err := svc.Jobs.Get(ctx, id)
	if err != nil || row.State != job.StateNeedsReview || row.ArtifactSHA256 != "" || row.Work.DOI != requested {
		t.Fatalf("job = %+v, %v; want the same request parked with no artifact", row, err)
	}
	reviews, _, err := svc.Jobs.ReviewActions(ctx, true, "", 10, 0)
	if err != nil || len(reviews) != 1 || reviews[0].Action.Kind != "verify_identity" || reviews[0].ReviewEvidence == nil {
		t.Fatalf("reviews = %+v, %v; want one identity review", reviews, err)
	}
	e := reviews[0].ReviewEvidence
	if e.Reason != "ambiguous_doi" || e.RequestedDOI != requested || e.FoundDOI != found {
		t.Fatalf("evidence lost the exact spellings: %+v", e)
	}
	if len([]rune(e.Detail)) > 200 || strings.ContainsAny(e.Detail, "\x1b\n") || strings.Contains(e.Detail, "monograph") {
		t.Fatalf("unsafe explanation: %q", e.Detail)
	}
	return e.Detail
}

func spellingOutcomes(t *testing.T, svc *Service, id string) []string {
	t.Helper()
	rows, err := svc.Jobs.S.DB().Query(`SELECT COALESCE(outcome,'open') FROM attempts WHERE job_id=? AND source=? ORDER BY id`,
		id, config.SourceCrossrefMetadata)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var outcome string
		if err := rows.Scan(&outcome); err != nil {
			t.Fatal(err)
		}
		out = append(out, outcome)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAmbiguousDOISpellingReviewExplainsBothRecords(t *testing.T) {
	type replies = map[string]func(http.ResponseWriter)
	both := []string{"success", "success"}
	for _, tc := range []struct {
		name             string
		requested, found string
		replies          replies
		want             string
		outcomes         []string
	}{
		{"legacy spelling has no record", oneSlashDOI, twoSlashDOI,
			replies{oneSlashDOI: spellingRecord(oneSlashDOI, true)},
			"requested DOI (1 slash) matches the citation; PDF DOI (2 slashes) has no record.", both},
		{"request has the legacy spelling", twoSlashDOI, oneSlashDOI,
			replies{oneSlashDOI: spellingRecord(oneSlashDOI, true)},
			"requested DOI (2 slashes) has no record; PDF DOI (1 slash) matches the citation.", both},
		{"two registered works", oneSlashDOI, twoSlashDOI,
			replies{oneSlashDOI: spellingRecord(oneSlashDOI, true), twoSlashDOI: spellingRecord(twoSlashDOI, false)},
			"requested DOI (1 slash) matches the citation; PDF DOI (2 slashes) names a different work.", both},
		{"registry folds the spelling", oneSlashDOI, twoSlashDOI,
			replies{oneSlashDOI: spellingRecord(oneSlashDOI, true), twoSlashDOI: spellingRecord(oneSlashDOI, true)},
			"requested DOI (1 slash) matches the citation; PDF DOI (2 slashes) gave an unusable answer.", []string{"success", "failed"}},
		{"first answer unavailable", oneSlashDOI, twoSlashDOI,
			replies{oneSlashDOI: spellingStatus(http.StatusServiceUnavailable, ""), twoSlashDOI: spellingRecord(twoSlashDOI, false)},
			"requested DOI (1 slash) could not be checked; PDF DOI (2 slashes) names a different work.", []string{"retryable", "success"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newTestService(t)
			registry := newSpellingRegistry(t, svc, tc.replies)
			svc.Validate = printsDOI(tc.found)
			id, accepted, parked, err := validateSpelling(context.Background(), t, svc, spellingRequest("wr_spelling_review", tc.requested))
			if err != nil || accepted || !parked {
				t.Fatalf("accepted=%v parked=%v err=%v; want a review", accepted, parked, err)
			}
			detail := parkedSpellingDetail(t, svc, id, tc.requested, tc.found)
			if !strings.Contains(detail, tc.want) || !strings.Contains(detail, slashAdvice) {
				t.Fatalf("detail = %q, want %q and the existing advice", detail, tc.want)
			}
			if got := registry.requested(); !slices.Equal(got, []string{tc.requested, tc.found}) {
				t.Fatalf("requests = %q, want each exact spelling once", got)
			}
			if got := spellingOutcomes(t, svc, id); !slices.Equal(got, tc.outcomes) {
				t.Fatalf("attempts = %q, want %q", got, tc.outcomes)
			}
		})
	}
}

func TestAmbiguousDOISpellingReviewHonorsSourceControls(t *testing.T) {
	const unchecked = "requested DOI (1 slash) could not be checked; PDF DOI (2 slashes) could not be checked."
	for _, tc := range []struct {
		name     string
		setup    func(*testing.T, *Service, *protocol.WorkRequest)
		want     string // empty: the review keeps its ordinary explanation
		requests int
		outcomes []string
	}{
		{"denied by the request", func(_ *testing.T, _ *Service, wr *protocol.WorkRequest) {
			wr.SourcesDeny = []string{config.SourceCrossrefMetadata}
		}, "", 0, nil},
		{"disabled", func(_ *testing.T, svc *Service, _ *protocol.WorkRequest) {
			svc.Config.Sources[config.SourceCrossrefMetadata] = config.Source{}
		}, "", 0, nil},
		{"no submitted authors", func(_ *testing.T, _ *Service, wr *protocol.WorkRequest) {
			wr.Authors = nil
		}, "", 0, nil},
		{"paused", func(t *testing.T, svc *Service, _ *protocol.WorkRequest) {
			svc.Pause = syspause.New(svc.Jobs)
			if _, err := svc.Pause.Pause(context.Background(), ""); err != nil {
				t.Fatal(err)
			}
		}, unchecked, 0, nil},
		{"rate limited", func(_ *testing.T, svc *Service, _ *protocol.WorkRequest) {
			svc.Budgets = budget.New(svc.Jobs.S)
		}, unchecked, 1, []string{"retryable", "budget_blocked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newTestService(t)
			registry := newSpellingRegistry(t, svc, map[string]func(http.ResponseWriter){
				oneSlashDOI: spellingStatus(http.StatusTooManyRequests, "3600"),
				twoSlashDOI: spellingRecord(twoSlashDOI, true),
			})
			svc.Validate = printsDOI(twoSlashDOI)
			wr := spellingRequest("wr_spelling_controls", oneSlashDOI)
			tc.setup(t, svc, &wr)
			id, accepted, parked, err := validateSpelling(context.Background(), t, svc, wr)
			if err != nil || accepted || !parked {
				t.Fatalf("accepted=%v parked=%v err=%v; want a review", accepted, parked, err)
			}
			detail := parkedSpellingDetail(t, svc, id, oneSlashDOI, twoSlashDOI)
			if !strings.Contains(detail, slashAdvice) || !strings.Contains(detail, tc.want) ||
				strings.Contains(detail, "Crossref") != (tc.want != "") {
				t.Fatalf("detail = %q, want %q", detail, tc.want)
			}
			if got := registry.requested(); len(got) != tc.requests {
				t.Fatalf("requests = %q, want %d", got, tc.requests)
			}
			if got := spellingOutcomes(t, svc, id); !slices.Equal(got, tc.outcomes) {
				t.Fatalf("attempts = %q, want %q", got, tc.outcomes)
			}
		})
	}
}

// A request can name only a DOI. The title and authors then come from a source,
// so the spellings are not looked up, but the reviewer still sees how the PDF
// compares with them. Full agreement does not accept the file.
func TestAmbiguousDOISpellingReviewComparesSourceMetadata(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)
	registry := newSpellingRegistry(t, svc, nil)
	svc.Validate = printsDOI(twoSlashDOI)
	wr := spellingRequest("wr_spelling_doi_only", oneSlashDOI)
	citation := work.Work{Title: wr.Title, Authors: wr.Authors, Year: 2024}
	wr.Title, wr.Authors, wr.Year = "", nil, 0
	submitted, err := svc.Submit(ctx, wr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Jobs.FillWorkMetadata(ctx, submitted, citation); err != nil {
		t.Fatal(err)
	}
	wr.RequestID += "_again" // joins the live job for the same DOI
	id, accepted, parked, err := validateSpelling(ctx, t, svc, wr)
	if err != nil || id != submitted || accepted || !parked {
		t.Fatalf("id=%s accepted=%v parked=%v err=%v; want a review of %s", id, accepted, parked, err, submitted)
	}
	const want = slashAdvice + " Title and author agree, but works can still differ."
	if detail := parkedSpellingDetail(t, svc, id, oneSlashDOI, twoSlashDOI); detail != want {
		t.Fatalf("detail = %q, want %q", detail, want)
	}
	reviews, _, err := svc.Jobs.ReviewActions(ctx, true, "", 10, 0)
	if err != nil || len(reviews) != 1 || !strings.Contains(reviews[0].ReviewEvidence.TitleMatch, "5 of 5 author names found") {
		t.Fatalf("reviews = %+v, %v; want the author comparison", reviews, err)
	}
	if got := registry.requested(); len(got) != 0 {
		t.Fatalf("requests = %q, want none", got)
	}
}

// The verdict exists before the lookup. A shutdown during the lookup must not
// lose the review, and the interrupted attempt must not stay open.
func TestAmbiguousDOISpellingReviewSurvivesCancellation(t *testing.T) {
	svc, _ := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registry := newSpellingRegistry(t, svc, map[string]func(http.ResponseWriter){
		oneSlashDOI: func(http.ResponseWriter) { cancel() },
	})
	svc.Validate = printsDOI(twoSlashDOI)
	id, accepted, parked, err := validateSpelling(ctx, t, svc, spellingRequest("wr_spelling_cancel", oneSlashDOI))
	if err != nil || accepted || !parked {
		t.Fatalf("accepted=%v parked=%v err=%v; want a review", accepted, parked, err)
	}
	if detail := parkedSpellingDetail(t, svc, id, oneSlashDOI, twoSlashDOI); strings.Contains(detail, "Crossref") || !strings.Contains(detail, slashAdvice) {
		t.Fatalf("detail = %q, want the ordinary explanation", detail)
	}
	if got := registry.requested(); len(got) != 1 {
		t.Fatalf("requests after cancellation = %q", got)
	}
	if got := spellingOutcomes(t, svc, id); !slices.Equal(got, []string{"cancelled"}) {
		t.Fatalf("attempts = %q, want one cancelled", got)
	}
}

// Several copies can carry the same doubt. Only the review that opens is
// explained, so a long queue does not multiply the lookups.
func TestAmbiguousDOISpellingChecksOnlyTheOpenedReview(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	registry := newSpellingRegistry(t, svc, map[string]func(http.ResponseWriter){
		oneSlashDOI: spellingRecord(oneSlashDOI, true),
	})
	svc.Resolvers = []ResolverEntry{{
		Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{
			conclusiveQueueCandidate("https://example.test/first.pdf", 1),
			conclusiveQueueCandidate("https://example.test/second.pdf", 0.8),
		}},
		Policy: svc.Config.Sources["fixture"],
	}}
	fetches := 0
	svc.Fetch = func(_ context.Context, candidate resolver.Candidate, path string) (fetch.Result, error) {
		fetches++
		body := pdfBytes(candidate.URL)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fetch.Result{}, err
		}
		sum := sha256.Sum256(body)
		return fetch.Result{
			TempPath: path, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(body)),
			SniffedMIME: "application/pdf", ContentType: "application/pdf", HTTPStatus: 200,
		}, nil
	}
	svc.Validate = printsDOI(twoSlashDOI)
	id, err := svc.Submit(ctx, spellingRequest("wr_spelling_queue", oneSlashDOI))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	const want = "requested DOI (1 slash) matches the citation; PDF DOI (2 slashes) has no record."
	if detail := parkedSpellingDetail(t, svc, id, oneSlashDOI, twoSlashDOI); !strings.Contains(detail, want) {
		t.Fatalf("detail = %q, want %q", detail, want)
	}
	lookups := 0
	for _, doi := range registry.requested() {
		if doi == twoSlashDOI {
			lookups++
		}
	}
	if fetches != 2 || lookups != 1 {
		t.Fatalf("fetches=%d PDF spelling lookups=%d; want 2 and 1", fetches, lookups)
	}
}
