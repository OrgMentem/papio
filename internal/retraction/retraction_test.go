// Copyright 2026 OrgMentem. Licensed under MIT.

package retraction

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/resolver"
	"papio/internal/resolvers/resolvertest"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
	"papio/internal/zotio"
)

type recordingBudget struct {
	mu       sync.Mutex
	acquires int
	err      error
}

func (b *recordingBudget) Acquire(_ context.Context, source string, policy config.Source, cost float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if source != config.SourceRetractionWatch {
		return fmt.Errorf("source = %q", source)
	}
	if !policy.Enabled || cost != 0 {
		return fmt.Errorf("policy/cost = %+v/%v", policy, cost)
	}
	b.acquires++
	return b.err
}

type recordingHTTPClient struct {
	requests int
	status   int
	body     string
}

func (c *recordingHTTPClient) Do(*http.Request) (*http.Response, error) {
	c.requests++
	status := c.status
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(c.body)),
	}, nil
}

type recordingNotifier struct {
	events  []notify.Event
	intents []notify.Intent
	err     error
}

func (n *recordingNotifier) Route(_ context.Context, intent notify.Intent) error {
	if n.err != nil {
		return n.err
	}
	n.intents = append(n.intents, intent)
	n.events = append(n.events, intent.Detail)
	return nil
}

func (n *recordingNotifier) Send(_ context.Context, _ string) {}

func (n *recordingNotifier) SendEvent(_ context.Context, event notify.Event) {
	n.events = append(n.events, event)
}

type fakeLibraryDOIs struct {
	dois   []string
	titles map[string]string
	calls  int
}

func (f *fakeLibraryDOIs) LibraryDOIs(context.Context) ([]string, error) {
	f.calls++
	return append([]string(nil), f.dois...), nil
}

func (f *fakeLibraryDOIs) libraryDOITitle(doi string) string {
	return f.titles[doi]
}

type csvNotice struct {
	title     string
	noticeDOI string
	workDOI   string
	nature    string
}

func writeRetractionDataset(t *testing.T, w http.ResponseWriter, notices ...csvNotice) {
	t.Helper()
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/csv")
	}
	writer := csv.NewWriter(w)
	if err := writer.Write([]string{"Record ID", "Title", "RetractionDOI", "OriginalPaperDOI", "RetractionNature"}); err != nil {
		t.Fatal(err)
	}
	for i, notice := range notices {
		if err := writer.Write([]string{fmt.Sprint(i + 1), notice.title, notice.noticeDOI, notice.workDOI, notice.nature}); err != nil {
			t.Fatal(err)
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		t.Fatal(err)
	}
}

func TestBulkLookupUsesOneRequestForTwoThousandDOIs(t *testing.T) {
	ctx := context.Background()
	library := &fakeLibraryDOIs{}
	for i := range 2000 {
		library.dois = append(library.dois, fmt.Sprintf("10.1234/work-%04d", i))
	}
	recorder := httptest.NewRecorder()
	writeRetractionDataset(t, recorder, csvNotice{
		title: "Affected paper", noticeDOI: "10.2000/notice",
		workDOI: "10.1234/work-1999", nature: "Retraction",
	})
	client := &recordingHTTPClient{body: recorder.Body.String()}
	budget := &recordingBudget{}
	sentinel := New(Options{
		Store: testStore(t), Budgets: budget, Policy: config.Source{Enabled: true},
		Client: client, BaseURL: "https://example.test/retractionwatch", DataDir: t.TempDir(),
		Scope: config.RetractionScopeLibrary, LibraryDOIs: library,
	})
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if client.requests != 1 || budget.acquires != 1 {
		t.Fatalf("requests/budget = %d/%d, want 1/1 for 2,000 DOIs", client.requests, budget.acquires)
	}
}
func TestBulkLookupRejectsOversizedQuotedField(t *testing.T) {
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/oversized", 1)
	body := "Record ID,Title,RetractionDOI,OriginalPaperDOI,RetractionNature\n" +
		"1,\"" + strings.Repeat("a", maxDatasetFieldBytes+1) +
		"\",10.2000/notice,10.1234/oversized,Retraction\n"
	client := &recordingHTTPClient{body: body}
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: client, BaseURL: "https://example.test/retractionwatch", DataDir: t.TempDir(),
	})
	err := sentinel.RunDue(context.Background())
	if err == nil || !strings.Contains(err.Error(), "CSV field exceeds 65536-byte limit") {
		t.Fatalf("oversized field error = %v", err)
	}
	if client.requests != 1 {
		t.Fatalf("requests = %d, want 1", client.requests)
	}
}

func TestLibraryScopeProducesFindingAndTriageItemWithoutJob(t *testing.T) {
	ctx := context.Background()
	library := &fakeLibraryDOIs{
		dois:   []string{"https://doi.org/10.1234/library-only"},
		titles: map[string]string{"10.1234/library-only": "Title from library"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "Dataset title", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/library-only", nature: "Expression of concern",
		})
	}))
	defer server.Close()
	sentinel := New(Options{
		Store: testStore(t), Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
		Scope: config.RetractionScopeLibrary, LibraryDOIs: library,
	})
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	sentinel.mu.Lock()
	cached, ok := sentinel.readCache()
	sentinel.mu.Unlock()
	if !ok || len(cached.Notices) != 1 {
		t.Fatalf("cache = %#v, ok = %v", cached, ok)
	}
	var finding Finding
	for _, finding = range cached.Notices {
	}
	if finding.DOI != "10.1234/library-only" || finding.Title != "Title from library" || finding.Nature != NatureConcern {
		t.Fatalf("finding = %#v", finding)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Title != "Title from library" || items[0].Retraction.DOI != "10.1234/library-only" {
		t.Fatalf("triage items = %#v, err = %v", items, err)
	}
	applied, err := sentinel.AcknowledgeRetraction(ctx, items[0].ID)
	if err != nil || !applied {
		t.Fatalf("acknowledge library-only notice = %v, %v", applied, err)
	}
	if remaining, err := sentinel.SnapshotItems(ctx, nil); err != nil || len(remaining) != 0 {
		t.Fatalf("items after acknowledge = %#v, err = %v", remaining, err)
	}
}

func TestZotioPageBoundMarksCacheTruncated(t *testing.T) {
	ctx := context.Background()
	client := &zotio.Client{Exec: func(_ context.Context, args ...string) ([]byte, error) {
		start, err := strconv.Atoi(args[len(args)-1])
		if err != nil {
			return nil, err
		}
		rows := make([]map[string]any, 0, zotioPageSize)
		for i := range zotioPageSize {
			rows = append(rows, map[string]any{"data": map[string]any{"DOI": fmt.Sprintf("10.1234/z-%04d", start+i)}})
		}
		return json.Marshal(map[string]any{"results": rows})
	}}
	catalog := NewLibraryCatalog(nil, client)
	notifier := &recordingNotifier{}
	catalog.maxPages = 2
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "T", noticeDOI: "10.2000/notice", workDOI: "10.1234/z-0001", nature: "Expression of concern",
		})
	}))
	defer server.Close()
	sentinel := New(Options{
		Store: testStore(t), Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
		Scope: config.RetractionScopeLibrary, LibraryDOIs: catalog, Notifier: notifier,
	})
	const doi = "10.1234/z-0001"
	if err := sentinel.RecordReportedNotices(ctx, doi, "", "", []string{"concern"}); err != nil {
		t.Fatal(err)
	}
	if applied, err := sentinel.AcknowledgeRetraction(ctx, "retraction:"+doi); err != nil || !applied {
		t.Fatalf("dismiss: %v, %v", applied, err)
	}
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := reportedNatures(t, sentinel); len(got) != 0 || len(notifier.events) != 0 {
		t.Fatalf("partial sweep repeated dismissed notice: %v, %v", got, notifier.events)
	}
	sentinel.mu.Lock()
	cached, ok := sentinel.readCache()
	sentinel.mu.Unlock()
	if !ok || !cached.Truncated || len(cached.Notices) != 1 {
		t.Fatalf("want one dataset notice after page bound, got %+v (ok %v)", cached, ok)
	}
}

func TestLibraryScopeAcquiredNeverEnumeratesLibrary(t *testing.T) {
	library := &fakeLibraryDOIs{dois: []string{"10.1234/not-called"}}
	sentinel := New(Options{
		Store: testStore(t), Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		DataDir: t.TempDir(), Scope: config.RetractionScopeAcquired, LibraryDOIs: library,
	})
	if err := sentinel.RunDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if library.calls != 0 {
		t.Fatalf("LibraryDOIs calls = %d, want 0", library.calls)
	}
}

func TestBulkLookupServesLastKnownGoodDatasetAfterFetchFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	fail := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		writeRetractionDataset(t, w, csvNotice{
			title: "Affected paper", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/cached", nature: "Retraction",
		})
	}))
	defer server.Close()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/cached", 1)
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
		Now: func() time.Time { return now },
	})
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	fail = true
	now = now.Add(25 * time.Hour)
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatalf("fallback sweep: %v", err)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Retraction.DOI != "10.1234/cached" {
		t.Fatalf("fallback items = %#v, err = %v", items, err)
	}
	data, err := os.ReadFile(sentinel.cachePath())
	if err != nil {
		t.Fatal(err)
	}
	var status cache
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status.LastFetchError == "" || !status.LastFetchErrorAt.Equal(now) {
		t.Fatalf("fallback fetch status = %#v", status)
	}
}

func TestBulkLookupRejectsUnexpectedContentType(t *testing.T) {
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/content-type", 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeRetractionDataset(t, w, csvNotice{
			title: "Affected paper", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/content-type", nature: "Retraction",
		})
	}))
	defer server.Close()
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
	})
	err := sentinel.RunDue(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unexpected Retraction Watch content type") {
		t.Fatalf("content-type error = %v", err)
	}
}

func TestBulkLookupAttemptsFailedFetchOnlyOnceDaily(t *testing.T) {
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/daily-attempt", 1)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
		Now: func() time.Time { return now },
	})
	if err := sentinel.RunDue(context.Background()); err == nil {
		t.Fatal("first failed fetch succeeded")
	}
	if err := sentinel.RunDue(context.Background()); err != nil {
		t.Fatalf("daily attempt gate: %v", err)
	}
	if requests != 1 {
		t.Fatalf("failed fetch requests = %d, want 1 per day", requests)
	}
}
func TestZeroRowDatasetPreservesLastKnownGoodCaches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	dataDir := t.TempDir()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/cached", 1)
	previous := Finding{
		DOI: "10.1234/cached", Nature: NatureRetraction,
		NoticeDOI: "10.2000/notice", Title: "Affected paper",
		NoticedAt: now.Add(-48 * time.Hour),
	}
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		DataDir: dataDir, Now: func() time.Time { return now },
	})
	sentinel.mu.Lock()
	err := sentinel.writeCache(cache{
		Version: cacheVersion, CheckedAt: now.Add(-sweepEvery),
		Notices: map[string]Finding{findingKey(previous): previous},
	})
	sentinel.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	valid := httptest.NewRecorder()
	writeRetractionDataset(t, valid, csvNotice{
		title: "Affected paper", noticeDOI: "10.2000/notice",
		workDOI: "10.1234/cached", nature: "Retraction",
	})
	if err := os.WriteFile(sentinel.datasetPath(), valid.Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	datasetBefore, err := os.ReadFile(sentinel.datasetPath())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w)
	}))
	defer server.Close()
	sentinel.client = server.Client()
	sentinel.baseURL = server.URL
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatalf("zero-row sweep did not use the last known-good dataset: %v", err)
	}
	noticeAfter, err := os.ReadFile(sentinel.cachePath())
	if err != nil {
		t.Fatal(err)
	}
	datasetAfter, err := os.ReadFile(sentinel.datasetPath())
	if err != nil {
		t.Fatal(err)
	}
	var noticeCache cache
	if err := json.Unmarshal(noticeAfter, &noticeCache); err != nil {
		t.Fatal(err)
	}
	if len(noticeCache.Notices) != 1 || noticeCache.LastFetchError == "" ||
		!strings.Contains(noticeCache.LastFetchError, "no data rows") {
		t.Fatalf("notice cache after zero-row dataset = %#v", noticeCache)
	}
	if string(datasetAfter) != string(datasetBefore) {
		t.Fatal("zero-row dataset rewrote the last known-good dataset")
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Retraction.DOI != previous.DOI {
		t.Fatalf("items after zero-row response = %#v, err = %v", items, err)
	}
}

func TestRunDueBudgetDenialStopsBeforeRequest(t *testing.T) {
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/budget", 1)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()
	budget := &recordingBudget{err: errors.New("budget exhausted")}
	sentinel := New(Options{
		Store: jobs, Budgets: budget, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
	})
	if err := sentinel.RunDue(context.Background()); err == nil {
		t.Fatal("budget denial succeeded")
	}
	if requests != 0 || budget.acquires != 1 {
		t.Fatalf("requests/budget = %d/%d, want 0/1", requests, budget.acquires)
	}
}
func TestLibraryCatalogEnumeratesFileAndPagedZotero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.bib")
	if err := os.WriteFile(path, []byte(`@article{file,
  title = {File title},
  doi = {https://doi.org/10.1234/from-file}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client := &zotio.Client{Exec: func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		start, err := strconv.Atoi(args[len(args)-1])
		if err != nil {
			return nil, err
		}
		count := zotioPageSize
		if start == zotioPageSize {
			count = 1
		}
		rows := make([]map[string]any, 0, count)
		for i := range count {
			rows = append(rows, map[string]any{"data": map[string]any{
				"DOI":   fmt.Sprintf("10.1234/zotero-%03d", start+i),
				"title": fmt.Sprintf("Zotero title %d", start+i),
			}})
		}
		return json.Marshal(map[string]any{"results": rows})
	}}
	catalog := NewLibraryCatalog([]config.LibrarySource{{
		Name: "export", Kind: config.LibraryKindFile, Path: path,
		Format: "bibtex", Claim: config.LibraryClaimRecordPresent,
	}}, client)
	dois, err := catalog.LibraryDOIs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(dois) != 102 {
		t.Fatalf("calls/DOIs = %d/%d, want 2/102", calls, len(dois))
	}
	if !slices.Contains(dois, "10.1234/from-file") || !slices.Contains(dois, "10.1234/zotero-100") {
		t.Fatalf("enumerated DOIs omit file or second Zotero page")
	}
	if got := catalog.libraryDOITitle("10.1234/from-file"); got != "File title" {
		t.Fatalf("file title = %q", got)
	}
	if got := catalog.libraryDOITitle("10.1234/zotero-100"); got != "Zotero title 100" {
		t.Fatalf("Zotero title = %q", got)
	}
}

func TestSweepExposesRecognizedNotices(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		update     string
		wantNature Nature
	}{
		{name: "retraction", update: "retraction", wantNature: NatureRetraction},
		{name: "correction", update: "correction", wantNature: NatureCorrection},
		{name: "concern", update: "expression-of-concern", wantNature: NatureConcern},
		{name: "none", update: "", wantNature: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := testStore(t)
			addReadyDOI(t, jobs, "10.1234/original", 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.update == "" {
					writeRetractionDataset(t, w, csvNotice{
						title: "Unrelated paper", noticeDOI: "10.2000/unrelated-notice",
						workDOI: "10.1234/unrelated", nature: "retraction",
					})
					return
				}
				writeRetractionDataset(t, w, csvNotice{
					title: "Dataset title", noticeDOI: "10.2000/notice",
					workDOI: "10.1234/original", nature: tc.update,
				})
			}))
			defer server.Close()
			budget := &recordingBudget{}
			notifier := &recordingNotifier{}
			sentinel := New(Options{
				Store: jobs, Budgets: budget, Policy: config.Source{Enabled: true, RatePerSec: 1, Burst: 1},
				Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(), Notifier: notifier,
				Now: func() time.Time { return now },
			})
			if err := sentinel.RunDue(ctx); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			items, err := sentinel.SnapshotItems(ctx, nil)
			if err != nil {
				t.Fatalf("snapshot items: %v", err)
			}
			if tc.wantNature == "" {
				if len(items) != 0 || len(notifier.events) != 0 {
					t.Fatalf("items/events = %#v/%#v, want none", items, notifier.events)
				}
				return
			}
			if len(items) != 1 {
				t.Fatalf("items = %#v, want one", items)
			}
			item := items[0]
			if item.Title != "Library work" {
				t.Fatalf("item title = %q, want local library title", item.Title)
			}
			if item.ID == "" || item.Kind != "retraction" || item.Retraction == nil {
				t.Fatalf("item core = %+v", item)
			}
			if got := item.Retraction; got.DOI != "10.1234/original" || got.Nature != string(tc.wantNature) || !got.NoticedAt.Equal(now) || got.NoticeDOI != "10.2000/notice" {
				t.Fatalf("retraction = %+v", got)
			}
			if len(notifier.events) != 1 || notifier.events[0].Kind != "library.retraction" {
				t.Fatalf("events = %#v", notifier.events)
			}
			if budget.acquires != 1 {
				t.Fatalf("budget acquires = %d, want 1", budget.acquires)
			}
		})
	}
}

func TestSweepUsesCrossrefTitleWhenLibraryTitleUnknown(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/untitled", 1)
	if _, err := jobs.DB().ExecContext(ctx, `UPDATE work_requests SET title = NULL WHERE id = ?`, "wr_retraction_01"); err != nil {
		t.Fatal(err)
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		writeRetractionDataset(t, w, csvNotice{
			title: "Crossref paper title", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/untitled", nature: "retraction",
		})
	}))
	defer server.Close()
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
	})
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %#v, err = %v", items, err)
	}
	if items[0].Title != "Crossref paper title" || requests != 1 {
		t.Fatalf("title/requests = %q/%d, want Crossref title and one lookup", items[0].Title, requests)
	}
}

func TestSnapshotFallsBackForOldCacheWithoutTitle(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	sentinel := New(Options{Store: jobs, DataDir: t.TempDir()})
	now := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)
	finding := Finding{DOI: "10.1234/old", Nature: NatureRetraction, NoticeDOI: "10.2000/notice", NoticedAt: now}
	sentinel.mu.Lock()
	err := sentinel.writeCache(cache{
		Version: cacheVersion, CheckedAt: now, Notices: map[string]Finding{findingKey(finding): finding},
	})
	sentinel.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Title != "Library update notice" {
		t.Fatalf("items = %#v, err = %v", items, err)
	}
}

func TestSweepDeduplicatesReadyDOIAndPersistsNotice(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/duplicate", 1)
	addReadyDOI(t, jobs, "10.1234/duplicate", 2)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		writeRetractionDataset(t, w, csvNotice{
			title: "Dataset title", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/duplicate", nature: "retraction",
		})
	}))
	defer server.Close()
	budget := &recordingBudget{}
	notifier := &recordingNotifier{}
	dataDir := t.TempDir()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	first := New(Options{Store: jobs, Budgets: budget, Policy: config.Source{Enabled: true}, Client: server.Client(), BaseURL: server.URL, DataDir: dataDir, Notifier: notifier, Now: func() time.Time { return now }})
	if err := first.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || budget.acquires != 1 || len(notifier.events) != 1 {
		t.Fatalf("requests/budget/events = %d/%d/%d, want 1/1/1", requests, budget.acquires, len(notifier.events))
	}

	second := New(Options{Store: jobs, Budgets: budget, Policy: config.Source{Enabled: true}, Client: server.Client(), BaseURL: server.URL, DataDir: dataDir, Notifier: notifier, Now: func() time.Time { return now.Add(25 * time.Hour) }})
	if err := second.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if requests != 2 || len(notifier.events) != 1 {
		t.Fatalf("repeat sweep requests/events = %d/%d, want 2/1", requests, len(notifier.events))
	}
	items, err := second.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Retraction == nil || !items[0].Retraction.NoticedAt.Equal(now) {
		t.Fatalf("restart snapshot = %#v, %v", items, err)
	}

	var persisted cache
	data, err := os.ReadFile(filepath.Join(dataDir, cacheFileName))
	if err != nil || json.Unmarshal(data, &persisted) != nil || persisted.Version != cacheVersion || len(persisted.Notices) != 1 {
		t.Fatalf("cache = %#v, read err = %v", persisted, err)
	}
}

func TestAcknowledgedNoticeStaysSilentAfterCacheLoss(t *testing.T) {
	for _, damage := range []string{"removed", "corrupt"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			jobs := testStore(t)
			addReadyDOI(t, jobs, "10.1234/acknowledged", 1)
			addReadyDOI(t, jobs, "10.1234/new", 2)
			notices := []csvNotice{{
				workDOI: "10.1234/acknowledged", noticeDOI: "10.2000/acknowledged", nature: "retraction",
			}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeRetractionDataset(t, w, notices...)
			}))
			defer server.Close()
			dataDir := t.TempDir()
			now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
			notifier := &recordingNotifier{}
			options := Options{
				Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
				Client: server.Client(), BaseURL: server.URL, DataDir: dataDir,
				Notifier: notifier, Now: func() time.Time { return now },
			}
			sentinel := New(options)
			if err := sentinel.RunDue(ctx); err != nil {
				t.Fatal(err)
			}
			if len(notifier.events) != 1 {
				t.Fatalf("first sweep events = %v, want one notice", notifier.events)
			}
			if applied, err := sentinel.AcknowledgeRetraction(ctx, "retraction:10.1234/acknowledged"); err != nil || !applied {
				t.Fatalf("acknowledge = %v, %v", applied, err)
			}
			path := filepath.Join(dataDir, cacheFileName)
			if damage == "removed" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			notices = append(notices, csvNotice{
				workDOI: "10.1234/new", noticeDOI: "10.2000/new", nature: "retraction",
			})
			now = now.Add(25 * time.Hour)
			restarted := New(options)
			if err := restarted.RunDue(ctx); err != nil {
				t.Fatal(err)
			}
			if len(notifier.events) != 2 {
				t.Fatalf("events after cache rebuild = %v, want only the new notice added", notifier.events)
			}
			event := notifier.events[1]
			findings, ok := event.Detail["findings"].([]map[string]any)
			if !ok || event.Count != 1 || len(findings) != 1 || findings[0]["doi"] != "10.1234/new" {
				t.Fatalf("rebuilt cache notification = %#v, want only the unacknowledged notice", event)
			}
			items, err := restarted.SnapshotItems(ctx, nil)
			if err != nil || len(items) != 1 || items[0].Retraction.DOI != "10.1234/new" {
				t.Fatalf("inbox after cache rebuild = %#v, %v; want only the new notice", items, err)
			}
			now = now.Add(time.Minute)
			if err := restarted.RunDue(ctx); err != nil || len(notifier.events) != 2 {
				t.Fatalf("notification repair = %v, events %v; want no reannouncement", err, notifier.events)
			}
		})
	}
}

func TestRunDueIgnoresFutureCacheTimestamps(t *testing.T) {
	for _, field := range []string{"checked_at", "last_fetch_error_at"} {
		t.Run(field, func(t *testing.T) {
			ctx := context.Background()
			jobs := testStore(t)
			addReadyDOI(t, jobs, "10.1234/future-cache", 1)
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				writeRetractionDataset(t, w, csvNotice{
					workDOI: "10.1234/future-cache", noticeDOI: "10.2000/notice", nature: "retraction",
				})
			}))
			defer server.Close()
			now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
			sentinel := New(Options{
				Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
				Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
				Now: func() time.Time { return now },
			})
			cached := cache{Version: cacheVersion, CheckedAt: now.Add(-time.Hour)}
			if field == "checked_at" {
				cached.CheckedAt = now.Add(30 * 24 * time.Hour)
			} else {
				cached.LastFetchErrorAt = now.Add(30 * 24 * time.Hour)
				cached.LastFetchError = "Retraction Watch returned HTTP 503"
			}
			if err := sentinel.writeCache(cached); err != nil {
				t.Fatal(err)
			}
			if err := sentinel.RunDue(ctx); err != nil {
				t.Fatal(err)
			}
			if requests != 1 {
				t.Fatalf("requests = %d, want one fetch despite a future %s", requests, field)
			}
			items, err := sentinel.SnapshotItems(ctx, nil)
			if err != nil || len(items) != 1 || items[0].Retraction.DOI != "10.1234/future-cache" {
				t.Fatalf("inbox after clock rollback = %#v, %v; want the new retraction", items, err)
			}
			if err := sentinel.RunDue(ctx); err != nil || requests != 1 {
				t.Fatalf("fresh repaired cache = %v, requests %d; want no second fetch", err, requests)
			}
		})
	}
}

func TestRunDueBacksOffFailedFetchAfterFutureCacheTimestamp(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/future-cache", 1)
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	client := &recordingHTTPClient{status: http.StatusServiceUnavailable}
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: client, DataDir: t.TempDir(), Now: func() time.Time { return now },
	})
	finding := Finding{DOI: "10.1234/future-cache", Nature: NatureRetraction, NoticedAt: now.Add(-time.Hour)}
	if err := sentinel.writeCache(cache{
		Version: cacheVersion, CheckedAt: now.Add(30 * 24 * time.Hour),
		Notices: map[string]Finding{findingKey(finding): finding},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sentinel.RunDue(ctx); err == nil || client.requests != 1 {
		t.Fatalf("first fetch = %v, requests %d; want one failed attempt", err, client.requests)
	}
	now = now.Add(time.Minute)
	if err := sentinel.RunDue(ctx); err != nil || client.requests != 1 {
		t.Fatalf("backoff pass = %v, requests %d; want no retry", err, client.requests)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || items[0].Retraction.DOI != "10.1234/future-cache" {
		t.Fatalf("inbox after failed fetch = %#v, %v; want the previous notice preserved", items, err)
	}
	now = now.Add(24 * time.Hour)
	if err := sentinel.RunDue(ctx); err == nil || client.requests != 2 {
		t.Fatalf("due retry = %v, requests %d; want a second failed attempt", err, client.requests)
	}
}

// A notice is recomputed from Crossref for as long as the work stays in the
// library, so acknowledging one has to survive the next sweep — but only for
// the notice that was acknowledged.
func TestAcknowledgeHidesNoticeUntilTheNoticeChanges(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/original", 1)
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	nature := "expression-of-concern"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "Dataset title", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/original", nature: nature,
		})
	}))
	defer server.Close()
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(),
		Notifier: &recordingNotifier{}, Now: func() time.Time { return now },
	})
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("initial items = %#v, %v", items, err)
	}
	if got := items[0].Ops; !slices.Contains(got, "dismiss") {
		t.Fatalf("retraction ops = %v, want a dismiss operation", got)
	}

	applied, err := sentinel.AcknowledgeRetraction(ctx, items[0].ID)
	if err != nil || !applied {
		t.Fatalf("acknowledge = %v, %v; want true", applied, err)
	}
	if items, err := sentinel.SnapshotItems(ctx, nil); err != nil || len(items) != 0 {
		t.Fatalf("items after acknowledge = %#v, %v; want none", items, err)
	}
	if applied, err := sentinel.AcknowledgeRetraction(ctx, items[0].ID); err != nil || applied {
		t.Fatalf("repeat acknowledge = %v, %v; want false without an error", applied, err)
	}
	if _, err := sentinel.AcknowledgeRetraction(ctx, "retraction:10.1234/unknown"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("acknowledge of an unknown notice = %v, want sql.ErrNoRows", err)
	}

	// The same notice survives a re-sweep acknowledged.
	now = now.Add(25 * time.Hour)
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if items, err := sentinel.SnapshotItems(ctx, nil); err != nil || len(items) != 0 {
		t.Fatalf("items after re-sweep = %#v, %v; want none", items, err)
	}

	// An escalated nature is a different notice and must surface again, and the
	// superseded acknowledgement must not linger in the database.
	nature = "retraction"
	now = now.Add(25 * time.Hour)
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	escalated, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(escalated) != 1 || escalated[0].Retraction.Nature != "retraction" {
		t.Fatalf("items after escalation = %#v, %v; want the retraction notice", escalated, err)
	}
	if applied, err := sentinel.AcknowledgeRetraction(ctx, items[0].ID); applied || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale concern ID after escalation: %v, %v; want conflict", applied, err)
	}
	var acks int
	if err := jobs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM retraction_acks`).Scan(&acks); err != nil {
		t.Fatal(err)
	}
	if acks != 0 {
		t.Fatalf("acknowledgement rows = %d, want the superseded row pruned", acks)
	}
}

func TestSweepTemporaryAndMalformedResponsesFailClosed(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		temporary bool
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, temporary: true},
		{name: "malformed csv", status: http.StatusOK, body: `{`, temporary: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := testStore(t)
			addReadyDOI(t, jobs, "10.1234/failure", 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			sentinel := New(Options{Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true}, Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir()})
			err := sentinel.RunDue(ctx)
			if err == nil {
				t.Fatal("sweep succeeded")
			}
			var temporary *resolver.TemporaryError
			if errors.As(err, &temporary) != tc.temporary {
				t.Fatalf("temporary = %v for %v, want %v", temporary, err, tc.temporary)
			}
			items, snapshotErr := sentinel.SnapshotItems(ctx, nil)
			if snapshotErr != nil || len(items) != 0 {
				t.Fatalf("items after failed sweep = %#v, %v", items, snapshotErr)
			}
		})
	}
}

// TestIntegrityNoticeCopyNamesARecoverableSurface pins the two forms of scan
// copy: one finding keeps its DOI identity, a whole scan reuses the shared
// integrity vocabulary, and neither leaves the reader without a papio surface
// on which the durable notices can be found.
func TestIntegrityNoticeCopyNamesARecoverableSurface(t *testing.T) {
	retracted := Finding{DOI: "10.1234/one", Nature: NatureRetraction, NoticeDOI: "10.2000/one"}
	corrected := Finding{DOI: "10.1234/two", Nature: NatureCorrection}
	cases := []struct {
		name     string
		findings []Finding
		want     string
	}{
		{name: "one finding with a notice DOI", findings: []Finding{retracted},
			want: "Library retraction notice for DOI 10.1234/one (notice DOI 10.2000/one) — open the papio inbox"},
		{name: "one finding without a notice DOI", findings: []Finding{corrected},
			want: "Library correction notice for DOI 10.1234/two — open the papio inbox"},
		{name: "whole scan", findings: []Finding{retracted, corrected},
			want: "2 library integrity notices — open the papio inbox"},
	}
	for _, tc := range cases {
		if got := integrityNoticeMessage(tc.findings); got != tc.want {
			t.Fatalf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestBulkLookupFailurePreservesNoticesAndRecordsHealth(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/first", 1)
	addReadyDOI(t, jobs, "10.1234/second", 2)
	now := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	previous := Finding{
		DOI: "10.1234/first", Nature: NatureRetraction, NoticeDOI: "10.2000/previous",
		NoticedAt: now.Add(-48 * time.Hour),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	dataDir := t.TempDir()
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: dataDir, Now: func() time.Time { return now },
	})
	sentinel.mu.Lock()
	err := sentinel.writeCache(cache{
		Version: cacheVersion, CheckedAt: now.Add(-sweepEvery), Notices: map[string]Finding{
			findingKey(previous): previous,
		},
	})
	sentinel.mu.Unlock()
	if err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	if err := os.WriteFile(sentinel.datasetPath(), []byte("{"), 0o600); err != nil {
		t.Fatalf("seed corrupt dataset cache: %v", err)
	}

	if err := sentinel.RunDue(ctx); err == nil {
		t.Fatal("all-failed sweep succeeded")
	}

	after, err := os.ReadFile(filepath.Join(dataDir, cacheFileName))
	if err != nil {
		t.Fatalf("read final cache: %v", err)
	}
	var status cache
	if err := json.Unmarshal(after, &status); err != nil {
		t.Fatalf("decode final cache: %v", err)
	}
	got, ok := status.Notices[findingKey(previous)]
	if !ok || got.DOI != previous.DOI || got.NoticeDOI != previous.NoticeDOI {
		t.Fatalf("notices changed after total failure: %#v", status.Notices)
	}
	if status.LastFetchError == "" || !status.LastFetchErrorAt.Equal(now) {
		t.Fatalf("fetch failure was not recorded: %#v", status)
	}
}

func TestSnapshotItemsDoesNotWaitForSweepLookup(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/blocked", 1)
	now := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	previous := Finding{
		DOI: "10.1234/blocked", Nature: NatureRetraction, NoticeDOI: "10.2000/previous",
		NoticedAt: now.Add(-48 * time.Hour),
	}
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
			writeRetractionDataset(t, w, csvNotice{
				title: "Unrelated paper", noticeDOI: "10.2000/unrelated-notice",
				workDOI: "10.1234/unrelated", nature: "retraction",
			})
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(), Now: func() time.Time { return now },
	})
	sentinel.mu.Lock()
	err := sentinel.writeCache(cache{
		Version: cacheVersion, CheckedAt: now.Add(-sweepEvery), Notices: map[string]Finding{
			findingKey(previous): previous,
		},
	})
	sentinel.mu.Unlock()
	if err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	sweepDone := make(chan error, 1)
	go func() { sweepDone <- sentinel.RunDue(ctx) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("sweep did not begin lookup")
	}

	type snapshotResult struct {
		items int
		err   error
	}
	snapshotDone := make(chan snapshotResult, 1)
	go func() {
		items, err := sentinel.SnapshotItems(ctx, nil)
		snapshotDone <- snapshotResult{items: len(items), err: err}
	}()
	select {
	case result := <-snapshotDone:
		if result.err != nil || result.items != 1 {
			t.Fatalf("snapshot while sweeping = %+v", result)
		}
	case <-time.After(time.Second):
		close(release)
		sweepErr := <-sweepDone
		<-snapshotDone
		t.Fatalf("snapshot waited for lookup (sweep: %v)", sweepErr)
	}
	close(release)
	if err := <-sweepDone; err != nil {
		t.Fatalf("sweep: %v", err)
	}
}

func TestSweepRespectsDisabledPolicyAndBudget(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/budget", 1)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()

	disabled := New(Options{Store: jobs, Budgets: &recordingBudget{}, Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir()})
	if err := disabled.RunDue(ctx); err != nil || requests != 0 {
		t.Fatalf("disabled sweep/request = %v/%d", err, requests)
	}

	budget := &recordingBudget{err: errors.New("budget exhausted")}
	enabled := New(Options{Store: jobs, Budgets: budget, Policy: config.Source{Enabled: true}, Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir()})
	if err := enabled.RunDue(ctx); err == nil || requests != 0 || budget.acquires != 1 {
		t.Fatalf("budget sweep/request/acquires = %v/%d/%d", err, requests, budget.acquires)
	}
}

func TestSharedNoticeDOIStillSurfacesEachAffectedWork(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)
	shared := "10.2000/shared"

	t.Run("newFindings includes every affected DOI", func(t *testing.T) {
		jobs := testStore(t)
		addReadyDOI(t, jobs, "10.1234/alpha", 1)
		addReadyDOI(t, jobs, "10.1234/beta", 2)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeRetractionDataset(t, w,
				csvNotice{title: "Alpha", noticeDOI: shared, workDOI: "10.1234/alpha", nature: "retraction"},
				csvNotice{title: "Beta", noticeDOI: shared, workDOI: "10.1234/beta", nature: "retraction"},
			)
		}))
		defer server.Close()
		notifier := &recordingNotifier{}
		sentinel := New(Options{
			Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
			Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(), Notifier: notifier,
			Now: func() time.Time { return now },
		})
		if err := sentinel.RunDue(ctx); err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if len(notifier.events) != 1 {
			t.Fatalf("events = %#v, want 1", notifier.events)
		}
		detail, ok := notifier.events[0].Detail["findings"].([]map[string]any)
		if !ok || len(detail) != 2 {
			t.Fatalf("findings detail = %#v, want 2", notifier.events[0].Detail["findings"])
		}
		got := map[string]bool{}
		for _, row := range detail {
			got[row["doi"].(string)] = true
			if row["notice_doi"].(string) != shared {
				t.Fatalf("notice_doi = %q, want %q", row["notice_doi"], shared)
			}
		}
		if !got["10.1234/alpha"] || !got["10.1234/beta"] {
			t.Fatalf("notification DOIs = %#v, want both affected DOIs", got)
		}
		sentinel.mu.Lock()
		cached, _ := sentinel.readCache()
		sentinel.mu.Unlock()
		if len(cached.Notices) != 2 {
			t.Fatalf("cache notices = %d, want 2", len(cached.Notices))
		}
		if _, ok := cached.Notices[findingKey(Finding{DOI: "10.1234/alpha", Nature: NatureRetraction, NoticeDOI: shared})]; !ok {
			t.Fatal("alpha finding missing from cache")
		}
		if _, ok := cached.Notices[findingKey(Finding{DOI: "10.1234/beta", Nature: NatureRetraction, NoticeDOI: shared})]; !ok {
			t.Fatal("beta finding missing from cache")
		}
		items, err := sentinel.SnapshotItems(ctx, nil)
		if err != nil || len(items) != 2 {
			t.Fatalf("snapshot items = %#v, %v; want 2", items, err)
		}
	})

	t.Run("triage snapshot includes every affected DOI", func(t *testing.T) {
		jobs := testStore(t)
		sentinel := New(Options{
			Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
			DataDir: t.TempDir(), Now: func() time.Time { return now },
		})
		a := Finding{DOI: "10.1234/alpha", Nature: NatureRetraction, NoticeDOI: shared, NoticedAt: now}
		b := Finding{DOI: "10.1234/beta", Nature: NatureRetraction, NoticeDOI: shared, NoticedAt: now}
		sentinel.mu.Lock()
		if err := sentinel.writeCache(cache{Version: cacheVersion, CheckedAt: now, Notices: map[string]Finding{findingKey(a): a, findingKey(b): b}}); err != nil {
			sentinel.mu.Unlock()
			t.Fatalf("seed cache: %v", err)
		}
		sentinel.mu.Unlock()
		items, err := sentinel.SnapshotItems(ctx, nil)
		if err != nil || len(items) != 2 {
			t.Fatalf("snapshot items = %#v, %v; want 2", items, err)
		}
		got := map[string]bool{}
		for _, item := range items {
			got[item.Retraction.DOI] = true
		}
		if !got["10.1234/alpha"] || !got["10.1234/beta"] {
			t.Fatalf("snapshot DOIs = %#v, want both", got)
		}
	})
}

func TestGenuineDuplicateCollapsesToOne(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)
	dup := Finding{DOI: "10.1234/alpha", Nature: NatureRetraction, NoticeDOI: "10.2000/shared", NoticedAt: now}

	sentinel := New(Options{
		Store: testStore(t), Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		DataDir: t.TempDir(), Now: func() time.Time { return now },
	})
	sentinel.mu.Lock()
	if err := sentinel.writeCache(cache{
		Version: cacheVersion, CheckedAt: now,
		Notices: map[string]Finding{
			findingKey(dup): dup,
			// Different map key for the same per-work identity; validNotices will
			// reject it, leaving only the canonical entry. Either way SnapshotItems
			// must still surface just one item.
			"alias": dup,
		},
	}); err != nil {
		sentinel.mu.Unlock()
		t.Fatalf("seed cache: %v", err)
	}
	sentinel.mu.Unlock()
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("snapshot items = %#v, %v; want 1", items, err)
	}
	if items[0].Retraction.DOI != dup.DOI || items[0].Retraction.NoticeDOI != dup.NoticeDOI {
		t.Fatalf("retraction = %+v, want %#v", items[0].Retraction, dup)
	}

	// newFindings path: a sweep that re-discovers the same affected DOI with
	// the same notice must be considered already-seen.
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/alpha", 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "Alpha", noticeDOI: "10.2000/shared",
			workDOI: "10.1234/alpha", nature: "retraction",
		})
	}))
	defer server.Close()
	notifier := &recordingNotifier{}
	earlier := now.Add(-24 * time.Hour)
	sentinel2 := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(), Notifier: notifier,
		Now: func() time.Time { return now },
	})
	sentinel2.mu.Lock()
	if err := sentinel2.writeCache(cache{Version: cacheVersion, CheckedAt: earlier, Notices: map[string]Finding{findingKey(dup): {DOI: dup.DOI, Nature: dup.Nature, NoticeDOI: dup.NoticeDOI, NoticedAt: earlier}}}); err != nil {
		sentinel2.mu.Unlock()
		t.Fatalf("seed cache: %v", err)
	}
	sentinel2.mu.Unlock()
	// Advance past sweepEvery so RunDue actually sweeps.
	sentinel2.now = func() time.Time { return earlier.Add(sweepEvery + time.Second) }
	if err := sentinel2.RunDue(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(notifier.events) != 0 {
		t.Fatalf("events = %#v, want none for a genuine duplicate", notifier.events)
	}
}

func TestEmptyAffectedDOIDedupsByNotice(t *testing.T) {
	emptyA := Finding{DOI: "", Nature: NatureRetraction, NoticeDOI: "10.2000/shared", NoticedAt: time.Now()}
	emptyB := Finding{DOI: "", Nature: NatureRetraction, NoticeDOI: "10.2000/shared", NoticedAt: time.Now()}
	if noticeKey(emptyA) != noticeKey(emptyB) {
		t.Fatalf("empty-DOI notice keys differ: %q vs %q", noticeKey(emptyA), noticeKey(emptyB))
	}
	if noticeKey(emptyA) != "10.2000/shared" {
		t.Fatalf("empty-DOI notice key = %q, want the notice DOI alone", noticeKey(emptyA))
	}
	// FindingKey still separates empty-DOI findings from real ones.
	real := Finding{DOI: "10.1234/alpha", Nature: NatureRetraction, NoticeDOI: "10.2000/shared"}
	if findingKey(emptyA) == findingKey(real) {
		t.Fatal("findingKey must distinguish an empty affected DOI from a real one")
	}
}

// TestPreferRanksSeverityAboveNoticeDOI pins which recorded notice a work
// presents when Crossref reports several. A retraction must outrank an
// expression of concern and a correction, and a concern must outrank a
// correction, whatever the notice DOIs sort like. The failure this prevents is
// a retracted work being presented to the operator as a benign correction
// merely because the correction notice DOI sorts first.
func TestPreferRanksSeverityAboveNoticeDOI(t *testing.T) {
	const (
		lowDOI  = "10.2000/aaa"
		highDOI = "10.2000/zzz"
	)
	orderings := []struct {
		name      string
		candidate string
		current   string
	}{
		{name: "candidate notice DOI sorts first", candidate: lowDOI, current: highDOI},
		{name: "notice DOIs identical", candidate: lowDOI, current: lowDOI},
		{name: "candidate notice DOI sorts last", candidate: highDOI, current: lowDOI},
	}
	// Every ordered pair of distinct natures, with the expectation written out
	// rather than derived, so a change of ranking cannot silently agree with a
	// mirrored model.
	pairs := []struct {
		candidate Nature
		current   Nature
		want      bool
	}{
		{candidate: NatureRetraction, current: NatureConcern, want: true},
		{candidate: NatureRetraction, current: NatureCorrection, want: true},
		{candidate: NatureConcern, current: NatureRetraction, want: false},
		{candidate: NatureConcern, current: NatureCorrection, want: true},
		{candidate: NatureCorrection, current: NatureRetraction, want: false},
		{candidate: NatureCorrection, current: NatureConcern, want: false},
	}
	for _, pair := range pairs {
		for _, ordering := range orderings {
			t.Run(fmt.Sprintf("%s_vs_%s/%s", pair.candidate, pair.current, ordering.name), func(t *testing.T) {
				candidate := Finding{DOI: "10.1234/original", Nature: pair.candidate, NoticeDOI: ordering.candidate}
				current := Finding{DOI: "10.1234/original", Nature: pair.current, NoticeDOI: ordering.current}
				if got := prefer(candidate, current); got != pair.want {
					t.Fatalf("prefer(%s %s, %s %s) = %v, want %v", pair.candidate, ordering.candidate, pair.current, ordering.current, got, pair.want)
				}
			})
		}
	}
	// Equal severity breaks the tie on the notice DOI, and an identical notice
	// never displaces itself, so repeated sweeps cannot flap between two
	// notices of the same nature.
	for _, nature := range []Nature{NatureRetraction, NatureConcern, NatureCorrection} {
		t.Run("tie_broken_by_notice_doi/"+string(nature), func(t *testing.T) {
			low := Finding{DOI: "10.1234/original", Nature: nature, NoticeDOI: lowDOI}
			high := Finding{DOI: "10.1234/original", Nature: nature, NoticeDOI: highDOI}
			if !prefer(low, high) {
				t.Fatalf("prefer(%s, %s) = false, want the lower notice DOI to win", lowDOI, highDOI)
			}
			if prefer(high, low) {
				t.Fatalf("prefer(%s, %s) = true, want the lower notice DOI to keep its place", highDOI, lowDOI)
			}
			if prefer(low, low) {
				t.Fatal("prefer(x, x) = true; an identical notice must not displace itself")
			}
		})
	}
}

// TestPreferPresentsRetractionWhenAWorkHasSeveralNotices runs the same choice
// through a whole sweep: Crossref reports a correction, a concern and a
// retraction for one work, and the retraction notice DOI deliberately sorts
// last. The operator must still be shown "retraction".
func TestPreferPresentsRetractionWhenAWorkHasSeveralNotices(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/original", 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w,
			csvNotice{title: "Original", noticeDOI: "10.2000/aaa-correction", workDOI: "10.1234/original", nature: "correction"},
			csvNotice{title: "Original", noticeDOI: "10.2000/bbb-concern", workDOI: "10.1234/original", nature: "expression-of-concern"},
			csvNotice{title: "Original", noticeDOI: "10.2000/zzz-retraction", workDOI: "10.1234/original", nature: "retraction"},
		)
	}))
	defer server.Close()
	notifier := &recordingNotifier{}
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(), Notifier: notifier,
		Now: func() time.Time { return now },
	})
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil {
		t.Fatalf("snapshot items: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %#v, want exactly one presented notice", items)
	}
	got := items[0].Retraction
	if got == nil {
		t.Fatalf("item = %+v, want a retraction payload", items[0])
	}
	if got.Nature != string(NatureRetraction) || got.NoticeDOI != "10.2000/zzz-retraction" {
		t.Fatalf("presented notice = %+v, want the retraction 10.2000/zzz-retraction", got)
	}
	sentinel.mu.Lock()
	cached, ok := sentinel.readCache()
	sentinel.mu.Unlock()
	if !ok || len(cached.Notices) != 1 {
		t.Fatalf("cache notices = %#v (ok=%v), want only the preferred notice", cached.Notices, ok)
	}
	if _, exists := cached.Notices[findingKey(Finding{DOI: "10.1234/original", Nature: NatureRetraction, NoticeDOI: "10.2000/zzz-retraction"})]; !exists {
		t.Fatalf("cache notices = %#v, want the retraction keyed entry", cached.Notices)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("events = %#v, want one", notifier.events)
	}
	details, isSlice := notifier.events[0].Detail["findings"].([]map[string]any)
	if !isSlice || len(details) != 1 {
		t.Fatalf("findings detail = %#v, want one row", notifier.events[0].Detail["findings"])
	}
	if details[0]["nature"] != NatureRetraction {
		t.Fatalf("notified nature = %#v, want %q", details[0]["nature"], NatureRetraction)
	}
}

// TestParseRetryAfterClampsHugeValues reuses the canonical resolver table so
// this copy of parseRetryAfter cannot drift from the seven siblings.
func TestParseRetryAfterClampsHugeValues(t *testing.T) {
	resolvertest.CheckParseRetryAfterClampsHugeValues(t, parseRetryAfter)
}

// TestParseRetryAfterSeconds covers numeric Retry-After header variants.
func TestParseRetryAfterSeconds(t *testing.T) {
	now := time.Now()
	seconds := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "thirty seconds", value: "30", want: 30 * time.Second},
		{name: "zero seconds", value: "0", want: 0},
		{name: "padded seconds", value: " 30 ", want: 30 * time.Second},
		{name: "negative seconds are ignored", value: "-5", want: 0},
		{name: "garbage", value: "soon", want: 0},
	}
	for _, tc := range seconds {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRetryAfter(tc.value, now); got != tc.want {
				t.Fatalf("parseRetryAfter(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func testStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(context.Background(), storetest.DataDir(t))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func addReadyDOI(t *testing.T, db *store.Store, doi string, index int) {
	t.Helper()
	jobs := &job.Store{S: db}
	id, err := jobs.CreateRequest(context.Background(), fmt.Sprintf("wr_retraction_%02d", index), work.Work{DOI: doi, Title: "Library work"}, "", "", job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any", Resolver: "test", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	sha := fmt.Sprintf("%064x", index)
	if err := jobs.UpsertArtifact(context.Background(), job.Artifact{SHA256: sha, SizeBytes: 1, MIME: "application/pdf", Path: "/tmp/artifact.pdf", IdentityResult: "pass"}); err != nil {
		t.Fatalf("upsert artifact: %v", err)
	}
	for _, transition := range [][2]string{{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}, {job.StateFetching, job.StateValidating}} {
		if err := jobs.Transition(context.Background(), id, transition[0], transition[1], nil); err != nil {
			t.Fatalf("transition %s->%s: %v", transition[0], transition[1], err)
		}
	}
	if err := jobs.Transition(context.Background(), id, job.StateValidating, job.StateReady, nil, job.WithArtifact(sha)); err != nil {
		t.Fatalf("ready transition: %v", err)
	}
}

// TestRetractionNotificationRetriedAfterRouteFailure covers the crash window
// between cache publication and notification delivery: a sweep whose router
// fails must still publish the notice to the inbox, and a restart — even
// before the next sweep is due — must deliver exactly one notification
// without resending it on later sweeps.
func TestRetractionNotificationRetriedAfterRouteFailure(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/original", 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "Dataset title", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/original", nature: "retraction",
		})
	}))
	defer server.Close()
	dataDir := t.TempDir()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	newSentinel := func(notifier *recordingNotifier, at time.Time) *Sentinel {
		return New(Options{
			Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
			Client: server.Client(), BaseURL: server.URL, DataDir: dataDir, Notifier: notifier,
			Now: func() time.Time { return at },
		})
	}
	failing := &recordingNotifier{err: errors.New("desktop unavailable")}
	if err := newSentinel(failing, now).RunDue(ctx); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	if len(failing.events) != 0 {
		t.Fatalf("events after failed route = %d, want none delivered", len(failing.events))
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, cacheFileName))
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	var published cache
	if err := json.Unmarshal(raw, &published); err != nil || len(published.Notices) != 1 {
		t.Fatalf("published cache = %#v, err = %v; want one notice", published, err)
	}
	if published.Notified == nil {
		t.Fatal("published cache carries no delivery markers")
	}
	if items, err := newSentinel(failing, now).SnapshotItems(ctx, nil); err != nil || len(items) != 1 {
		t.Fatalf("inbox after failed route = %#v, %v; want the published notice", items, err)
	}
	// Simulate a restart an hour later, before the next sweep is due.
	restart := &recordingNotifier{}
	if err := newSentinel(restart, now.Add(time.Hour)).RunDue(ctx); err != nil {
		t.Fatalf("restart sweep: %v", err)
	}
	if len(restart.events) != 1 {
		t.Fatalf("events after restart = %d, want exactly one", len(restart.events))
	}
	if got := restart.intents[0].AggregateKey; got != published.ScanID || got == "" {
		t.Fatalf("repair aggregate key = %q, want the publishing sweep %q", got, published.ScanID)
	}
	items, err := newSentinel(restart, now.Add(time.Hour)).SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 || !items[0].Retraction.NoticedAt.Equal(now) {
		t.Fatalf("inbox after restart = %#v, %v; want the notice dated to its first sighting", items, err)
	}
	// The next daily sweep must not resend the delivered notice.
	later := &recordingNotifier{}
	if err := newSentinel(later, now.Add(25*time.Hour)).RunDue(ctx); err != nil {
		t.Fatalf("later sweep: %v", err)
	}
	if len(later.events) != 0 {
		t.Fatalf("events after later sweep = %#v, want none", later.events)
	}
}

// TestSnapshotItemsSurfacesCorruptCache pins the two sides of an unreadable
// notice cache: a missing file before the first sweep reads as an empty
// inbox, but an existing cache that cannot be decoded degrades the triage
// read instead of reporting a false all-clear.
func TestSnapshotItemsSurfacesCorruptCache(t *testing.T) {
	ctx := context.Background()
	fresh := New(Options{
		Store: testStore(t), Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		DataDir: t.TempDir(), Now: time.Now,
	})
	if items, err := fresh.SnapshotItems(ctx, nil); err != nil || len(items) != 0 {
		t.Fatalf("missing cache items = %#v, %v; want empty without an error", items, err)
	}
	jobs := testStore(t)
	addReadyDOI(t, jobs, "10.1234/original", 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "Dataset title", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/original", nature: "retraction",
		})
	}))
	defer server.Close()
	dataDir := t.TempDir()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: dataDir,
		Notifier: &recordingNotifier{}, Now: func() time.Time { return now },
	})
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if items, err := sentinel.SnapshotItems(ctx, nil); err != nil || len(items) != 1 {
		t.Fatalf("healthy items = %#v, %v; want one notice", items, err)
	}
	damaged := []struct {
		name    string
		payload string
	}{
		{name: "truncated JSON", payload: "{invalid json"},
		{name: "empty file", payload: ""},
		{name: "unknown version", payload: `{"version":99,"checked_at":"2026-07-21T12:00:00Z","notices":{}}`},
	}
	for _, tc := range damaged {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dataDir, cacheFileName), []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			items, err := sentinel.SnapshotItems(ctx, nil)
			if err == nil {
				t.Fatalf("damaged cache items = %#v, want an explicit error", items)
			}
			if len(items) != 0 {
				t.Fatalf("damaged cache items = %#v, want none alongside the error", items)
			}
			if _, err := sentinel.AcknowledgeRetraction(ctx, "retraction:10.1234/original"); err == nil || errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("acknowledge over a damaged cache = %v, want the cache error", err)
			}
		})
	}
}

func TestRunDueSweepsStaleTemps(t *testing.T) {
	jobs := testStore(t)
	dir := t.TempDir()
	stale := []string{
		filepath.Join(dir, ".retraction-watch-123"),
		filepath.Join(dir, ".retraction-cache-456"),
	}
	keep := filepath.Join(dir, "unrelated")
	for _, path := range append([]string{keep}, stale...) {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := New(Options{
		Store: jobs, Budgets: &recordingBudget{err: errors.New("budget exhausted")},
		Policy: config.Source{Enabled: true}, DataDir: dir,
	})
	_ = sentinel.RunDue(context.Background())
	for _, path := range stale {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("stale temp %s survived: %v", path, err)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
}

// A truncated library export is an incomplete read, never a smaller library:
// the sweep keeps the previous notices, keeps their acknowledgements, and
// records the condition as a fetch error instead of passing.
func TestTruncatedLibraryExportKeepsNoticesAndAcks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	exportPath := filepath.Join(dir, "library.bib")
	const exportBody = "@article{only,\n  title = {Only paper},\n  doi = {10.1234/library-only},\n}\n"
	if err := os.WriteFile(exportPath, []byte(exportBody), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := NewLibraryCatalog([]config.LibrarySource{{
		Name: "export", Kind: config.LibraryKindFile, Path: exportPath,
		Format: "bibtex", Claim: config.LibraryClaimRecordPresent,
	}}, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "Dataset title", noticeDOI: "10.2000/notice",
			workDOI: "10.1234/library-only", nature: "retraction",
		})
	}))
	defer server.Close()
	dataDir := t.TempDir()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	notifier := &recordingNotifier{}
	jobs := testStore(t)
	newSentinel := func() *Sentinel {
		return New(Options{
			Store: jobs, Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
			Client: server.Client(), BaseURL: server.URL, DataDir: dataDir,
			Notifier: notifier, Scope: config.RetractionScopeLibrary, LibraryDOIs: catalog,
			Now: func() time.Time { return now },
		})
	}
	readNotices := func() (cache, bool) {
		sentinel := newSentinel()
		sentinel.mu.Lock()
		defer sentinel.mu.Unlock()
		return sentinel.readCache()
	}
	ackCount := func() int {
		var count int
		if err := jobs.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM retraction_acks`).Scan(&count); err != nil {
			t.Fatalf("count acks: %v", err)
		}
		return count
	}
	if err := newSentinel().RunDue(ctx); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	first, ok := readNotices()
	if !ok || len(first.Notices) != 1 {
		t.Fatalf("first cache = %#v, ok = %v; want one notice", first, ok)
	}
	var noticedAt time.Time
	for _, finding := range first.Notices {
		noticedAt = finding.NoticedAt
	}
	if noticedAt.IsZero() {
		t.Fatal("first notice carries no noticed-at date")
	}
	if len(notifier.events) != 1 {
		t.Fatalf("events after first sweep = %d, want exactly one", len(notifier.events))
	}
	items, err := newSentinel().SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("inbox after first sweep = %#v, %v; want one notice", items, err)
	}
	applied, err := newSentinel().AcknowledgeRetraction(ctx, items[0].ID)
	if err != nil || !applied {
		t.Fatalf("acknowledge library notice = %v, %v", applied, err)
	}
	if got := ackCount(); got != 1 {
		t.Fatalf("acks after acknowledge = %d, want 1", got)
	}

	// Sweep 2 reads the export while it is truncated to zero bytes.
	if err := os.WriteFile(exportPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Hour)
	if err := newSentinel().RunDue(ctx); err != nil {
		t.Fatalf("truncated sweep: %v", err)
	}
	second, ok := readNotices()
	if !ok || len(second.Notices) != 1 {
		t.Fatalf("truncated cache = %#v, ok = %v; want the previous notice kept", second, ok)
	}
	if second.LastFetchError == "" {
		t.Fatal("truncated sweep recorded no fetch error, so doctor would still pass")
	}
	if got := ackCount(); got != 1 {
		t.Fatalf("acks after truncated sweep = %d, want the acknowledgement kept", got)
	}
	if items, err := newSentinel().SnapshotItems(ctx, nil); err != nil || len(items) != 0 {
		t.Fatalf("inbox after truncated sweep = %#v, %v; want nothing (still acknowledged)", items, err)
	}
	if len(notifier.events) != 1 {
		t.Fatalf("events after truncated sweep = %d, want no re-notification", len(notifier.events))
	}

	// Sweep 3 reads the restored export: the notice returns without a new
	// notification and keeps its original noticed-at date.
	if err := os.WriteFile(exportPath, []byte(exportBody), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Hour)
	if err := newSentinel().RunDue(ctx); err != nil {
		t.Fatalf("restored sweep: %v", err)
	}
	third, ok := readNotices()
	if !ok || len(third.Notices) != 1 {
		t.Fatalf("restored cache = %#v, ok = %v; want one notice", third, ok)
	}
	for _, finding := range third.Notices {
		if !finding.NoticedAt.Equal(noticedAt) {
			t.Fatalf("restored NoticedAt = %v, want the original %v", finding.NoticedAt, noticedAt)
		}
	}
	if len(notifier.events) != 1 {
		t.Fatalf("events after restored sweep = %d, want no re-notification of an acknowledged notice", len(notifier.events))
	}
}

func TestSnapshotOmitsLinkForDotSegmentDOI(t *testing.T) {
	ctx := context.Background()
	jobs := testStore(t)
	sentinel := New(Options{Store: jobs, DataDir: t.TempDir()})
	now := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)
	finding := Finding{DOI: "10.1234/../10.5555/x", Nature: NatureRetraction, NoticeDOI: "10.2000/notice", NoticedAt: now}
	sentinel.mu.Lock()
	err := sentinel.writeCache(cache{
		Version: cacheVersion, CheckedAt: now, Notices: map[string]Finding{findingKey(finding): finding},
	})
	sentinel.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	items, err := sentinel.SnapshotItems(ctx, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %#v, err = %v", items, err)
	}
	if len(items[0].Links) != 0 {
		t.Fatalf("links = %+v, want none for a dot-segment DOI", items[0].Links)
	}
	if slices.Contains(items[0].Ops, "open") {
		t.Fatalf("ops = %+v, want no open op without a link", items[0].Ops)
	}
}

func TestWriteCacheRefusesCacheReaderRejects(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sentinel := New(Options{Policy: config.Source{Enabled: true}, DataDir: t.TempDir(), Now: func() time.Time { return now }})
	good := Finding{DOI: "10.1000/a", Nature: NatureRetraction, NoticedAt: now}
	sentinel.mu.Lock()
	defer sentinel.mu.Unlock()
	if err := sentinel.writeCache(cache{Version: cacheVersion, CheckedAt: now, Notices: map[string]Finding{findingKey(good): good}}); err != nil {
		t.Fatal(err)
	}
	huge := good
	huge.Title = strings.Repeat("x", int(maxCacheBody))
	if err := sentinel.writeCache(cache{Version: cacheVersion, CheckedAt: now, Notices: map[string]Finding{findingKey(huge): huge}}); err == nil {
		t.Fatal("oversized cache written")
	}
	many := make(map[string]Finding, maxNotices+1)
	for i := range maxNotices + 1 {
		f := Finding{DOI: fmt.Sprintf("10.1000/%d", i), Nature: good.Nature, NoticedAt: now}
		many[findingKey(f)] = f
	}
	if err := sentinel.writeCache(cache{Version: cacheVersion, CheckedAt: now, Notices: many}); err == nil {
		t.Fatal("over-count cache written")
	}
	if cached, ok, err := sentinel.readCacheDetailed(); err != nil || !ok || len(cached.Notices) != 1 {
		t.Fatalf("prior cache lost: ok=%v err=%v", ok, err)
	}
}

func TestIncompleteSweepWithFullCachePublishesAndNotifiesNewNotice(t *testing.T) {
	ctx := context.Background()
	client := &zotio.Client{Exec: func(_ context.Context, args ...string) ([]byte, error) {
		start, err := strconv.Atoi(args[len(args)-1])
		if err != nil {
			return nil, err
		}
		rows := make([]map[string]any, 0, zotioPageSize)
		for i := range zotioPageSize {
			rows = append(rows, map[string]any{"data": map[string]any{"DOI": fmt.Sprintf("10.1234/z-%04d", start+i)}})
		}
		return json.Marshal(map[string]any{"results": rows})
	}}
	catalog := NewLibraryCatalog(nil, client)
	catalog.maxPages = 2
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeRetractionDataset(t, w, csvNotice{
			title: "T", noticeDOI: "10.2000/notice", workDOI: "10.1234/z-0001", nature: "Retraction",
		})
	}))
	defer server.Close()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	notifier := &recordingNotifier{}
	sentinel := New(Options{
		Store: testStore(t), Budgets: &recordingBudget{}, Policy: config.Source{Enabled: true},
		Client: server.Client(), BaseURL: server.URL, DataDir: t.TempDir(), Notifier: notifier,
		Scope: config.RetractionScopeLibrary, LibraryDOIs: catalog, Now: func() time.Time { return now },
	})
	old := make(map[string]Finding, maxNotices)
	notified := make(map[string]bool, maxNotices)
	for i := range maxNotices {
		f := Finding{DOI: fmt.Sprintf("10.1000/old-%04d", i), Nature: NatureRetraction, NoticedAt: now.Add(-48 * time.Hour), Title: "old"}
		old[findingKey(f)] = f
		notified[findingKey(f)] = true
	}
	sentinel.mu.Lock()
	err := sentinel.writeCache(cache{Version: cacheVersion, CheckedAt: now.Add(-48 * time.Hour), ScanID: "scan:1", Notices: old, Notified: notified})
	sentinel.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := sentinel.RunDue(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	sentinel.mu.Lock()
	cached, ok := sentinel.readCache()
	sentinel.mu.Unlock()
	if !ok || !cached.Truncated || len(cached.Notices) != maxNotices {
		t.Fatalf("cache ok=%v truncated=%v notices=%d, want truncated cache of %d", ok, cached.Truncated, len(cached.Notices), maxNotices)
	}
	if _, found := cached.Notices[findingKey(Finding{DOI: "10.1234/z-0001", Nature: NatureRetraction, NoticeDOI: "10.2000/notice"})]; !found {
		t.Fatal("new notice not published")
	}
	if len(notifier.events) != 1 {
		t.Fatalf("events = %d, want one for the new notice", len(notifier.events))
	}
}

func TestFitNoticesTrimsTitlesBeforeDropping(t *testing.T) {
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	notices := make(map[string]Finding)
	var current []Finding
	for i := range 40 {
		f := Finding{DOI: fmt.Sprintf("10.1000/t-%04d", i), Nature: NatureRetraction, NoticedAt: now, Title: strings.Repeat("é", 40000)}
		notices[findingKey(f)] = f
		current = append(current, f)
	}
	out, truncated := fitNotices(notices, current)
	if truncated || len(out) != 40 {
		t.Fatalf("titles trimming should keep all notices: truncated=%v len=%d", truncated, len(out))
	}
	data, _ := json.Marshal(cache{Version: cacheVersion, Notices: out})
	if int64(len(data)) > maxCacheBody {
		t.Fatalf("fitted cache is %d bytes", len(data))
	}
}
