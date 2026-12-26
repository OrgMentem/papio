// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

// missingForKeys narrows a fake's missing-PDF queue to the asked keys, the
// way zotio answers a keyed missing-PDF read.
func missingForKeys(items []MissingPDFItem, keys []string) []MissingPDFItem {
	out := []MissingPDFItem{}
	for _, item := range items {
		if slices.Contains(keys, item.Key) {
			out = append(out, item)
		}
	}
	return out
}

type fakeCLI struct {
	collection string
	limit      int
	keys       []string
	items      []MissingPDFItem
	details    map[string]*Item
	find       map[string]json.RawMessage
	syncErr    error
	syncCalls  int
}

func (f *fakeCLI) Preflight(context.Context) (*PreflightResult, error) {
	return &PreflightResult{Executable: "zotio", Version: "1.0.0"}, nil
}
func (f *fakeCLI) MissingPDF(_ context.Context, collection string, limit int) ([]MissingPDFItem, error) {
	f.collection, f.limit = collection, limit
	return append([]MissingPDFItem(nil), f.items...), nil
}
func (f *fakeCLI) MissingPDFKeys(_ context.Context, keys []string) ([]MissingPDFItem, error) {
	f.keys = append(f.keys, keys...)
	return missingForKeys(f.items, keys), nil
}
func (f *fakeCLI) GetItem(_ context.Context, key string) (*Item, error) {
	item, ok := f.details[key]
	if !ok {
		return nil, fmt.Errorf("missing item %s", key)
	}
	copy := *item
	return &copy, nil
}
func (f *fakeCLI) Sync(context.Context) error {
	f.syncCalls++
	return f.syncErr
}
func (f *fakeCLI) RunJSON(_ context.Context, args ...string) (json.RawMessage, error) {
	if len(args) >= 5 && strings.Join(args[:3], " ") == "--agent items find" {
		key := strings.TrimPrefix(args[3], "--") + ":" + args[4]
		if raw := f.find[key]; raw != nil {
			return raw, nil
		}
		return json.RawMessage("[]"), nil
	}
	return nil, fmt.Errorf("unexpected RunJSON %q", args)
}

type fakeSubmitter struct {
	requests []protocol.WorkRequest
}

func (f *fakeSubmitter) SubmitWithAutoImport(_ context.Context, request protocol.WorkRequest, _ *bool) (string, error) {
	f.requests = append(f.requests, request)
	return "job_" + request.ZotioItemKey, nil
}

type existingJobSubmitter struct {
	calls int
}

func (s *existingJobSubmitter) SubmitWithAutoImport(context.Context, protocol.WorkRequest, *bool) (string, error) {
	s.calls++
	return "job_existing_live", nil
}

// takenSubmitter refuses the item's first request id as naming other work.
type takenSubmitter struct{ fakeSubmitter }

func (s *takenSubmitter) SubmitWithAutoImport(ctx context.Context, request protocol.WorkRequest, autoImport *bool) (string, error) {
	if request.RequestID == "request_zotio_"+request.ZotioItemKey {
		return "", fmt.Errorf("%w: taken", job.ErrRequestIDReused)
	}
	return s.fakeSubmitter.SubmitWithAutoImport(ctx, request, autoImport)
}

// An item whose DOI was corrected in Zotero must still queue.
func TestQueueMissingPDFGivesACorrectedItemItsOwnRequestID(t *testing.T) {
	cli := &fakeCLI{items: []MissingPDFItem{{Key: "AB12CD34", Title: "Corrected", DOI: "10.1000/corrected"}}}
	submitter := &takenSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter}
	var ids []string
	for range 2 {
		result, err := service.QueueMissingPDF(context.Background(), QueueOptions{})
		if err != nil || len(result.Queued) != 1 {
			t.Fatalf("queue = %+v, %v", result, err)
		}
		ids = append(ids, result.Queued[0].RequestID)
	}
	if ids[0] == "request_zotio_AB12CD34" || ids[0] != ids[1] || submitter.requests[0].Validate() != nil {
		t.Fatalf("request ids = %v, want one stable valid id of the corrected identity", ids)
	}
}

func TestQueueMissingPDFSubmitsDeterministicRequestsAndSkipsUnidentified(t *testing.T) {
	cli := &fakeCLI{
		items: []MissingPDFItem{
			{Key: "AB12CD34", Title: "DOI paper", DOI: "https://doi.org/10.1000/One"},
			{Key: "EF56GH78", Title: "Tuple paper"},
			{Key: "JK90LM12", Title: "Incomplete"},
		},
		details: map[string]*Item{
			"EF56GH78": {Key: "EF56GH78", Title: "Tuple paper", Authors: []string{"Ada Lovelace"}, Year: 2024},
			"JK90LM12": {Key: "JK90LM12", Title: "Incomplete"},
		},
	}
	submitter := &fakeSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter}
	maxCost := 2.5
	result, err := service.QueueMissingPDF(context.Background(), QueueOptions{
		Collection:     "ZX98YU76",
		Limit:          12,
		DesiredVersion: "published",
		MaxCostUSD:     &maxCost,
		SourcesDeny:    []string{" unpaywall "},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cli.collection != "ZX98YU76" || cli.limit != 0 {
		t.Fatalf("complete-scan args = (%q,%d)", cli.collection, cli.limit)
	}
	if len(result.Queued) != 2 || len(result.Skipped) != 1 || len(submitter.requests) != 2 {
		t.Fatalf("result = %+v requests=%+v", result, submitter.requests)
	}
	first := submitter.requests[0]
	if first.RequestID != "request_zotio_AB12CD34" || first.ZotioItemKey != "AB12CD34" || first.Identifiers == nil || first.Identifiers.DOI != "10.1000/one" {
		t.Fatalf("DOI request = %+v", first)
	}
	second := submitter.requests[1]
	if second.RequestID != "request_zotio_EF56GH78" || second.Title != "Tuple paper" || second.Year != 2024 || len(second.Authors) != 1 {
		t.Fatalf("tuple request = %+v", second)
	}
	if second.DesiredVersion != "published" || second.MaxCostUSD == nil || *second.MaxCostUSD != 2.5 || len(second.SourcesDeny) != 1 || second.SourcesDeny[0] != "unpaywall" {
		t.Fatalf("policy propagation = %+v", second)
	}
	if result.Skipped[0].ZotioItemKey != "JK90LM12" || result.Skipped[0].Reason == "" {
		t.Fatalf("skipped = %+v", result.Skipped)
	}
}

func TestQueueMissingPDFTreatsDeduplicatedJobAsSuccess(t *testing.T) {
	cli := &fakeCLI{
		items: []MissingPDFItem{{
			Key: "AB12CD34", Title: "Queued elsewhere", DOI: "10.1000/queued-elsewhere",
		}},
	}
	submitter := &existingJobSubmitter{}
	result, err := (&Service{CLI: cli, Submitter: submitter}).QueueMissingPDF(context.Background(), QueueOptions{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if submitter.calls != 1 || len(result.Queued) != 1 || result.Queued[0].JobID != "job_existing_live" {
		t.Fatalf("deduplicated queue result = %+v calls=%d", result, submitter.calls)
	}
}

// A DOI-bearing queue row must still carry the Zotero item's creators/year: the
// missing-PDF list row omits them, so the request is enriched from GetItem.
// Regression for authorless `--from-zotio` requests that broke bundle export.
func TestQueueMissingPDFEnrichesDOIItemsWithAuthors(t *testing.T) {
	cli := &fakeCLI{
		items: []MissingPDFItem{
			{Key: "AB12CD34", Title: "list-row title", DOI: "https://doi.org/10.1000/One"},
		},
		details: map[string]*Item{
			"AB12CD34": {Key: "AB12CD34", Title: "canonical title", Authors: []string{"Lee, John D.", "See, Katrina A."}, Year: 2004},
		},
	}
	submitter := &fakeSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter}
	if _, err := service.QueueMissingPDF(context.Background(), QueueOptions{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if len(submitter.requests) != 1 {
		t.Fatalf("requests = %+v", submitter.requests)
	}
	req := submitter.requests[0]
	if req.Identifiers == nil || req.Identifiers.DOI != "10.1000/one" {
		t.Fatalf("DOI not anchored: %+v", req.Identifiers)
	}
	if len(req.Authors) != 2 || req.Authors[0] != "Lee, John D." || req.Year != 2004 {
		t.Fatalf("authors/year not enriched from item: authors=%v year=%d", req.Authors, req.Year)
	}
	if req.Title != "canonical title" {
		t.Fatalf("title not refreshed from item: %q", req.Title)
	}
}

// When the item lookup misses, a DOI row still queues (DOI-anchored), never
// erroring — enrichment is best-effort, not a new hard dependency.
func TestQueueMissingPDFDOIItemQueuesWhenItemLookupMisses(t *testing.T) {
	cli := &fakeCLI{
		items: []MissingPDFItem{
			{Key: "AB12CD34", Title: "list-row title", DOI: "https://doi.org/10.1000/One"},
		},
	}
	submitter := &fakeSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter}
	if _, err := service.QueueMissingPDF(context.Background(), QueueOptions{Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if len(submitter.requests) != 1 {
		t.Fatalf("requests = %+v", submitter.requests)
	}
	req := submitter.requests[0]
	if req.Identifiers == nil || req.Identifiers.DOI != "10.1000/one" {
		t.Fatalf("DOI not anchored on lookup miss: %+v", req.Identifiers)
	}
	if len(req.Authors) != 0 || req.Title != "list-row title" {
		t.Fatalf("expected DOI-only fallback: authors=%v title=%q", req.Authors, req.Title)
	}
}

func TestQueueMissingPDFDefaultsLimitAndDesiredVersion(t *testing.T) {
	items := make([]MissingPDFItem, 26)
	for i := range items {
		items[i] = MissingPDFItem{
			Key:   fmt.Sprintf("ITEM%04d", i),
			Title: "Paper",
			DOI:   "10.1000/default",
		}
	}
	cli := &fakeCLI{items: items}
	submitter := &fakeSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter}
	result, err := service.QueueMissingPDF(context.Background(), QueueOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cli.limit != 0 || len(result.Queued) != 25 || result.Preflight.Version != "1.0.0" {
		t.Fatalf("limit=%d queued=%d preflight=%+v", cli.limit, len(result.Queued), result.Preflight)
	}
	if got := submitter.requests[0].DesiredVersion; got != "any" {
		t.Errorf("desired version = %q, want %q", got, "any")
	}
}

func TestLookupWorksUnconfiguredDegradesToNotOwned(t *testing.T) {
	result, err := (&Service{}).LookupWorks(context.Background(), LookupWorksRequest{Works: []LookupWork{
		{DOI: "10.1000/anything"},
		{ArXiv: "arXiv:2601.12345v2"},
	}})
	if err != nil {
		t.Fatalf("unconfigured lookup must degrade, not error: %v", err)
	}
	if len(result.Works) != 2 {
		t.Fatalf("works = %d, want 2", len(result.Works))
	}
	for i, ownership := range result.Works {
		if ownership.Status != OwnershipNotOwned {
			t.Fatalf("work %d status = %q, want not_owned", i, ownership.Status)
		}
	}
	if result.StalenessWarning != "Zotio is not configured; ownership was not checked" {
		t.Fatalf("staleness warning = %q", result.StalenessWarning)
	}
	if _, err := (&Service{}).LookupWorks(context.Background(), LookupWorksRequest{}); err == nil {
		t.Fatal("empty request must still error on bounds")
	}
}

func TestLookupWorksClassifiesOwnedPDFMissingPDFAndNewWork(t *testing.T) {
	cli := &fakeCLI{
		items: []MissingPDFItem{{Key: "MISS0001"}},
		find: map[string]json.RawMessage{
			"doi:10.1000/with-pdf": json.RawMessage(`[{"key":"PDF00001","data":{}}]`),
			"doi:10.1000/missing":  json.RawMessage(`[{"key":"MISS0001","data":{}}]`),
			"arxiv:2601.12345v2":   json.RawMessage(`[]`),
		},
		syncErr: errors.New("offline"),
	}
	result, err := (&Service{CLI: cli}).LookupWorks(context.Background(), LookupWorksRequest{Works: []LookupWork{
		{DOI: "10.1000/with-pdf"},
		{DOI: "10.1000/missing"},
		{ArXiv: "arXiv:2601.12345v2"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if cli.syncCalls != 1 || !slices.Equal(cli.keys, []string{"MISS0001", "PDF00001"}) {
		t.Fatalf("mirror calls = sync:%d keyed missing-PDF read:%v", cli.syncCalls, cli.keys)
	}
	if result.StalenessWarning == "" {
		t.Fatal("missing staleness warning after failed sync")
	}
	want := []WorkOwnership{
		{Status: OwnershipOwnedWithPDF, ItemKey: "PDF00001"},
		{Status: OwnershipOwnedMissingPDF, ItemKey: "MISS0001"},
		{Status: OwnershipNotOwned},
	}
	if len(result.Works) != len(want) {
		t.Fatalf("works = %+v", result.Works)
	}
	for i := range want {
		if result.Works[i] != want[i] {
			t.Fatalf("work %d = %+v, want %+v", i, result.Works[i], want[i])
		}
	}
}

// "zotio items find" frames its rows in a {meta,results} envelope, unlike
// "items missing-pdf", which answers a bare array. Every fixture in this file
// used the bare array, so the suite proved a shape this command does not emit
// and papio shipped believing it owned nothing. Captured live from zotio
// 0.19.0: meta carries reason/resource_type/source/synced_at, each result
// carries a top-level key and a data object whose parentItem is absent for a
// parent item.
func TestLookupWorksReadsItemsFindResultEnvelope(t *testing.T) {
	cli := &fakeCLI{
		items: []MissingPDFItem{{Key: "MISS0001"}},
		find: map[string]json.RawMessage{
			"doi:10.1518/hfes.46.1.50_30392": json.RawMessage(`{"meta":{"reason":"local_only","resource_type":"items","source":"local","synced_at":"2026-08-22T09:12:05Z"},"results":[{"data":{"DOI":"10.1518/hfes.46.1.50_30392","citationKey":"leeTrustAutomationDesigning2004a"},"key":"PIXMRSZG"}]}`),
			"doi:10.1000/missing":            json.RawMessage(`{"results":[{"key":"MISS0001","data":{}}]}`),
			"doi:10.1000/attachment-only":    json.RawMessage(`{"results":[{"key":"ATTACH01","data":{"parentItem":"PARENT01"}}]}`),
		},
	}
	result, err := (&Service{CLI: cli}).LookupWorks(context.Background(), LookupWorksRequest{Works: []LookupWork{
		{DOI: "10.1518/hfes.46.1.50_30392"},
		{DOI: "10.1000/missing"},
		{DOI: "10.1000/attachment-only"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []WorkOwnership{
		{Status: OwnershipOwnedWithPDF, ItemKey: "PIXMRSZG"},
		{Status: OwnershipOwnedMissingPDF, ItemKey: "MISS0001"},
		// A row that is only an attachment names no parent this work owns.
		{Status: OwnershipNotOwned},
	}
	for i := range want {
		if result.Works[i] != want[i] {
			t.Fatalf("work %d = %+v, want %+v", i, result.Works[i], want[i])
		}
	}
}

// PMID plumbs through the items-find subprocess path exactly like DOI/arXiv:
// same --agent items find <flag> <value> shape, same ownership classification.
func TestLookupWorksClassifiesOwnedByPMID(t *testing.T) {
	cli := &fakeCLI{
		find: map[string]json.RawMessage{
			"pmid:12345678": json.RawMessage(`[{"key":"PMID0001","data":{}}]`),
		},
	}
	result, err := (&Service{CLI: cli}).LookupWorks(context.Background(), LookupWorksRequest{Works: []LookupWork{
		{PMID: "12345678"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := WorkOwnership{Status: OwnershipOwnedWithPDF, ItemKey: "PMID0001"}
	if len(result.Works) != 1 || result.Works[0] != want {
		t.Fatalf("works = %+v, want [%+v]", result.Works, want)
	}
}

// keyedLookupCLI answers the MissingPDFKeys path with per-batch fixtures and
// counts the calls, so a key set over the 50-key command bound must arrive as
// several calls. MissingPDF falls back to an error: reaching it means the
// service did not take the keyed path.
type keyedLookupCLI struct {
	fakeCLI
	missingByKey map[string]bool
	keyCalls     [][]string
}

func (c *keyedLookupCLI) MissingPDFKeys(_ context.Context, keys []string) ([]MissingPDFItem, error) {
	c.keyCalls = append(c.keyCalls, append([]string(nil), keys...))
	var missing []MissingPDFItem
	for _, key := range keys {
		if c.missingByKey[key] {
			missing = append(missing, MissingPDFItem{Key: key})
		}
	}
	return missing, nil
}

func (c *keyedLookupCLI) MissingPDF(context.Context, string, int) ([]MissingPDFItem, error) {
	return nil, errors.New("must use MissingPDFKeys for keyed lookups")
}

// A full 50-work batch whose works mostly match two items each crosses the
// 50-key MissingPDFKeys bound. LookupWorks must chunk the key set through
// several calls and still classify every work, instead of failing the whole
// lookup with the command's bounds error.
func TestLookupWorksBatchesOwnedKeysOverFifty(t *testing.T) {
	works := make([]LookupWork, 0, 30)
	find := make(map[string]json.RawMessage, 30)
	missingByKey := map[string]bool{}
	for i := range 30 {
		suffix := strings.ToLower(string(rune('A'+i/26)) + string(rune('A'+i%26)))
		doi := "10.1000/batch" + strings.Repeat("00", 6) + suffix
		a := "B" + strings.Repeat("0", 5) + string(rune('A'+i/26)) + string(rune('A'+i%26))
		b := "C" + strings.Repeat("0", 5) + string(rune('A'+i/26)) + string(rune('A'+i%26))
		find["doi:"+doi] = json.RawMessage(`[{"key":"` + a + `","data":{}},{"key":"` + b + `","data":{}}]`)
		works = append(works, LookupWork{DOI: doi})
		missingByKey[a] = true
		missingByKey[b] = true
	}
	cli := &keyedLookupCLI{missingByKey: missingByKey}
	cli.find = find
	result, err := (&Service{CLI: cli}).LookupWorks(context.Background(), LookupWorksRequest{Works: works})
	if err != nil {
		t.Fatalf("LookupWorks with 60 owned keys = %v, want chunked calls and no error", err)
	}
	if len(cli.keyCalls) < 2 {
		t.Fatalf("MissingPDFKeys calls = %d, want at least 2 batches for 60 keys", len(cli.keyCalls))
	}
	for _, batch := range cli.keyCalls {
		if len(batch) > 50 {
			t.Fatalf("MissingPDFKeys batch of %d keys exceeds the 50-key bound", len(batch))
		}
	}
	for i, w := range result.Works {
		if w.Status != OwnershipOwnedMissingPDF {
			t.Fatalf("work %d = %+v, want owned-missing-PDF", i, w)
		}
	}
}

// Regression: repeat backfill runs re-counted items whose deterministic
// request already had a live job, turning stuck jobs into recurring
// "queued 1" notifications. Live requests must report as skipped.
func TestQueueMissingPDFSkipsItemsWithLiveJobs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	seed := func(requestID, jobID, state string) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO work_requests (id, created_at) VALUES (?, '2026-07-20T00:00:00Z')`, requestID); err != nil {
			t.Fatalf("seed request: %v", err)
		}
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO jobs (id, work_request_id, state, policy_json, created_at, updated_at)
			 VALUES (?, ?, ?, '{}', '2026-07-20T00:00:00Z', '2026-07-20T00:00:00Z')`,
			jobID, requestID, state); err != nil {
			t.Fatalf("seed job: %v", err)
		}
	}
	// LIVEKEY01 has an in-flight job; DONEKEY01's only job is terminal.
	seed("request_zotio_LIVEKEY01", "job_live", "awaiting_human")
	seed("request_zotio_DONEKEY01", "job_done", "failed")

	cli := &fakeCLI{items: []MissingPDFItem{
		{Key: "LIVEKEY01", Title: "Stuck paper", DOI: "10.1000/live"},
		{Key: "DONEKEY01", Title: "Retryable paper", DOI: "10.1000/done"},
	}}
	submitter := &fakeSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter, Store: st}

	result, err := service.QueueMissingPDF(ctx, QueueOptions{Limit: 1})
	if err != nil {
		t.Fatalf("QueueMissingPDF: %v", err)
	}
	if cli.limit != 0 {
		t.Fatalf("missing-PDF limit = %d, want complete scan", cli.limit)
	}
	if len(result.Queued) != 1 || result.Queued[0].ZotioItemKey != "DONEKEY01" {
		t.Fatalf("queued = %+v, want only DONEKEY01", result.Queued)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].ZotioItemKey != "LIVEKEY01" {
		t.Fatalf("skipped = %+v, want only LIVEKEY01", result.Skipped)
	}
	if want := "already queued as job_live"; result.Skipped[0].Reason != want {
		t.Fatalf("skip reason = %q, want %q", result.Skipped[0].Reason, want)
	}
	if len(submitter.requests) != 1 || submitter.requests[0].RequestID != "request_zotio_DONEKEY01" {
		t.Fatalf("submitted = %+v, want only the terminal-job item", submitter.requests)
	}
}

func TestQueueMissingPDFBoundsSkippedOutputWhileScanning(t *testing.T) {
	cli := &fakeCLI{items: []MissingPDFItem{
		{Key: "SKIPKEY01", Title: "Invalid DOI", DOI: "not a DOI"},
		{Key: "SKIPKEY02", Title: "Also invalid", DOI: "still not a DOI"},
		{Key: "QUEUEKEY1", Title: "Queue me", DOI: "10.1000/queue"},
	}}
	submitter := &fakeSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter}

	result, err := service.QueueMissingPDF(context.Background(), QueueOptions{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if cli.limit != 0 {
		t.Fatalf("missing-PDF limit = %d, want complete scan", cli.limit)
	}
	if len(result.Queued) != 1 || result.Queued[0].ZotioItemKey != "QUEUEKEY1" {
		t.Fatalf("queued = %+v, want only QUEUEKEY1", result.Queued)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].ZotioItemKey != "SKIPKEY01" {
		t.Fatalf("skipped = %+v, want bounded output beginning with SKIPKEY01", result.Skipped)
	}
	if len(submitter.requests) != 1 || submitter.requests[0].ZotioItemKey != "QUEUEKEY1" {
		t.Fatalf("submitted = %+v, want only QUEUEKEY1", submitter.requests)
	}
}

// Unavailable outcomes park an item for the configured recheck window instead
// of retrying every backfill cadence (availability drifts upward: green-OA
// deposits, holdings changes, new adapters). A stale verdict re-queues; a
// disabled window (zero) preserves the historical retry-every-run behavior.
func TestQueueMissingPDFUnavailableCooldown(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)
	seed := func(requestID, jobID, terminalReason string, decided time.Time) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO work_requests (id, created_at) VALUES (?, '2026-07-01T00:00:00Z')`, requestID); err != nil {
			t.Fatalf("seed request: %v", err)
		}
		if _, err := st.DB().ExecContext(ctx,
			`INSERT INTO jobs (id, work_request_id, state, policy_json, terminal_reason, created_at, updated_at)
			 VALUES (?, ?, 'unavailable', '{}', ?, '2026-07-01T00:00:00Z', ?)`,
			jobID, requestID, terminalReason, decided.Format(time.RFC3339)); err != nil {
			t.Fatalf("seed job: %v", err)
		}
	}
	seed("request_zotio_FRESHKEY1", "job_fresh", "", now.Add(-24*time.Hour))
	seed("request_zotio_STALEKEY1", "job_stale", "", now.Add(-30*24*time.Hour))
	seed("request_zotio_NOIDKEY01", "job_no_identifier", "no_identifier", now.Add(-24*time.Hour))
	// Same exemption, same reason: a mistyped DOI becomes fetchable the moment
	// the user corrects it, so the recheck window must not wall the item off.
	seed("request_zotio_BADDOIKEY", "job_doi_not_registered", "doi_not_registered", now.Add(-24*time.Hour))

	cli := &fakeCLI{items: []MissingPDFItem{
		{Key: "FRESHKEY1", Title: "Fresh verdict", DOI: "10.1000/fresh"},
		{Key: "STALEKEY1", Title: "Stale verdict", DOI: "10.1000/stale"},
		{Key: "NOIDKEY01", Title: "Corrected identifier", DOI: "10.1000/corrected"},
		{Key: "BADDOIKEY", Title: "Corrected DOI typo", DOI: "10.1000/corrected-typo"},
	}}
	submitter := &fakeSubmitter{}
	service := &Service{
		CLI: cli, Submitter: submitter, Store: st,
		UnavailableRecheck: 14 * 24 * time.Hour,
		Now:                func() time.Time { return now },
	}

	result, err := service.QueueMissingPDF(ctx, QueueOptions{Limit: 5})
	if err != nil {
		t.Fatalf("QueueMissingPDF: %v", err)
	}
	queued := make(map[string]bool, len(result.Queued))
	for _, row := range result.Queued {
		queued[row.ZotioItemKey] = true
	}
	if len(queued) != 3 || !queued["STALEKEY1"] || !queued["NOIDKEY01"] || !queued["BADDOIKEY"] {
		t.Fatalf("queued = %+v, want stale plus both corrected-identifier items", result.Queued)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].ZotioItemKey != "FRESHKEY1" {
		t.Fatalf("skipped = %+v, want only the fresh plain unavailable verdict", result.Skipped)
	}
	if want := "unavailable as of last attempt; recheck in 13d"; result.Skipped[0].Reason != want {
		t.Fatalf("skip reason = %q, want %q", result.Skipped[0].Reason, want)
	}

	// A zero window disables the cool-down entirely.
	submitter.requests = nil
	service.UnavailableRecheck = 0
	result, err = service.QueueMissingPDF(ctx, QueueOptions{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Queued) != 4 || len(result.Skipped) != 0 {
		t.Fatalf("disabled cool-down result = %+v", result)
	}
}

// TestLookupWorksLocalOnlySkipsSync pins the privacy contract behind the
// page-bulk workspace: a LocalOnly lookup answers from the existing mirror
// with zero sync subprocess calls (the sync reaches the user's Zotero
// account over the network) and reports no staleness warning, while
// classification still works.
func TestLookupWorksLocalOnlySkipsSync(t *testing.T) {
	cli := &fakeCLI{
		items: []MissingPDFItem{},
		find: map[string]json.RawMessage{
			"doi:10.1000/with-pdf": json.RawMessage(`[{"key":"PDF00001","data":{}}]`),
		},
		syncErr: errors.New("sync must never be attempted in LocalOnly mode"),
	}
	result, err := (&Service{CLI: cli}).LookupWorks(context.Background(), LookupWorksRequest{
		LocalOnly: true,
		Works:     []LookupWork{{DOI: "10.1000/with-pdf"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cli.syncCalls != 0 {
		t.Fatalf("sync calls in LocalOnly mode = %d, want 0", cli.syncCalls)
	}
	if result.StalenessWarning != "" {
		t.Fatalf("staleness warning = %q, want empty (no sync was attempted, none failed)", result.StalenessWarning)
	}
	if result.Works[0].Status != OwnershipOwnedWithPDF || result.Works[0].ItemKey != "PDF00001" {
		t.Fatalf("classification = %+v, want owned_with_pdf/PDF00001", result.Works[0])
	}
}

// missingPDFErrCLI fails only the missing-PDF read, so a MissingPDFCount test
// can pin error propagation without disturbing the shared fakeCLI.
type missingPDFErrCLI struct {
	*fakeCLI
	err error
}

func (f *missingPDFErrCLI) MissingPDF(context.Context, string, int) ([]MissingPDFItem, error) {
	return nil, f.err
}

// MissingPDFCount is the read-only counter behind the workspace badge. An
// unconfigured integration must say so instead of answering a zero that reads
// as "nothing missing".
func TestMissingPDFCountRejectsUnconfiguredIntegration(t *testing.T) {
	ctx := context.Background()
	var absent *Service
	if count, err := absent.MissingPDFCount(ctx, "Reading List"); err == nil {
		t.Fatalf("nil service: count=%d err=nil, want an unconfigured error", count)
	}
	if count, err := (&Service{}).MissingPDFCount(ctx, ""); err == nil {
		t.Fatalf("service without a CLI: count=%d err=nil, want an unconfigured error", count)
	}
}

// The count is the row count of Zotio's synced missing-PDF queue, read with
// the trimmed collection as the collection argument and 0 as the limit (the
// whole queue). The argument assertion is the regression this test catches:
// swapping the two — passing the collection as the limit and 0 as the
// collection — still returns a plausible number for the wrong scope.
func TestMissingPDFCountCountsWholeQueueForTrimmedCollection(t *testing.T) {
	cli := &fakeCLI{items: []MissingPDFItem{
		{Key: "AAAA1111", Title: "One"},
		{Key: "BBBB2222", Title: "Two"},
		{Key: "CCCC3333", Title: "Three"},
	}}
	count, err := (&Service{CLI: cli}).MissingPDFCount(context.Background(), "  Reading List  ")
	if err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("count = %d, want 3", count)
	}
	if cli.collection != "Reading List" {
		t.Fatalf("collection argument = %q, want %q", cli.collection, "Reading List")
	}
	if cli.limit != 0 {
		t.Fatalf("limit argument = %d, want 0 (count the whole queue)", cli.limit)
	}
}

// A failed queue read must surface, never degrade to 0: the badge would claim
// a healthy library while Zotio is unreachable or unsynced.
func TestMissingPDFCountPropagatesCLIError(t *testing.T) {
	failure := errors.New("zotio: local mirror is not synced")
	cli := &missingPDFErrCLI{fakeCLI: &fakeCLI{}, err: failure}
	count, err := (&Service{CLI: cli}).MissingPDFCount(context.Background(), "Reading List")
	if !errors.Is(err, failure) {
		t.Fatalf("err = %v, want %v", err, failure)
	}
	if count != 0 {
		t.Fatalf("count = %d on a failed read, want 0", count)
	}
}
