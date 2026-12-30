// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/artifact"
	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/delivery"
	"papio/internal/discovery"
	"papio/internal/fetch"
	"papio/internal/hook"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/watch"
	"papio/internal/work"
	"papio/internal/zotio"
)

type fakeResolver struct {
	name      string
	cands     []resolver.Candidate
	err       error
	calls     int
	requested []work.Work
}

func (f *fakeResolver) Name() string { return f.name }
func (f *fakeResolver) Resolve(_ context.Context, requested work.Work) ([]resolver.Candidate, error) {
	f.calls++
	f.requested = append(f.requested, requested)
	return append([]resolver.Candidate(nil), f.cands...), f.err
}

type fakeEnricher struct {
	result  work.Work
	matched bool
	err     error
	calls   int
}

func (f *fakeEnricher) Enrich(context.Context, work.Work) (work.Work, bool, error) {
	f.calls++
	return f.result, f.matched, f.err
}

type fakeWorkLookup struct {
	result discovery.DiscoveredWork
	err    error
	calls  int
}

func (f *fakeWorkLookup) LookupWork(context.Context, string) (discovery.DiscoveredWork, error) {
	f.calls++
	return f.result, f.err
}

func newTestService(t *testing.T) (*Service, *job.Store) {
	t.Helper()
	ctx := context.Background()
	data := storetest.DataDir(t)
	db, err := store.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	artifacts, err := artifact.New(data)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = data
	// Adoption is a filesystem contract: pin the root to this test's data
	// dir so nothing here ever reaches the real <downloads>/papio default.
	cfg.Browser.AdoptionRoot = filepath.Join(data, "adoptions")
	cfg.Sources["fixture"] = config.Source{Enabled: true}
	svc := New(cfg, &job.Store{S: db}, artifacts, nil)
	return svc, svc.Jobs
}

func submitDedupRequest(requestID string) protocol.WorkRequest {
	return protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		RequestID:     requestID,
		Identifiers:   &protocol.Identifiers{DOI: "10.1000/live-dedup"},
	}
}

func TestSubmitReusesLiveCanonicalWork(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	first, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_dedup_0001"), SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Existing {
		t.Fatalf("first submission = %+v, want newly created job", first)
	}
	second, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_dedup_0002"), SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !second.Existing || second.JobID != first.JobID {
		t.Fatalf("second submission = %+v, want existing job %q", second, first.JobID)
	}
	rows, err := jobs.List(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("jobs = %+v, want one live job", rows)
	}
}

func TestSubmitDoesNotMergeTitleOnlyRequests(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		Title:         "Shared title",
		Authors:       []string{"Ada Lovelace"},
		Year:          2024,
	}
	request.RequestID = "request_title_0001"
	first, err := svc.SubmitWithOptions(ctx, request, SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	request.RequestID = "request_title_0002"
	second, err := svc.SubmitWithOptions(ctx, request, SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Existing || second.Existing || first.JobID == second.JobID {
		t.Fatalf("title-only submissions = %+v, %+v; want distinct jobs", first, second)
	}
	rows, err := jobs.List(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("jobs = %+v, want distinct title-only jobs", rows)
	}
}

func TestSubmitAllowsFreshJobAfterEveryTerminalState(t *testing.T) {
	for _, state := range []string{
		job.StateReady,
		job.StateImported,
		job.StateFailed,
		job.StateUnavailable,
		job.StateCancelled,
	} {
		t.Run(state, func(t *testing.T) {
			svc, jobs := newTestService(t)
			ctx := context.Background()
			first, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_terminal_0001"), SubmitOptions{})
			if err != nil {
				t.Fatal(err)
			}
			terminalizeSubmitDedupJob(t, jobs, first.JobID, state)
			second, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_terminal_0001"), SubmitOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if second.Existing || second.JobID == first.JobID {
				t.Fatalf("second submission = %+v, want fresh job after %s", second, state)
			}
			rows, err := jobs.List(ctx, "", 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 {
				t.Fatalf("jobs after %s = %+v, want prior terminal and fresh job", state, rows)
			}
		})
	}
}

func TestSubmitAllowsNoIdentifierRetryAfterDOIAdded(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		RequestID:     "request_no_identifier_retry",
		Title:         "A printed monograph",
		Authors:       []string{"A. Author"},
		Year:          1999,
	}
	first, err := svc.SubmitWithOptions(ctx, request, SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	terminalizeSubmitDedupJob(t, jobs, first.JobID, job.StateUnavailable)
	request.Identifiers = &protocol.Identifiers{DOI: "10.1000/now-identified"}
	second, err := svc.SubmitWithOptions(ctx, request, SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if second.Existing || second.JobID == first.JobID {
		t.Fatalf("identified retry = %+v, want fresh job", second)
	}
	row, err := jobs.Get(ctx, second.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Work.DOI != "10.1000/now-identified" {
		t.Fatalf("retry work = %+v, want added DOI", row.Work)
	}
}

func TestSubmitForceCreatesFreshLiveJob(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	first, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_force_0001"), SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_force_0001"), SubmitOptions{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Existing || second.JobID == first.JobID {
		t.Fatalf("forced submission = %+v, want fresh job after %q", second, first.JobID)
	}
	rows, err := jobs.List(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("jobs = %+v, want two concurrent jobs after --force", rows)
	}
}

// A force submission is the operator withdrawing a verdict this work already
// received. The conservative advisory on the superseded job must not outlive
// it: left open, every resubmission double-counts the work's institutional
// opportunity against a job that no longer represents it. Observed live —
// four fabricated `unavailable` verdicts each left a permanent advisory, and
// the consumer's advisory count was inflated rather than its failure count,
// so the corruption was invisible from that side.
func TestForceSubmissionWithdrawsTheSupersededVerdict(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	first, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_supersede_0001"), SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	terminalizeSubmitDedupJob(t, jobs, first.JobID, job.StateUnavailable)
	if _, err := jobs.OpenHumanAction(ctx, first.JobID, "openurl_available",
		"no direct candidates; institutional OpenURL available but not opened in conservative mode", job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	second, err := svc.SubmitWithOptions(ctx, submitDedupRequest("request_supersede_0002"), SubmitOptions{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Existing || second.JobID == first.JobID {
		t.Fatalf("forced submission = %+v, want a fresh job", second)
	}
	actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{first.JobID})
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range actions {
		if action.JobID == first.JobID {
			t.Fatalf("advisory %d still open on superseded job %s; it outlives its own remedy and double-counts the work", action.ID, first.JobID)
		}
	}
	events, err := jobs.Events(ctx, first.JobID)
	if err != nil {
		t.Fatal(err)
	}
	found := ""
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != "job.superseded" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		found, _ = detail["superseded_by"].(string)
	}
	if found != second.JobID {
		t.Fatalf("superseded_by = %q, want %q: a withdrawn verdict must say what replaced it", found, second.JobID)
	}
}

func terminalizeSubmitDedupJob(t *testing.T, jobs *job.Store, id, state string) {
	t.Helper()
	if state == job.StateCancelled {
		if err := jobs.Transition(context.Background(), id, job.StateQueued, state, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := jobs.Transition(context.Background(), id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if state == job.StateImported {
		if err := jobs.Transition(context.Background(), id, job.StateResolving, job.StateReady, nil); err != nil {
			t.Fatal(err)
		}
		if err := jobs.Transition(context.Background(), id, job.StateReady, state, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	if state == job.StateUnavailable {
		if err := jobs.Transition(context.Background(), id, job.StateResolving, state, nil, job.WithTerminalReason("no_identifier")); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := jobs.Transition(context.Background(), id, job.StateResolving, state, nil); err != nil {
		t.Fatal(err)
	}
}

// A title-search enrichment feeds THIS pass without becoming the job's
// identity: the resolver is handed the matched DOI, and nothing durable adopts
// it. This test asserted the opposite until the item-5 authority gate landed —
// the old contract let a normalized-title match write its own DOI onto the
// work, and validation then compared the document against that.
func TestResolveEnrichesTitleOnlyWorkForThisPassOnly(t *testing.T) {
	svc, jobs := newTestService(t)
	enricher := &fakeEnricher{result: work.Work{
		DOI: "10.1234/crossref", Title: "Exact Title", Authors: []string{"Jane Smith"}, Year: 2024,
	}, matched: true}
	adapter := &fakeResolver{name: "fixture"}
	svc.Enricher = enricher
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}

	id, err := svc.Submit(context.Background(), protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_enrich_0001",
		Title: "Exact Title", Authors: []string{"Jane Smith"}, Year: 2024,
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.resolve(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	persisted, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if enricher.calls != 1 || adapter.calls != 1 {
		t.Fatalf("enricher/resolver calls = %d/%d, want 1/1", enricher.calls, adapter.calls)
	}
	if persisted.Work.DOI != "" {
		t.Fatalf("persisted DOI = %q, want none: a title search cannot verify which work it matched", persisted.Work.DOI)
	}
	if len(adapter.requested) != 1 || adapter.requested[0].DOI != "10.1234/crossref" {
		t.Fatalf("resolver received %+v, want the unpersisted enriched DOI", adapter.requested)
	}
}

// A temporary enrichment failure is a request that actually went out, so the
// pass it belongs to is chargeable: the plan must carry that observation, or a
// job whose enrichment keeps failing re-runs the whole chain for free forever.
// Resolution itself still continues in the same pass with the un-enriched work.
func TestResolveContinuesAfterTemporaryEnrichmentFailure(t *testing.T) {
	svc, jobs := newTestService(t)
	enricher := &fakeEnricher{err: &resolver.TemporaryError{Err: errors.New("rate limited")}}
	adapter := &fakeResolver{name: "fixture"}
	svc.Enricher = enricher
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}

	id, err := svc.Submit(context.Background(), protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_enrich_0002",
		Title: "Exact Title", Authors: []string{"Jane Smith"}, Year: 2024,
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	_, plan, err := svc.resolve(context.Background(), row)
	if err != nil {
		t.Fatal(err)
	}
	if plan.temporary().IsZero() || plan.kind() != retryKindTemporary {
		t.Fatalf("plan = %+v, kind = %q; want a temporary observation charged as %q",
			plan, plan.kind(), retryKindTemporary)
	}
	if enricher.calls != 1 || adapter.calls != 1 {
		t.Fatalf("enricher/resolver calls = %d/%d, want 1/1", enricher.calls, adapter.calls)
	}
	if len(adapter.requested) != 1 || adapter.requested[0].DOI != "" {
		t.Fatalf("resolver received %+v, want original title-only work", adapter.requested)
	}
}

func TestResolveEnrichesDOIOnlyWorkFromDiscovery(t *testing.T) {
	svc, jobs := newTestService(t)
	lookup := &fakeWorkLookup{result: discovery.DiscoveredWork{Work: work.Work{
		DOI: "10.1002/example", Title: "Discovered title", Authors: []string{"Ada Lovelace"}, Year: 2024,
	}}}
	adapter := &fakeResolver{name: "fixture"}
	svc.Discovery = lookup
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}

	id, err := svc.Submit(context.Background(), doiRequest("wr_lookup_0001"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.resolve(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if got := row.Work; got.Title != "Discovered title" || strings.Join(got.Authors, ", ") != "Ada Lovelace" || got.Year != 2024 {
		t.Fatalf("in-memory work = %+v", got)
	}
	persisted, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := persisted.Work; got.Title != "Discovered title" || strings.Join(got.Authors, ", ") != "Ada Lovelace" || got.Year != 2024 {
		t.Fatalf("persisted work = %+v", got)
	}
	var title, authorsJSON string
	var year int
	if err := jobs.S.DB().QueryRowContext(context.Background(),
		`SELECT title, authors_json, year FROM work_requests WHERE id = ?`, row.WorkRequestID,
	).Scan(&title, &authorsJSON, &year); err != nil {
		t.Fatal(err)
	}
	if title != "Discovered title" || authorsJSON != `["Ada Lovelace"]` || year != 2024 {
		t.Fatalf("work request metadata = %q, %q, %d", title, authorsJSON, year)
	}
	if len(adapter.requested) != 1 || adapter.requested[0].Title != "Discovered title" {
		t.Fatalf("resolver received %+v, want discovered work", adapter.requested)
	}

	if _, _, err := svc.resolve(context.Background(), persisted); err != nil {
		t.Fatal(err)
	}
	if lookup.calls != 1 {
		t.Fatalf("discovery lookups = %d, want 1 after rediscovery", lookup.calls)
	}
}

func TestResolveSkipsDiscoveryLookupForTitledWork(t *testing.T) {
	svc, jobs := newTestService(t)
	lookup := &fakeWorkLookup{}
	adapter := &fakeResolver{name: "fixture"}
	svc.Discovery = lookup
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}

	request := doiRequest("wr_lookup_0002")
	request.Title = "Request-supplied title"
	id, err := svc.Submit(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.resolve(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if lookup.calls != 0 {
		t.Fatalf("discovery lookups = %d, want 0", lookup.calls)
	}
}

func TestResolveContinuesAfterDiscoveryLookupFailure(t *testing.T) {
	svc, jobs := newTestService(t)
	lookup := &fakeWorkLookup{err: errors.New("rate limited")}
	adapter := &fakeResolver{name: "fixture"}
	svc.Discovery = lookup
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}

	id, err := svc.Submit(context.Background(), doiRequest("wr_lookup_0003"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.resolve(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if lookup.calls != 1 || len(adapter.requested) != 1 || adapter.requested[0].Title != "" {
		t.Fatalf("lookup/resolver = %d/%+v", lookup.calls, adapter.requested)
	}
}

func doiRequest(id string) protocol.WorkRequest {
	return protocol.WorkRequest{
		SchemaVersion:  protocol.WorkRequestSchemaVersion,
		RequestID:      id,
		Identifiers:    &protocol.Identifiers{DOI: "10.1002/example"},
		DesiredVersion: "any",
	}
}

// doiRequestFor derives a DISTINCT DOI per request id, for fixtures that need
// several concurrent jobs. doiRequest deliberately keeps one fixed DOI so tests
// about a single work stay readable, but submission now dedups against a live
// job for the same canonical work, so reusing it for several jobs yields one.
func doiRequestFor(id string) protocol.WorkRequest {
	request := doiRequest(id)
	request.Identifiers = &protocol.Identifiers{DOI: "10.1002/example-" + strings.ToLower(id)}
	return request
}

func pdfBytes(label string) []byte {
	body := []byte("%PDF-1.4\n" + label + "\n")
	body = append(body, make([]byte, pdf.MinimumPayloadBytes+100)...)
	body = append(body, []byte("\n%%EOF")...)
	return body
}

func fakeDownload(counter *int) FetchFunc {
	return func(_ context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
		*counter++
		body := pdfBytes(c.URL)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fetch.Result{}, err
		}
		sum := sha256.Sum256(body)
		return fetch.Result{
			TempPath: path, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(body)),
			SniffedMIME: "application/pdf", ContentType: "application/pdf", HTTPStatus: 200,
			FinalHost: "example.test",
		}, nil
	}
}

func passValidation() ValidateFunc {
	return func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text:       pdf.TextReport{Chars: 2000},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass, Evidence: []string{"doi match"}},
		}, nil
	}
}

type fakeAutoImporter struct {
	calls         int
	status        string
	parentKey     string
	attachmentKey string
	err           error
}

func (f *fakeAutoImporter) PlanAndApply(context.Context, string) (string, string, string, error) {
	f.calls++
	return f.status, f.parentKey, f.attachmentKey, f.err
}

type watchDiscoveryForApp struct{ works []discovery.DiscoveredWork }

func (d watchDiscoveryForApp) Search(context.Context, discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	return append([]discovery.DiscoveredWork(nil), d.works...), nil
}

type watchLookupForApp struct{ result *zotio.LookupWorksResult }

func (l watchLookupForApp) LookupWorks(context.Context, zotio.LookupWorksRequest) (*zotio.LookupWorksResult, error) {
	return l.result, nil
}

// A processor whose lease was revoked after its claim (a transition cleared
// it and another worker claimed the job) must not run the job beside the new
// holder.
func TestProcessStandsDownWhenItsLeaseWasRevoked(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	adapter := &fakeResolver{name: "fixture"}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()
	id, err := svc.Submit(ctx, doiRequest("wr_revoked_lease_0001"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker-a", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx,
		`UPDATE jobs SET state = 'resolving', lease_owner = NULL, lease_expires_at = NULL WHERE id = ?`, id); err != nil {
		t.Fatalf("revoke lease: %v", err)
	}
	if other, err := jobs.ClaimNext(ctx, "worker-b", time.Minute); err != nil || other == nil || other.ID != id {
		t.Fatalf("claim for worker-b = %+v, %v", other, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatalf("process with a revoked lease: %v", err)
	}
	if adapter.calls != 0 || fetches != 0 {
		t.Fatalf("revoked processor ran the job: resolver/fetch calls = %d/%d", adapter.calls, fetches)
	}
	got, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != job.StateResolving || got.LeaseOwner != "worker-b" {
		t.Fatalf("job = state %q lease %q; want resolving held by worker-b", got.State, got.LeaseOwner)
	}
}

func TestProcessReadyEnrichesMetadataAndNeverPersistsSecrets(t *testing.T) {
	svc, jobs := newTestService(t)
	secret := "SENTINEL_DO_NOT_STORE"
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/paper.pdf?token=" + secret,
		Landing:        "https://example.test/article#" + secret,
		RequestHeaders: map[string]string{"Authorization": "Bearer " + secret},
		ResolvedWork:   work.Work{DOI: "10.1002/example", Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024},
		Version:        resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "cc-by-4.0",
		ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
		Authority: resolver.AuthorityExactEcho,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()

	id, err := svc.Submit(context.Background(), doiRequest("wr_ready_0001"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatalf("process: %v", err)
	}
	ready, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady || ready.ArtifactSHA256 == "" || ready.SelectedCandidateID == 0 {
		t.Fatalf("ready row = %+v", ready)
	}
	if ready.Work.Title != "Example Paper" || len(ready.Work.Authors) != 1 || ready.Work.Year != 2024 {
		t.Fatalf("resolver metadata not filled: %+v", ready.Work)
	}
	artifact, err := jobs.GetArtifact(context.Background(), ready.ArtifactSHA256)
	if err != nil || artifact == nil || artifact.IdentityResult != pdf.IdentityPass {
		t.Fatalf("pass artifact = %+v, %v", artifact, err)
	}
	if fetches != 1 || adapter.calls != 1 {
		t.Fatalf("fetch/resolver calls = %d/%d", fetches, adapter.calls)
	}
	if err := svc.Artifacts.Verify(ready.ArtifactSHA256); err != nil {
		t.Fatalf("artifact verify: %v", err)
	}
	candidate, err := jobs.GetCandidate(context.Background(), ready.SelectedCandidateID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(candidate.URLRedacted, secret) || strings.Contains(candidate.LandingRedacted, secret) {
		t.Fatalf("candidate leaked secret: %+v", candidate)
	}
	events, _ := jobs.Events(context.Background(), id)
	encoded, _ := json.Marshal(events)
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), "Authorization") {
		t.Fatalf("event stream leaked ephemeral headers/query: %s", encoded)
	}
}

func TestProcessReadyDoesNotEnrichFromSearchAuthority(t *testing.T) {
	svc, jobs := newTestService(t)
	// Same DOI request as TestProcessReadyEnrichesMetadataAndNeverPersistsSecrets,
	// but the candidate carries the default AuthoritySearch (zero value).
	// Search/routing evidence may create candidates but must not mutate
	// canonical identity metadata before artifact validation — so the artifact
	// still reaches ready while Work.Title/Year/Authors stay as-submitted.
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/paper.pdf",
		ResolvedWork: work.Work{DOI: "10.1002/example", Title: "Example Paper", Authors: []string{"Ada Lovelace"}, Year: 2024},
		Version:      resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "cc-by-4.0",
		ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
		// Authority omitted: AuthoritySearch (zero value) must not promote.
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()

	id, err := svc.Submit(context.Background(), doiRequest("wr_ready_search_auth_0001"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatalf("process: %v", err)
	}
	ready, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady || ready.ArtifactSHA256 == "" || ready.SelectedCandidateID == 0 {
		t.Fatalf("ready row = %+v", ready)
	}
	if ready.Work.Title != "" || len(ready.Work.Authors) != 0 || ready.Work.Year != 0 {
		t.Fatalf("search-authority candidate must not promote metadata: %+v", ready.Work)
	}
	artifact, err := jobs.GetArtifact(context.Background(), ready.ArtifactSHA256)
	if err != nil || artifact == nil || artifact.IdentityResult != pdf.IdentityPass {
		t.Fatalf("pass artifact = %+v, %v", artifact, err)
	}
}

func TestLocalCacheCompletesWithoutResolverOrFetch(t *testing.T) {
	svc, jobs := newTestService(t)
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/paper.pdf", ResolvedWork: work.Work{DOI: "10.1002/example", Title: "Example Paper", Authors: []string{"A"}, Year: 2024},
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()

	first, _ := svc.Submit(context.Background(), doiRequest("wr_cache_0001"))
	row, _ := jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if got, _ := jobs.Get(context.Background(), first); got.State != job.StateReady {
		t.Fatalf("first state = %s", got.State)
	}

	second, _ := svc.Submit(context.Background(), doiRequest("wr_cache_0002"))
	row, _ = jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	cached, _ := jobs.Get(context.Background(), second)
	if cached.State != job.StateReady || cached.ArtifactSHA256 == "" {
		t.Fatalf("cache state = %+v", cached)
	}
	if fetches != 1 || adapter.calls != 1 {
		t.Fatalf("cache repeated network: fetch=%d resolve=%d", fetches, adapter.calls)
	}
	// The cached job did no acquisition of its own: these are the first job's
	// bytes, so the first job's accepted candidate is the honest provenance and
	// must be recorded rather than reconstructed from the digest later (ADR-0007).
	firstRow, _ := jobs.Get(context.Background(), first)
	if cached.SelectedCandidateID == 0 {
		t.Fatal("cache-completed job recorded no provenance candidate")
	}
	if cached.SelectedCandidateID != firstRow.SelectedCandidateID {
		t.Fatalf("cache provenance candidate = %d, want the source acquisition's %d",
			cached.SelectedCandidateID, firstRow.SelectedCandidateID)
	}
}

func TestLocalCacheEnrichesDOIOnlyWorkFromDiscovery(t *testing.T) {
	svc, jobs := newTestService(t)
	lookup := &fakeWorkLookup{result: discovery.DiscoveredWork{Work: work.Work{
		DOI: "10.1002/example", Title: "Discovered title", Authors: []string{"Ada Lovelace"}, Year: 2024,
	}}}
	svc.Discovery = lookup
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/paper.pdf", ResolvedWork: work.Work{DOI: "10.1002/example", Title: "Example Paper", Authors: []string{"A"}, Year: 2024},
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()

	first, _ := svc.Submit(context.Background(), doiRequest("wr_cache_enrich_0001"))
	row, _ := jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if got, _ := jobs.Get(context.Background(), first); got.State != job.StateReady {
		t.Fatalf("first state = %s", got.State)
	}
	if lookup.calls != 1 {
		t.Fatalf("discovery lookups after first job = %d, want 1", lookup.calls)
	}

	second, _ := svc.Submit(context.Background(), doiRequest("wr_cache_enrich_0002"))
	row, _ = jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	cached, _ := jobs.Get(context.Background(), second)
	if cached.State != job.StateReady || cached.ArtifactSHA256 == "" {
		t.Fatalf("cache state = %+v", cached)
	}
	if got := cached.Work; got.Title != "Discovered title" || strings.Join(got.Authors, ", ") != "Ada Lovelace" || got.Year != 2024 {
		t.Fatalf("cached work metadata = %+v, want discovery record", got)
	}
	if lookup.calls != 2 {
		t.Fatalf("discovery lookups after cache hit = %d, want 2", lookup.calls)
	}
	if fetches != 1 || adapter.calls != 1 {
		t.Fatalf("cache repeated network: fetch=%d resolve=%d", fetches, adapter.calls)
	}
}

func TestDOIOnlyWorkWithoutCitationRecordFailsWithOperatorLegibleBundleError(t *testing.T) {
	b := protocol.AcquisitionBundle{
		SchemaVersion: protocol.AcquisitionBundleSchemaVersionV2,
		JobID:         "job_deadbeef0001", RequestID: "wr_missing_citation01",
		Identity: protocol.BundleIdentity{DOI: "10.1002/example"},
		Candidate: protocol.BundleCandidate{
			Source: "fixture", Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen,
			ReuseLicense: "unknown",
		},
	}
	err := b.Validate()
	if err == nil {
		t.Fatal("expected missing citation record error")
	}
	if !strings.Contains(err.Error(), "citation title") {
		t.Fatalf("err = %q, want operator-legible missing citation title", err)
	}
	if strings.Contains(err.Error(), "length out of range") {
		t.Fatalf("err = %q, want human situation not struct-field complaint", err)
	}
}

func TestWrongPaperFallsThroughToNextCandidate(t *testing.T) {
	svc, jobs := newTestService(t)
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{
		{Source: "fixture", URL: "https://example.test/wrong.pdf", Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1},
		{Source: "fixture", URL: "https://example.test/right.pdf", Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: .9},
	}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches, validations := 0, 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		validations++
		decision := pdf.IdentityReject
		if validations == 2 {
			decision = pdf.IdentityPass
		}
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 1},
			Text: pdf.TextReport{Chars: 1500}, Identity: pdf.IdentityDecision{Result: decision},
		}, nil
	}
	id, _ := svc.Submit(context.Background(), protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_fallback_01",
		Identifiers: &protocol.Identifiers{DOI: "10.1002/example"}, Title: "Example", Authors: []string{"A"}, Year: 2024,
	})
	row, _ := jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	got, _ := jobs.Get(context.Background(), id)
	if got.State != job.StateReady || fetches != 2 || validations != 2 {
		t.Fatalf("fallback result=%+v fetch=%d validate=%d", got, fetches, validations)
	}
}

func TestRetryableFetchParksJobAndPersistsNoURL(t *testing.T) {
	svc, jobs := newTestService(t)
	secret := "RETRY_SECRET"
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/p.pdf?sig=" + secret,
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, &fetch.Error{Class: fetch.ClassRetryable, HTTPStatus: 503, RetryAfter: time.Minute, Msg: "service unavailable"}
	}
	svc.Validate = passValidation()
	id, _ := svc.Submit(context.Background(), protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_retry_0001",
		Identifiers: &protocol.Identifiers{DOI: "10.1002/example"}, Title: "Example", Authors: []string{"A"}, Year: 2024,
	})
	row, _ := jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	got, _ := jobs.Get(context.Background(), id)
	if got.State != job.StateRetryWait || got.RetryAt == "" {
		t.Fatalf("retry state = %+v", got)
	}
	events, _ := jobs.Events(context.Background(), id)
	encoded, _ := json.Marshal(events)
	if strings.Contains(string(encoded), secret) {
		t.Fatalf("retry event leaked signed URL: %s", encoded)
	}
}

// A source gated by a daily quota reset must park the job, not the worker.
// OpenAlex answers an exhausted daily quota with a Retry-After pointing at the
// next UTC midnight; budget.Acquire used to sleep that out inside Process,
// which holds the scheduler's job claim while its heartbeat keeps renewing the
// lease — three workers on three such rows froze a 309-job cohort for a day.
// Process must return promptly with the job parked at the gate instead.
func TestDailyQuotaGateParksTheJobNotTheWorker(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	svc.Budgets = budget.New(jobs.S)
	gate := time.Now().UTC().Add(18 * time.Hour)
	if err := svc.Budgets.Defer(ctx, "fixture", config.Source{Enabled: true}, gate); err != nil {
		t.Fatal(err)
	}
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/p.pdf", Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, errors.New("fetch must not run: the only source is gated")
	}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	svc.Validate = passValidation()
	id, _ := svc.Submit(ctx, protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_quota_0001",
		Identifiers: &protocol.Identifiers{DOI: "10.1002/example"}, Title: "Example", Authors: []string{"A"}, Year: 2024,
	})
	row, _ := jobs.ClaimNext(ctx, "w", time.Minute)
	start := time.Now()
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("Process held the worker %v on a gated source; it must hand the wait to the scheduler", elapsed)
	}
	if adapter.calls != 0 {
		t.Fatalf("gated adapter was called %d times, want 0", adapter.calls)
	}
	got, _ := jobs.Get(ctx, id)
	if got.State != job.StateRetryWait || got.RetryAt == "" {
		t.Fatalf("job state = %+v, want retry_wait parked at the gate", got)
	}
	parked, err := time.Parse(time.RFC3339Nano, got.RetryAt)
	if err != nil {
		t.Fatalf("retry_at %q: %v", got.RetryAt, err)
	}
	if parked.Sub(gate).Abs() > time.Minute {
		t.Fatalf("retry_at = %s, want the source gate %s", parked, gate)
	}
}

func TestOALandingRoutesToBrowserHandoff(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = config.ModeDelegated
	const landing = "https://example.test/landing"
	svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: landing, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: false, IdentityConfidence: 1,
	}}}, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()
	id, _ := svc.Submit(context.Background(), protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_oa_landing_001",
		Identifiers: &protocol.Identifiers{DOI: "10.1002/example"}, Title: "Example", Authors: []string{"A"}, Year: 2024,
	})
	row, _ := jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	got, _ := jobs.Get(context.Background(), id)
	// This direct, non-downloadable open-access landing candidate routes to
	// browser handoff; the extension's provider adapters resolve the file from
	// the open-access page. Permanently failed direct candidates with a recorded
	// landing URL can still trigger the daemon's bounded citation_pdf_url fallback
	// through LandingReader (see expandLandingSeeds).
	if got.State != job.StateAwaitingHuman || fetches != 0 {
		t.Fatalf("oa landing result = %+v fetches=%d", got, fetches)
	}
	actions, _ := jobs.ListHumanActions(context.Background(), true)
	if len(actions) != 1 || actions[0].JobID != id || actions[0].Kind != "openurl_handoff" {
		t.Fatalf("actions = %+v, want one openurl_handoff", actions)
	}
	// The handoff must carry the OA browser URL (no login) so the bridge opens
	// the page itself rather than constructing an institutional resolver link.
	if actions[0].Detail != OABrowserHandoffActionDetail(landing) {
		t.Fatalf("handoff detail = %q, want OA browser handoff for %q", actions[0].Detail, landing)
	}
	if actions[0].RequiresAuth {
		t.Fatalf("OA browser handoff must not require auth: %+v", actions[0])
	}
}

func TestPaywalledLandingRequiresManualDownload(t *testing.T) {
	svc, jobs := newTestService(t)
	// No institutional OpenURL base: a non-OA landing page cannot be browser-
	// fetched (no adapter path) nor handed to a resolver, so it stays a manual
	// download rather than opening a tab that cannot resolve to a file.
	svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://paywall.test/landing", Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessInstitutional, ReuseLicense: "unknown", Direct: false, IdentityConfidence: 1,
	}}}, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()
	id, _ := svc.Submit(context.Background(), protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_manual_001",
		Identifiers: &protocol.Identifiers{DOI: "10.1002/example"}, Title: "Example", Authors: []string{"A"}, Year: 2024,
	})
	row, _ := jobs.ClaimNext(context.Background(), "w", time.Minute)
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	got, _ := jobs.Get(context.Background(), id)
	if got.State != job.StateAwaitingHuman || fetches != 0 {
		t.Fatalf("manual result = %+v fetches=%d", got, fetches)
	}
	actions, _ := jobs.ListHumanActions(context.Background(), true)
	if len(actions) != 1 || actions[0].JobID != id || actions[0].Kind != "manual_download" {
		t.Fatalf("actions = %+v", actions)
	}
	if got := actionDiagnosis(t, jobs, actions[0].ID); got != job.DiagnosisReasonLandingPageOnly {
		t.Fatalf("diagnosis = %q, want %q", got, job.DiagnosisReasonLandingPageOnly)
	}
}

func TestCrashRecoveryRefetchesMidflightWithoutDuplicateDurableRecords(t *testing.T) {
	for _, crashedState := range []string{job.StateFetching, job.StateValidating} {
		t.Run(crashedState, func(t *testing.T) {
			svc, jobs := newTestService(t)
			adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
				Source: "fixture", URL: "https://example.test/recovered.pdf",
				Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen,
				ReuseLicense: "cc-by", ExpectedMIME: "application/pdf", Direct: true,
				IdentityConfidence: 1,
			}}}
			svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
			fetches := 0
			svc.Fetch = fakeDownload(&fetches)
			svc.Validate = passValidation()
			id, err := svc.Submit(context.Background(), doiRequest("wr_recovery_"+crashedState))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.ClaimNext(context.Background(), "crashed", -time.Second); err != nil {
				t.Fatal(err)
			}
			if err := jobs.Transition(context.Background(), id, job.StateQueued, job.StateResolving, nil); err != nil {
				t.Fatal(err)
			}
			if err := jobs.Transition(context.Background(), id, job.StateResolving, job.StateFetching, nil); err != nil {
				t.Fatal(err)
			}
			if crashedState == job.StateValidating {
				if err := jobs.Transition(context.Background(), id, job.StateFetching, job.StateValidating, nil); err != nil {
					t.Fatal(err)
				}
			}
			qdir, err := svc.Artifacts.QuarantineDir(id)
			if err != nil {
				t.Fatal(err)
			}
			stalePaths := []string{
				filepath.Join(qdir, "stale-fetch.tmp"),
				filepath.Join(qdir, "stale-validate.tmp"),
			}
			for _, stalePath := range stalePaths {
				if err := os.WriteFile(stalePath, pdfBytes("stale"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			recovered, err := jobs.RecoverStale(context.Background())
			if err != nil || len(recovered) != 1 || recovered[0] != id {
				t.Fatalf("recovered = %v, %v", recovered, err)
			}
			row, err := jobs.ClaimNext(context.Background(), "replacement", time.Minute)
			if err != nil || row == nil {
				t.Fatalf("reclaim = %+v, %v", row, err)
			}
			if err := svc.Process(context.Background(), row); err != nil {
				t.Fatal(err)
			}
			for _, stalePath := range stalePaths {
				if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
					t.Fatalf("recovered quarantine file %q exists: %v", stalePath, err)
				}
			}
			ready, err := jobs.Get(context.Background(), id)
			if err != nil || ready.State != job.StateReady || fetches != 1 {
				t.Fatalf("recovered job = %+v, fetches=%d, err=%v", ready, fetches, err)
			}
			var artifacts, candidates int
			if err := jobs.S.DB().QueryRow(`SELECT COUNT(*) FROM artifacts`).Scan(&artifacts); err != nil {
				t.Fatal(err)
			}
			if err := jobs.S.DB().QueryRow(`SELECT COUNT(*) FROM candidates WHERE job_id = ?`, id).Scan(&candidates); err != nil {
				t.Fatal(err)
			}
			if artifacts != 1 || candidates != 1 {
				t.Fatalf("durable duplicates: artifacts=%d candidates=%d", artifacts, candidates)
			}
		})
	}
}

// seedValidatingCandidate drives a fresh job through the three-edge walk
// queued→resolving→fetching→validating and stages a quarantined candidate file.
// The three edges are queued→resolving, resolving→fetching, fetching→validating.
// Validation is the starting point because these tests call validateCandidate
// directly — that function requires the job already be in StateValidating, where
// artifact-metadata persistence is attempted before promotion. The helper returns
// the validating row, the pending candidate, the PDF body, the quarantine
// temp path, and the SHA-256 hex so callers can focus on the Validate stub
// and the post-validation assertions.
func seedValidatingCandidate(t *testing.T, svc *Service, jobs *job.Store, wrName, urlKey, seed string) (*job.Row, *job.Candidate, []byte, string, string) {
	t.Helper()
	ctx := context.Background()
	id, err := jobs.CreateRequest(ctx, wrName, work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.InsertCandidates(ctx, id, []job.Candidate{{
		JobID: id, Source: "fixture", URLRedacted: "https://example.test/" + urlKey + ".pdf", URLKey: urlKey,
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
	}}); err != nil {
		t.Fatal(err)
	}
	candidate, err := jobs.NextPendingCandidate(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving},
		{job.StateResolving, job.StateFetching},
		{job.StateFetching, job.StateValidating},
	} {
		if err := jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	qdir, err := svc.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	body := pdfBytes(seed)
	tempPath := filepath.Join(qdir, "candidate.tmp")
	if err := os.WriteFile(tempPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	return row, candidate, body, tempPath, sha
}

// The accepted path settles its validate attempt after the publication has
// already committed, so a failed settlement must neither fail the acquisition
// nor vanish. It used to vanish: the FinishAttempt error was discarded, which
// left the attempt row open forever (ended_at/outcome NULL) with nothing on
// the job naming why, so attempt history and every measurement that reads it
// saw a successful acquisition as unfinished work. The trigger refuses the
// settlement UPDATE the way a transient store failure would.
func TestAcceptedValidationRecordsFailedAttemptSettlement(t *testing.T) {
	ctx := t.Context()
	svc, jobs := newTestService(t)
	row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs,
		"wr_attempt_settlement_failure", "attempt-settlement", "attempt-settlement")
	svc.Validate = passValidation()
	if _, err := jobs.S.DB().ExecContext(ctx, `
		CREATE TRIGGER refuse_attempt_settlement BEFORE UPDATE ON attempts
		BEGIN SELECT RAISE(ABORT, 'injected attempt settlement failure'); END`); err != nil {
		t.Fatal(err)
	}
	accepted, parked, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)),
		SniffedMIME: "application/pdf", ContentType: "application/pdf",
	})
	if err != nil || !accepted || parked {
		t.Fatalf("accepted=%v parked=%v err=%v, want the finalized publication reported as accepted", accepted, parked, err)
	}
	got, err := jobs.Get(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != job.StateReady {
		t.Fatalf("state = %s, want ready: a failed attempt settlement must not undo the publication", got.State)
	}
	var attemptID int64
	if err := jobs.S.DB().QueryRowContext(ctx,
		`SELECT id FROM attempts WHERE job_id = ? AND stage = 'validate'`, row.ID).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	events, err := jobs.Events(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	markers := 0
	for _, event := range events {
		if event["kind"] != "attempt.settlement_failed" {
			continue
		}
		markers++
		detail, _ := event["detail"].(map[string]any)
		id, _ := detail["attempt_id"].(float64)
		if int64(id) != attemptID || detail["outcome"] != "accepted" || detail["stage"] != "validate" {
			t.Fatalf("settlement failure marker = %#v, want it to name attempt %d", detail, attemptID)
		}
		if detail["error_type"] == "" || detail["error_type"] == nil {
			t.Fatalf("settlement failure marker carries no error: %#v", detail)
		}
	}
	if markers != 1 {
		t.Fatalf("attempt.settlement_failed markers = %d, want exactly 1", markers)
	}
}

func TestValidationPDFInfoFailureKeepsCandidate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake worker is a POSIX shell script")
	}
	ctx := t.Context()
	svc, jobs := newTestService(t)
	row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs,
		"wr_pdfinfo_unavailable", "pdfinfo-unavailable", "pdfinfo-unavailable")
	worker := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(worker, []byte("#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"Valid\":true,\"Pages\":2}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	pdfinfo := filepath.Join(t.TempDir(), "missing-pdfinfo")
	svc.Validate = func(ctx context.Context, path, mime string, target work.Work) (pdf.ValidationReport, error) {
		return pdf.Validate(ctx, pdf.ValidationInput{
			Path: path, DeclaredMIME: mime, WorkerBinary: worker, Target: target,
		}, pdf.ValidationOptions{Structural: pdf.StructuralOptions{PDFInfoPath: pdfinfo}})
	}
	accepted, parked, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)),
		SniffedMIME: "application/pdf", ContentType: "application/pdf",
	})
	if err != nil || accepted || !parked {
		t.Fatalf("accepted=%v parked=%v err=%v, want indeterminate validation parked for review", accepted, parked, err)
	}
	got, err := jobs.Get(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != job.StateNeedsReview {
		t.Fatalf("state=%s, want needs_review", got.State)
	}
	stored, err := jobs.GetCandidate(ctx, candidate.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "skipped" {
		t.Fatalf("candidate status=%s, want skipped rather than invalid", stored.Status)
	}
	retained, err := os.ReadFile(tempPath)
	if err != nil || string(retained) != string(body) {
		t.Fatalf("quarantine file changed or disappeared: err=%v", err)
	}
}

func TestValidationPersistsArtifactMetadataBeforePromotion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, jobs := newTestService(t)
	row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs, "wr_artifact_metadata_first", "paper", "promotion-order")
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		cancel()
		return passValidation()(context.Background(), "", "", work.Work{})
	}

	_, _, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)), SniffedMIME: "application/pdf",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("validation = %v, want context cancellation", err)
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("artifact was promoted after metadata persistence failed: %v", err)
	}
	art, err := jobs.GetArtifact(context.Background(), sha)
	if err != nil || art != nil {
		t.Fatalf("artifact metadata after failed persistence = %+v, %v", art, err)
	}
}

func TestValidationRetainsPreparedPublicationWhenPromotionFails(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs, "wr_promotion_rollback", "promotion-rollback", "promotion-rollback")
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		if err := os.Remove(tempPath); err != nil {
			t.Fatal(err)
		}
		return passValidation()(context.Background(), "", "", work.Work{})
	}

	if _, _, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)), SniffedMIME: "application/pdf",
	}); err == nil {
		t.Fatal("validation succeeded despite promotion failure")
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("artifact file remains after promotion failure: %v", err)
	}
	prepared, err := jobs.PreparedPublications(ctx, row.ID)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared publications = %+v, %v; want one durable owner", prepared, err)
	}
	if err := svc.reconcilePreparedPublications(ctx, row.ID); err != nil {
		t.Fatalf("recover missing publication: %v", err)
	}
	prepared, err = jobs.PreparedPublications(ctx, row.ID)
	if err != nil || len(prepared) != 0 {
		t.Fatalf("prepared publications after recovery = %+v, %v; want none", prepared, err)
	}
	art, err := jobs.GetArtifact(ctx, sha)
	if err != nil || art != nil {
		t.Fatalf("artifact metadata after discarded publication = %+v, %v", art, err)
	}
}

func TestRecoverPreparedPublicationsDefersActiveBrowserLease(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	row, candidate, _, tempPath, sha := seedValidatingCandidate(t, svc, jobs, "wr_active_publication_lease", "active-publication", "active-publication")
	owner := "active-browser-owner"
	if claimed, err := jobs.Claim(ctx, row.ID, owner, time.Minute); err != nil || claimed == nil {
		t.Fatalf("claim validating job = %+v, %v", claimed, err)
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	candidateID := candidate.ID
	publication := job.PublicationInput{
		ID:             job.NewID("publication"),
		JobID:          row.ID,
		CandidateID:    &candidateID,
		Role:           job.PublicationRoleMain,
		SHA256:         sha,
		QuarantinePath: tempPath,
		LeaseOwner:     &owner,
		Artifact: job.Artifact{
			SHA256: sha, SizeBytes: 1, MIME: "application/pdf", Path: dest,
		},
		FromState: job.StateValidating, ToState: job.StateReady,
		TransitionDetail: map[string]any{"candidate_id": candidate.ID, "sha256": sha},
	}
	if err := jobs.PreparePublication(ctx, publication); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("active lease recovery must defer rather than abort startup: %v", err)
	}
	prepared, err := jobs.PreparedPublications(ctx, row.ID)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("active lease publication = %+v, %v; want intact journal", prepared, err)
	}
	if err := jobs.Release(ctx, row.ID, owner); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("recover after lease release: %v", err)
	}
	recovered, err := jobs.Get(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.State != job.StateReady {
		t.Fatalf("recovered state = %s, want ready", recovered.State)
	}
}

func TestRecoverPreparedPublicationsSweepsAbandonedComponentStage(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)
	stage, err := svc.Artifacts.QuarantineDir(job.NewID("component-stage"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "abandoned.tmp"), []byte("abandoned"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("recover prepared publications: %v", err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("abandoned component stage remains at %s: %v", stage, err)
	}
}

// TestConsumePublishedPublicationKeepsQuarantineBytesOnCommitFailure pins the
// benign failure order directly against consumePublishedPublication: a commit
// failure must restore the journal row and leave the quarantine bytes in
// place. The package hook fails the commit after the row delete, so the bytes
// must still exist and the row must survive.
func TestConsumePublishedPublicationKeepsQuarantineBytesOnCommitFailure(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs, "wr_consume_commit_failure", "consume-commit", "consume-commit")
	if _, _, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)), SniffedMIME: "application/pdf",
	}); err != nil {
		t.Fatalf("validate: %v", err)
	}
	qdir, err := svc.Artifacts.QuarantineDir(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	quarantined := filepath.Join(qdir, "redundant.pdf")
	if err := os.WriteFile(quarantined, body, 0o600); err != nil {
		t.Fatal(err)
	}
	stored, err := jobs.GetArtifact(ctx, sha)
	if err != nil || stored == nil {
		t.Fatalf("artifact metadata = %+v, %v", stored, err)
	}
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_consume_commit_failure", JobID: row.ID, Role: job.PublicationRoleMain, SHA256: sha,
		QuarantinePath: quarantined, Artifact: *stored,
	}); err != nil {
		t.Fatal(err)
	}
	consumePublishedBeforeCommitForTest = func() error { return errors.New("consume commit interrupted") }
	t.Cleanup(func() { consumePublishedBeforeCommitForTest = nil })
	if _, err := svc.consumePublishedPublication(ctx, "publication_consume_commit_failure"); err == nil {
		t.Fatal("consume succeeded despite forced commit failure")
	}
	consumePublishedBeforeCommitForTest = nil
	prepared, err := jobs.PreparedPublications(ctx, row.ID)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared = %+v, %v; want the restored journal row", prepared, err)
	}
	if got, err := os.ReadFile(quarantined); err != nil || string(got) != string(body) {
		t.Fatalf("quarantine bytes = %q, %v; want intact after failed commit", got, err)
	}
}

// TestRecoverPreparedPublicationsKeepsJournalOnUnknownDestination pins the
// deferred row arm of reconcilePreparedPublicationsForOwner: a destination
// read error that is not absence is unknown, so recovery keeps the journal
// row and the artifact metadata and returns nil for the deferred row. A
// directory in place of the artifact file makes Verify fail on every OS.
func TestRecoverPreparedPublicationsKeepsJournalOnUnknownDestination(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id, err := jobs.CreateRequest(ctx, "wr_recover_unknown_destination", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	body := pdfBytes("unknown destination")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	qdir, err := svc.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(qdir, "candidate.tmp")
	if err := os.WriteFile(tempPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	publication := job.PublicationInput{
		ID: "publication_unknown_destination", JobID: id, Role: job.PublicationRoleMain, SHA256: sha,
		QuarantinePath: filepath.Join(qdir, "missing-quarantine.pdf"),
		Artifact: job.Artifact{
			SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
		},
	}
	if err := jobs.PreparePublication(ctx, publication); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `DELETE FROM job_artifacts`); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := svc.reconcilePreparedPublications(ctx, id); err != nil {
		t.Fatalf("deferred unknown destination must not fail startup: %v", err)
	}
	prepared, err := jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared = %+v, %v; want retained journal", prepared, err)
	}
	art, err := jobs.GetArtifact(ctx, sha)
	if err != nil || art == nil {
		t.Fatalf("artifact metadata = %+v, %v; want retained", art, err)
	}
	if _, err := os.Stat(tempPath); err != nil {
		t.Fatalf("quarantine file was collateral of unknown destination: %v", err)
	}
}

// TestRecoverPreparedPublicationsKeepsJournalOnUnknownQuarantine pins the
// quarantine arm the same way: a directory in place of the expected
// quarantine file is not absence, so recovery keeps the journal row and the
// artifact metadata and returns nil for the deferred row.
func TestRecoverPreparedPublicationsKeepsJournalOnUnknownQuarantine(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id, err := jobs.CreateRequest(ctx, "wr_recover_unknown_quarantine", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	body := pdfBytes("unknown quarantine")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	qdir, err := svc.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	quarantineAsDir := filepath.Join(qdir, "unexpected-dir")
	if err := os.MkdirAll(quarantineAsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("fixture destination = %v; want genuinely absent so only the quarantine probe defers", err)
	}
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_unknown_quarantine", JobID: id, Role: job.PublicationRoleMain, SHA256: sha,
		QuarantinePath: quarantineAsDir,
		Artifact: job.Artifact{
			SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
		},
	}); err != nil {
		t.Fatal(err)
	}
	prepared, err := jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared = %+v, %v; want one durable owner", prepared, err)
	}
	if err := svc.reconcilePreparedPublications(ctx, id); err != nil {
		t.Fatalf("deferred unknown quarantine must not fail startup: %v", err)
	}
	prepared, err = jobs.PreparedPublications(ctx, id)
	if err != nil || len(prepared) != 1 {
		t.Fatalf("prepared = %+v, %v; want retained journal", prepared, err)
	}
	art, err := jobs.GetArtifact(ctx, sha)
	if err != nil || art == nil {
		t.Fatalf("artifact metadata = %+v, %v; want retained", art, err)
	}
	if _, err := svc.Jobs.HasPublicationEdge(ctx, id, sha, job.PublicationRoleMain); err != nil {
		t.Fatalf("edge check = %v; want a clean probe after unknown quarantine", err)
	}
}

// TestRecoverPreparedPublicationsContinuesPastUnknownRow settles one
// recoverable publication while an earlier unknown row defers: startup must
// return nil and the deferred row keeps its journal metadata.
func TestRecoverPreparedPublicationsContinuesPastUnknownRow(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	unknownID, err := jobs.CreateRequest(ctx, "wr_recover_unknown_first", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	unknownBody := pdfBytes("unknown first")
	unknownSum := sha256.Sum256(unknownBody)
	unknownSHA := hex.EncodeToString(unknownSum[:])
	unknownQDir, err := svc.Artifacts.QuarantineDir(unknownID)
	if err != nil {
		t.Fatal(err)
	}
	unknownDest, err := svc.Artifacts.ArtifactPath(unknownSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_unknown_first", JobID: unknownID, Role: job.PublicationRoleMain, SHA256: unknownSHA,
		QuarantinePath: filepath.Join(unknownQDir, "missing-quarantine.pdf"),
		Artifact: job.Artifact{
			SHA256: unknownSHA, SizeBytes: int64(len(unknownBody)), MIME: "application/pdf",
			PageCount: 1, Path: unknownDest, IdentityResult: "pass",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unknownDest, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `DELETE FROM job_artifacts`); err != nil {
		t.Fatal(err)
	}
	cleanID, err := jobs.CreateRequest(ctx, "wr_recover_clean_second", work.Work{DOI: "10.1003/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	cleanBody := pdfBytes("clean second")
	cleanSum := sha256.Sum256(cleanBody)
	cleanSHA := hex.EncodeToString(cleanSum[:])
	cleanQDir, err := svc.Artifacts.QuarantineDir(cleanID)
	if err != nil {
		t.Fatal(err)
	}
	cleanDest, err := svc.Artifacts.ArtifactPath(cleanSHA)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cleanDest, cleanBody, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_clean_second", JobID: cleanID, Role: job.PublicationRoleMain, SHA256: cleanSHA,
		QuarantinePath: filepath.Join(cleanQDir, "missing-quarantine.pdf"),
		Artifact: job.Artifact{
			SHA256: cleanSHA, SizeBytes: int64(len(cleanBody)), MIME: "application/pdf",
			PageCount: 1, Path: cleanDest, IdentityResult: "pass",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("startup recovery must defer the unknown row and continue: %v", err)
	}
	unknownPrepared, err := jobs.PreparedPublications(ctx, unknownID)
	if err != nil || len(unknownPrepared) != 1 {
		t.Fatalf("unknown prepared = %+v, %v; want deferred journal", unknownPrepared, err)
	}
	if art, err := jobs.GetArtifact(ctx, unknownSHA); err != nil || art == nil {
		t.Fatalf("unknown artifact = %+v, %v; want retained", art, err)
	}
	cleanPrepared, err := jobs.PreparedPublications(ctx, cleanID)
	if err != nil || len(cleanPrepared) != 0 {
		t.Fatalf("clean prepared = %+v, %v; want settled", cleanPrepared, err)
	}
}

// TestProcessDefersWorkerOnUnknownPublicationPresence pins the Process path:
// an unknown row defers the worker's own publication instead of failing it,
// and the journal survives so a later tick retries.
func TestProcessDefersWorkerOnUnknownPublicationPresence(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Fetch = fakeDownload(new(int))
	svc.Validate = passValidation()
	id, err := jobs.CreateRequest(ctx, "wr_process_unknown_publication", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateFetching, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateFetching, job.StateValidating, nil); err != nil {
		t.Fatal(err)
	}
	body := pdfBytes("process unknown")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	qdir, err := svc.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(qdir, "candidate.tmp")
	if err := os.WriteFile(tempPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	publication := job.PublicationInput{
		ID: "publication_process_unknown", JobID: id, Role: job.PublicationRoleMain, SHA256: sha,
		QuarantinePath: tempPath,
		Artifact: job.Artifact{
			SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
		},
		FromState: job.StateValidating, ToState: job.StateReady,
		TransitionDetail: map[string]any{"source": "fixture"},
	}
	if err := jobs.PreparePublication(ctx, publication); err != nil {
		t.Fatal(err)
	}
	// The destination exists as a directory: Verify fails with a non-absence
	// error, so Process must defer the worker row instead of failing it.
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	claimed, err := jobs.Claim(ctx, id, "process-owner", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v; want leased row", claimed, err)
	}
	if err := svc.Process(ctx, claimed); err != nil {
		t.Fatalf("worker must defer the unknown row, not fail: %v", err)
	}
	deferred, err := jobs.PreparedPublications(ctx, id)
	if err != nil || len(deferred) != 1 {
		t.Fatalf("deferred = %+v, %v; want retained journal", deferred, err)
	}
	parked, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != job.StateRetryWait || parked.RetryAt == "" {
		t.Fatalf("parked = %+v; want retry_wait with a future retry_at so the worker does not hot-loop", parked)
	}
	if at, err := time.Parse(time.RFC3339Nano, parked.RetryAt); err != nil || !at.After(time.Now().Add(-time.Minute)) {
		t.Fatalf("retry_at = %q, %v; want a future schedule", parked.RetryAt, err)
	}
	// The worker released the job, but the retry time has not lapsed: a
	// second claim must not pick the deferred job back up immediately.
	if again, err := jobs.ClaimNext(ctx, "process-owner-2", time.Minute); err != nil || again != nil {
		t.Fatalf("second claim = %+v, %v; want nil before the retry time", again, err)
	}
}

// TestDeferredWorkerPublicationSettlesAfterFilesystemHeals follows a worker
// publication through its deferral: the park moves the job out of the state the
// journal row names, and the accepted PDF must still be published once the
// filesystem answers again, by a restart, by the next worker claim, or after the
// operator retried the waiting job.
func TestDeferredWorkerPublicationSettlesAfterFilesystemHeals(t *testing.T) {
	for _, route := range []string{"restart", "worker", "retry"} {
		t.Run(route, func(t *testing.T) {
			ctx := context.Background()
			svc, jobs := newTestService(t)
			svc.Fetch = fakeDownload(new(int))
			svc.Validate = passValidation()
			id, err := jobs.CreateRequest(ctx, "wr_deferred_heals_"+route, work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
				AccessMode: config.ModeConservative, DesiredVersion: "any",
			}, nil, job.PrincipalUnknown)
			if err != nil {
				t.Fatal(err)
			}
			for _, edge := range [][2]string{
				{job.StateQueued, job.StateResolving},
				{job.StateResolving, job.StateFetching},
				{job.StateFetching, job.StateValidating},
			} {
				if err := jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
					t.Fatal(err)
				}
			}
			body := pdfBytes("deferred heals " + route)
			sum := sha256.Sum256(body)
			sha := hex.EncodeToString(sum[:])
			qdir, err := svc.Artifacts.QuarantineDir(id)
			if err != nil {
				t.Fatal(err)
			}
			tempPath := filepath.Join(qdir, "candidate.tmp")
			if err := os.WriteFile(tempPath, body, 0o600); err != nil {
				t.Fatal(err)
			}
			dest, err := svc.Artifacts.ArtifactPath(sha)
			if err != nil {
				t.Fatal(err)
			}
			if err := jobs.PreparePublication(ctx, job.PublicationInput{
				ID: "publication_deferred_heals_" + route, JobID: id, Role: job.PublicationRoleMain, SHA256: sha,
				QuarantinePath: tempPath,
				Artifact: job.Artifact{
					SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
				},
				FromState: job.StateValidating, ToState: job.StateReady,
				TransitionDetail: map[string]any{"source": "fixture"},
			}); err != nil {
				t.Fatal(err)
			}
			// A directory at the destination makes its presence unknown.
			if err := os.MkdirAll(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := svc.RecoverPreparedPublications(ctx); err != nil {
				t.Fatalf("recovery must defer the unknown row: %v", err)
			}
			if parked, err := jobs.Get(ctx, id); err != nil || parked.State != job.StateRetryWait {
				t.Fatalf("deferred job = %+v, %v; want retry_wait", parked, err)
			}
			if err := os.Remove(dest); err != nil {
				t.Fatal(err)
			}
			switch route {
			case "retry":
				if err := jobs.Retry(ctx, id); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "restart":
				if err := svc.RecoverPreparedPublications(ctx); err != nil {
					t.Fatalf("recovery after heal: %v", err)
				}
			case "worker":
				if _, err := jobs.S.DB().ExecContext(ctx,
					`UPDATE jobs SET retry_at = '2020-01-01T00:00:00Z' WHERE id = ?`, id); err != nil {
					t.Fatal(err)
				}
				row, err := jobs.ClaimNext(ctx, "healed-worker", time.Minute)
				if err != nil || row == nil {
					t.Fatalf("claim after backoff = %+v, %v", row, err)
				}
				if err := svc.Process(ctx, row); err != nil {
					t.Fatalf("worker after heal: %v", err)
				}
			}
			ready, err := jobs.Get(ctx, id)
			if err != nil || ready.State != job.StateReady || ready.ArtifactSHA256 != sha {
				t.Fatalf("job after heal = %+v, %v; want ready with the published artifact", ready, err)
			}
			if err := svc.Artifacts.Verify(sha); err != nil {
				t.Fatalf("published artifact: %v", err)
			}
			if prepared, err := jobs.PreparedPublications(ctx, id); err != nil || len(prepared) != 0 {
				t.Fatalf("journal after heal = %+v, %v; want none", prepared, err)
			}
			events, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			from := ""
			for _, event := range events {
				detail, _ := event["detail"].(map[string]any)
				if event["kind"] == "job.transition" && detail["to"] == job.StateReady {
					from, _ = detail["from"].(string)
				}
			}
			// The recorded acceptance is the journal's own: readers such as the
			// adapter repair link match validating -> ready.
			if from != job.StateValidating {
				t.Fatalf("ready transition from = %q, want %s", from, job.StateValidating)
			}
		})
	}
}

// TestPreparedPublicationRecoveryMaintenanceSettlesAfterFilesystemHeals pins
// the maintenance pass: a deferred row on a non-runnable job is retried by
// RunDue without waiting for the next daemon start, and settles once the
// destination heals.
func TestPreparedPublicationRecoveryMaintenanceSettlesAfterFilesystemHeals(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id, err := jobs.CreateRequest(ctx, "wr_maintenance_unknown_heals", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateAwaitingHuman, nil); err != nil {
		t.Fatal(err)
	}
	body := pdfBytes("maintenance heals")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	qdir, err := svc.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_maintenance_heals", JobID: id, Role: job.PublicationRoleMain, SHA256: sha,
		QuarantinePath: filepath.Join(qdir, "missing-quarantine.pdf"),
		Artifact: job.Artifact{
			SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
		t.Fatalf("maintenance must defer the unknown row, not fail: %v", err)
	}
	if prepared, err := jobs.PreparedPublications(ctx, id); err != nil || len(prepared) != 1 {
		t.Fatalf("deferred = %+v, %v; want retained journal", prepared, err)
	}
	if err := os.RemoveAll(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
		t.Fatalf("maintenance retry after heal: %v", err)
	}
	if prepared, err := jobs.PreparedPublications(ctx, id); err != nil || len(prepared) != 0 {
		t.Fatalf("settled = %+v, %v; want no journal rows after heal", prepared, err)
	}
}

// TestDeferredPublicationLogsOnlyOnTransitionIntoDeferral pins the quiet
// maintenance contract: repeating the recovery pass while a row stays
// unknown must not log one line per row per pass. The first pass logs the
// deferral; the second pass keeps the journal silently.
func TestDeferredPublicationLogsOnlyOnTransitionIntoDeferral(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id, err := jobs.CreateRequest(ctx, "wr_deferred_log_once", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateAwaitingHuman, nil); err != nil {
		t.Fatal(err)
	}
	body := pdfBytes("log once")
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	qdir, err := svc.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_log_once", JobID: id, Role: job.PublicationRoleMain, SHA256: sha,
		QuarantinePath: filepath.Join(qdir, "missing-quarantine.pdf"),
		Artifact: job.Artifact{
			SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
		t.Fatalf("first maintenance: %v", err)
	}
	if got := strings.Count(logs.String(), "publication_log_once"); got != 1 {
		t.Fatalf("first pass log mentions = %d, want 1; output:\n%s", got, logs.String())
	}
	logs.Reset()
	if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
		t.Fatalf("second maintenance: %v", err)
	}
	if got := strings.Count(logs.String(), "publication_log_once"); got != 0 {
		t.Fatalf("second pass log mentions = %d, want 0; output:\n%s", got, logs.String())
	}
	if prepared, err := jobs.PreparedPublications(ctx, id); err != nil || len(prepared) != 1 {
		t.Fatalf("deferred = %+v, %v; want retained journal", prepared, err)
	}
}

// TestParkDeferredPublicationJobEscalatesBackoff pins the escalating park:
// repeated deferrals of the same runnable job push retry_at out by doubling
// delays capped at one hour, so a permanently broken filesystem does not
// cycle at a fixed delay.
func TestParkDeferredPublicationJobEscalatesBackoff(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.RetryDelay = time.Minute
	base := time.Date(2026, time.October, 26, 12, 0, 0, 0, time.UTC)
	svc.Now = func() time.Time { return base }
	id, err := jobs.CreateRequest(ctx, "wr_deferred_backoff", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateFetching, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateFetching, job.StateValidating, nil); err != nil {
		t.Fatal(err)
	}
	if !svc.parkDeferredPublicationJob(ctx, id, "publication_presence_unknown", "test") {
		t.Fatal("first park must schedule the validating job")
	}
	first, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if first.State != job.StateRetryWait {
		t.Fatalf("state = %s, want retry_wait after first park", first.State)
	}
	wantFirst := base.Add(time.Minute)
	if got, err := time.Parse(time.RFC3339Nano, first.RetryAt); err != nil || !got.Equal(wantFirst) {
		t.Fatalf("retry_at = %q, %v; want %s", first.RetryAt, err, wantFirst.Format(time.RFC3339Nano))
	}
	svc.Now = func() time.Time { return base.Add(61 * time.Minute) }
	if !svc.parkDeferredPublicationJob(ctx, id, "publication_presence_unknown", "test") {
		t.Fatal("second park must push an already-parked job out again")
	}
	second, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	wantSecond := base.Add(61*time.Minute + 2*time.Minute)
	if got, err := time.Parse(time.RFC3339Nano, second.RetryAt); err != nil || !got.Equal(wantSecond) {
		t.Fatalf("retry_at = %q, %v; want doubled %s", second.RetryAt, err, wantSecond.Format(time.RFC3339Nano))
	}
	svc.Now = func() time.Time { return base.Add(5 * time.Hour) }
	for range 10 {
		if !svc.parkDeferredPublicationJob(ctx, id, "publication_presence_unknown", "test") {
			t.Fatal("park must keep pushing retry_at out")
		}
	}
	capped, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := time.Parse(time.RFC3339Nano, capped.RetryAt)
	if err != nil {
		t.Fatal(err)
	}
	if latest := svc.Now().Add(time.Hour); got.After(latest.Add(time.Second)) {
		t.Fatalf("retry_at = %s; want capped at one hour past now (%s)", got.Format(time.RFC3339Nano), latest.Format(time.RFC3339Nano))
	}
}

func TestSubmitRequiresExplicitAccessMode(t *testing.T) {
	svc, _ := newTestService(t)
	svc.Config.AccessMode = ""
	_, err := svc.Submit(context.Background(), doiRequest("wr_no_mode_01"))
	var unset *config.ErrAccessModeUnset
	if !errors.As(err, &unset) {
		t.Fatalf("submit err = %v, want ErrAccessModeUnset", err)
	}
}

// Accepting an identity review confirms the bytes are the right work, never
// which version they are (ADR-0007). A browser-adopted candidate that still
// carries a version claim from before papio stopped synthesizing one must be
// stored as unknown once the accepted bytes resume; a resolver candidate's
// version came from its source and must survive unchanged.
func TestAcceptedIdentityReviewResumesAndRecordsOverride(t *testing.T) {
	for _, tc := range []struct {
		source, wantVersion string
	}{
		{source: "fixture", wantVersion: resolver.VersionPublished},
		{source: "browser", wantVersion: resolver.VersionUnknown},
	} {
		t.Run(tc.source, func(t *testing.T) {
			testAcceptedIdentityReviewResumes(t, tc.source, tc.wantVersion)
		})
	}
}

// testAcceptedIdentityReviewResumes parks a fetched candidate for identity
// review, relabels its stored source to candidateSource (a legacy
// browser-adopted row cannot come from a resolver), accepts the review and
// resumes it.
func testAcceptedIdentityReviewResumes(t *testing.T, candidateSource, wantVersion string) {
	svc, jobs := newTestService(t)
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/review.pdf", Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text: pdf.TextReport{Chars: 2000}, Identity: pdf.IdentityDecision{Result: pdf.IdentityReview},
		}, nil
	}
	id, err := svc.Submit(context.Background(), doiRequest("wr_review_resume"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "first-worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("first claim = %+v, %v", row, err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	parked, _ := jobs.Get(context.Background(), id)
	if parked.State != job.StateNeedsReview {
		t.Fatalf("initial review state = %+v", parked)
	}
	actions, err := jobs.ListHumanActions(context.Background(), true)
	if err != nil || len(actions) != 1 || actions[0].Kind != "verify_identity" || !strings.Contains(actions[0].Detail, "local quarantine file:") ||
		actions[0].CandidateID <= 0 || actions[0].QuarantinePath == "" || len(actions[0].QuarantineSHA256) != 64 || actions[0].Revision != 1 {
		t.Fatalf("review action = %+v, %v", actions, err)
	}
	reviews, _, err := jobs.ReviewActions(context.Background(), true, "", 1, actions[0].ID)
	if err != nil || len(reviews) != 1 || reviews[0].ReviewEvidence == nil || reviews[0].ReviewEvidence.Text != "2000 characters; PDF pages: 2" {
		t.Fatalf("ordinary parked review evidence = %+v, %v", reviews, err)
	}
	if candidateSource != "fixture" {
		if _, err := jobs.S.DB().ExecContext(context.Background(), `UPDATE candidates SET source = ? WHERE id = ?`, candidateSource, actions[0].CandidateID); err != nil {
			t.Fatal(err)
		}
	}
	if parkedCandidate, err := jobs.GetCandidate(context.Background(), actions[0].CandidateID); err != nil || parkedCandidate.Version != resolver.VersionPublished || parkedCandidate.Source != candidateSource {
		t.Fatalf("parked candidate = %+v, %v; want a %s row with a stored version claim before resume", parkedCandidate, err, candidateSource)
	}
	resolution, err := jobs.ResolveReviewCAS(context.Background(), job.ResolveReviewInput{
		ActionID: actions[0].ID, Verdict: "accept", ExpectedRevision: actions[0].Revision,
		ExpectedSHA256: actions[0].QuarantineSHA256,
	})
	if err != nil || resolution.Outcome != job.ReviewApplied || resolution.State != job.StateFetching {
		t.Fatalf("accept review = %+v, %v", resolution, err)
	}
	row, err = jobs.ClaimNext(context.Background(), "second-worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("resumed claim = %+v, %v", row, err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	ready, _ := jobs.Get(context.Background(), id)
	if ready.State != job.StateReady || ready.ArtifactSHA256 != actions[0].QuarantineSHA256 || fetches != 1 {
		t.Fatalf("review-resumed result = %+v; fetches=%d", ready, fetches)
	}
	artifact, err := jobs.GetArtifact(context.Background(), ready.ArtifactSHA256)
	if err != nil || artifact == nil || artifact.IdentityResult != "user_confirmed" {
		t.Fatalf("accepted review artifact = %+v, %v", artifact, err)
	}
	events, _ := jobs.Events(context.Background(), id)
	foundOverride := false
	for _, event := range events {
		detail, _ := event["detail"].(map[string]any)
		if detail["reason"] == "human_identity_override" {
			foundOverride = true
		}
	}
	if !foundOverride {
		t.Fatalf("events missing human_identity_override: %+v", events)
	}
	// Read the persisted row: the in-memory copy the resume validated is not
	// what later readers see.
	resumed, err := jobs.GetCandidate(context.Background(), actions[0].CandidateID)
	if err != nil || resumed.Version != wantVersion {
		t.Fatalf("resumed %s candidate = %+v, %v; want stored version %q", candidateSource, resumed, err, wantVersion)
	}
}

func TestAcceptedIdentityReviewRedownloadsWhenQuarantineIsMissing(t *testing.T) {
	svc, jobs := newTestService(t)
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/review-missing.pdf", Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text: pdf.TextReport{Chars: 2000}, Identity: pdf.IdentityDecision{Result: pdf.IdentityReview},
		}, nil
	}
	id, err := svc.Submit(context.Background(), doiRequest("wr_review_missing"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "first-worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("first claim = %+v, %v", row, err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	actions, err := jobs.ListHumanActions(context.Background(), true)
	if err != nil || len(actions) != 1 {
		t.Fatalf("review action = %+v, %v", actions, err)
	}
	if err := os.Remove(actions[0].QuarantinePath); err != nil {
		t.Fatal(err)
	}
	resolution, err := jobs.ResolveReviewCAS(context.Background(), job.ResolveReviewInput{
		ActionID: actions[0].ID, Verdict: "accept", ExpectedRevision: actions[0].Revision,
		ExpectedSHA256: actions[0].QuarantineSHA256,
	})
	if err != nil || resolution.Outcome != job.ReviewApplied || resolution.State != job.StateFetching {
		t.Fatalf("accept review = %+v, %v", resolution, err)
	}
	row, err = jobs.ClaimNext(context.Background(), "second-worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("resumed claim = %+v, %v", row, err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	ready, err := jobs.Get(context.Background(), id)
	if err != nil || ready.State != job.StateReady || fetches != 2 {
		t.Fatalf("missing-review-file result = %+v; fetches=%d, err=%v", ready, fetches, err)
	}
}

// An accept names one digest. When the reviewed file is gone and the source
// serves other bytes, nobody has looked at those: they are judged again.
func TestAcceptedIdentityReviewDoesNotCoverOtherRefetchedBytes(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/review-changed.pdf", Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = func(_ context.Context, _ resolver.Candidate, dest string) (fetch.Result, error) {
		fetches++
		body := pdfBytes(fmt.Sprintf("served body %d", fetches))
		if err := os.WriteFile(dest, body, 0o600); err != nil {
			return fetch.Result{}, err
		}
		sum := sha256.Sum256(body)
		return fetch.Result{
			TempPath: dest, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(body)),
			SniffedMIME: "application/pdf", ContentType: "application/pdf", HTTPStatus: 200,
		}, nil
	}
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text: pdf.TextReport{Chars: 2000}, Identity: pdf.IdentityDecision{Result: pdf.IdentityReview},
		}, nil
	}
	id, err := svc.Submit(ctx, doiRequest("wr_review_changed"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "first-worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("first claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil || len(actions) != 1 {
		t.Fatalf("review action = %+v, %v", actions, err)
	}
	reviewed := actions[0].QuarantineSHA256
	if err := os.Remove(actions[0].QuarantinePath); err != nil {
		t.Fatal(err)
	}
	if resolution, err := jobs.ResolveReviewCAS(ctx, job.ResolveReviewInput{
		ActionID: actions[0].ID, Verdict: "accept", ExpectedRevision: actions[0].Revision, ExpectedSHA256: reviewed,
	}); err != nil || resolution.Outcome != job.ReviewApplied {
		t.Fatalf("accept review = %+v, %v", resolution, err)
	}
	row, err = jobs.ClaimNext(ctx, "second-worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("resumed claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	got, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	actions, err = jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != job.StateNeedsReview || fetches != 2 || len(actions) != 1 ||
		actions[0].QuarantineSHA256 == "" || actions[0].QuarantineSHA256 == reviewed {
		t.Fatalf("unreviewed bytes after refetch: state=%s artifact=%s fetches=%d actions=%+v; want needs_review on the new bytes",
			got.State, got.ArtifactSHA256, fetches, actions)
	}
}

// An unsafe_pdf accept answers a question about active content. When the file
// turns out clean afterwards, a doubt about which work it is still goes to the
// operator, who was never asked.
func TestAcceptedUnsafeReviewDoesNotAnswerAnIdentityDoubt(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	row, candidate, body, tempPath, bytesSHA := seedValidatingCandidate(t, svc, jobs, "wr_unsafe_accept_identity", "unsafe-accept", "unsafe accept")
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE candidates SET review_override = 1 WHERE id = ?`, candidate.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `INSERT INTO human_actions
		(job_id, kind, status, detail, created_at, resolved_at, candidate_id, quarantine_path, quarantine_sha256)
		VALUES (?, 'unsafe_pdf', 'resolved', 'reviewed', '2026-09-23T00:00:00Z', '2026-09-23T00:00:01Z', ?, ?, ?)`,
		row.ID, candidate.ID, tempPath, bytesSHA); err != nil {
		t.Fatal(err)
	}
	candidate, err := jobs.GetCandidate(ctx, candidate.ID)
	if err != nil {
		t.Fatal(err)
	}
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 2},
			Text: pdf.TextReport{Chars: 2000}, Identity: pdf.IdentityDecision{Result: pdf.IdentityReview},
		}, nil
	}
	accepted, parked, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: tempPath, SHA256: bytesSHA, SizeBytes: int64(len(body)), SniffedMIME: "application/pdf",
	})
	if err != nil {
		t.Fatal(err)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if accepted || !parked || len(actions) != 1 || actions[0].Kind != "verify_identity" {
		t.Fatalf("accepted=%t parked=%t actions=%+v; want one open verify_identity", accepted, parked, actions)
	}
}

// The accept is what makes the reviewed file the answer, so a daemon restart
// must not delete that file and fetch another, whether it comes before a worker
// reaches the job, while the file is validated, or as a crash whose lease
// outlives the restart.
func TestAcceptedIdentityReviewSurvivesDaemonRestart(t *testing.T) {
	for _, interruption := range []string{"queued", "shutdown", "crash"} {
		t.Run(interruption, func(t *testing.T) {
			ctx := context.Background()
			svc, jobs := newTestService(t)
			adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
				Source: "fixture", URL: "https://example.test/review-restart.pdf", Version: resolver.VersionPublished,
				AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
			}}}
			svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
			fetches := 0
			svc.Fetch = fakeDownload(&fetches)
			svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
				return pdf.ValidationReport{
					Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 2},
					Text: pdf.TextReport{Chars: 2000}, Identity: pdf.IdentityDecision{Result: pdf.IdentityReview},
				}, nil
			}
			id, err := svc.Submit(ctx, doiRequest("wr_review_restart_"+interruption))
			if err != nil {
				t.Fatal(err)
			}
			row, err := jobs.ClaimNext(ctx, "first-worker", time.Minute)
			if err != nil || row == nil {
				t.Fatalf("first claim = %+v, %v", row, err)
			}
			if err := svc.Process(ctx, row); err != nil {
				t.Fatal(err)
			}
			actions, err := jobs.ListHumanActions(ctx, true)
			if err != nil || len(actions) != 1 {
				t.Fatalf("review action = %+v, %v", actions, err)
			}
			reviewed := actions[0].QuarantineSHA256
			if resolution, err := jobs.ResolveReviewCAS(ctx, job.ResolveReviewInput{
				ActionID: actions[0].ID, Verdict: "accept", ExpectedRevision: actions[0].Revision, ExpectedSHA256: reviewed,
			}); err != nil || resolution.Outcome != job.ReviewApplied {
				t.Fatalf("accept review = %+v, %v", resolution, err)
			}
			switch interruption {
			case "shutdown":
				running, stop := context.WithCancel(ctx)
				validate := svc.Validate
				svc.Validate = func(ctx context.Context, _, _ string, _ work.Work) (pdf.ValidationReport, error) {
					stop()
					return pdf.ValidationReport{}, ctx.Err()
				}
				row, err = jobs.ClaimNext(ctx, "stopping-worker", time.Minute)
				if err != nil || row == nil {
					t.Fatalf("claim before shutdown = %+v, %v", row, err)
				}
				if err := svc.Process(running, row); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted pass = %v, want context canceled", err)
				}
				if err := jobs.Release(ctx, id, "stopping-worker"); err != nil {
					t.Fatal(err)
				}
				svc.Validate = validate
			case "crash":
				if err := jobs.Transition(ctx, id, job.StateFetching, job.StateValidating, nil); err != nil {
					t.Fatal(err)
				}
				if _, err := jobs.S.DB().ExecContext(ctx,
					`UPDATE jobs SET lease_owner = 'dead-worker', lease_expires_at = '2999-01-01T00:00:00Z' WHERE id = ?`, id); err != nil {
					t.Fatal(err)
				}
			}
			// What Scheduler.Run does at startup before any worker claims a job.
			if err := svc.RecoverPreparedPublications(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.RecoverStale(ctx); err != nil {
				t.Fatal(err)
			}
			if interruption == "crash" {
				if _, err := jobs.S.DB().ExecContext(ctx,
					`UPDATE jobs SET lease_expires_at = '2020-01-01T00:00:00Z' WHERE id = ?`, id); err != nil {
					t.Fatal(err)
				}
			}
			row, err = jobs.ClaimNext(ctx, "second-worker", time.Minute)
			if err != nil || row == nil || row.ID != id {
				t.Fatalf("resumed claim = %+v, %v", row, err)
			}
			if err := svc.Process(ctx, row); err != nil {
				t.Fatal(err)
			}
			ready, err := jobs.Get(ctx, id)
			if err != nil || ready.State != job.StateReady || ready.ArtifactSHA256 != reviewed || fetches != 1 {
				t.Fatalf("after restart: job=%+v fetches=%d err=%v; want ready with the reviewed bytes and no refetch", ready, fetches, err)
			}
		})
	}
}

// Live 2026-09-23: job_c988… parked verify_identity because its PDF was
// JSTOR's copy of the requested SAGE article, whose front matter prints
// JSTOR's own 10.2307 DOI. The operator accepted those exact bytes, and the
// reuse pass re-ran the automatic foreign-DOI rejection over them: wrong_work,
// then back to acquisition with a fresh handoff. The accept must hold for the
// sha256-bound bytes it named; the automatic check must still park them first.
func TestAcceptedForeignDOIReviewPromotesTheAcceptedBytes(t *testing.T) {
	svc, jobs := newTestService(t)
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/jstor-copy.pdf", Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	excerpt := "DOI: 10.2307/48596942\nIt's Time to Broaden the Replicability Conversation\nJennifer L. Tackett\n"
	svc.Validate = func(_ context.Context, _, _ string, target work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 8},
			Text:     pdf.TextReport{Chars: int64(len(excerpt)), Excerpt: excerpt},
			Identity: pdf.MatchIdentity(excerpt, target),
		}, nil
	}
	ctx := context.Background()
	id, err := svc.Submit(ctx, doiRequest("wr_foreign_doi_accept"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "first-worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("first claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	parked, _ := jobs.Get(ctx, id)
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil || parked.State != job.StateNeedsReview || len(actions) != 1 || actions[0].Kind != "verify_identity" ||
		!strings.Contains(actions[0].Detail, "10.2307/48596942") || len(actions[0].QuarantineSHA256) != 64 {
		t.Fatalf("unaccepted foreign-DOI bytes: job=%+v actions=%+v err=%v; want needs_review on one verify_identity", parked, actions, err)
	}
	reviews, _, err := jobs.ReviewActions(ctx, true, "", 1, actions[0].ID)
	if err != nil || len(reviews) != 1 || reviews[0].ReviewEvidence == nil {
		t.Fatalf("missing parked evidence: %+v, %v", reviews, err)
	}
	if e := reviews[0].ReviewEvidence; !e.ForeignDOI || e.FoundDOI != "10.2307/48596942" || e.RequestedDOI != parked.Work.DOI {
		t.Fatalf("parked DOI comparison = %+v", e)
	}
	resolution, err := jobs.ResolveReviewCAS(ctx, job.ResolveReviewInput{
		ActionID: actions[0].ID, Verdict: "accept", ExpectedRevision: actions[0].Revision,
		ExpectedSHA256: actions[0].QuarantineSHA256,
	})
	if err != nil || resolution.Outcome != job.ReviewApplied || resolution.State != job.StateFetching {
		t.Fatalf("accept review = %+v, %v", resolution, err)
	}
	row, err = jobs.ClaimNext(ctx, "second-worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("resumed claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	ready, _ := jobs.Get(ctx, id)
	if ready.State != job.StateReady || ready.ArtifactSHA256 != actions[0].QuarantineSHA256 || fetches != 1 {
		t.Fatalf("accepted foreign-DOI bytes: job=%+v fetches=%d; want ready with the accepted sha and no refetch", ready, fetches)
	}
	artifact, err := jobs.GetArtifact(ctx, ready.ArtifactSHA256)
	if err != nil || artifact == nil || artifact.IdentityResult != "user_confirmed" {
		t.Fatalf("accepted artifact = %+v, %v; want identity user_confirmed", artifact, err)
	}
	events, _ := jobs.Events(ctx, id)
	recorded := false
	for _, event := range events {
		detail, _ := event["detail"].(map[string]any)
		if event["kind"] == "job.transition" && detail["to"] == job.StateReady {
			recorded = detail["reason"] == "review_accepted" && detail["identity_override"] == "operator"
		}
	}
	if !recorded {
		t.Fatalf("ready transition does not record the operator override: %+v", events)
	}
}

func TestReviewOverrideDoesNotBypassRejectOrUnsafePDF(t *testing.T) {
	const bytesSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reject := pdf.ValidationReport{
		Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true},
		Text: pdf.TextReport{Chars: 2000}, Identity: pdf.IdentityDecision{Result: pdf.IdentityReject},
	}
	foreignDOI := reject
	foreignDOI.Identity.ForeignDOI = true
	// Each case carries the resolved review on the candidate, if any. Only a
	// verify_identity accept naming these exact bytes answers a foreign DOI.
	for name, test := range map[string]struct {
		report     pdf.ValidationReport
		reviewKind string
		reviewSHA  string
	}{
		"identity_reject":             {report: reject, reviewKind: "verify_identity", reviewSHA: bytesSHA},
		"foreign_doi_without_accept":  {report: foreignDOI},
		"foreign_doi_other_bytes":     {report: foreignDOI, reviewKind: "verify_identity", reviewSHA: strings.Repeat("b", 64)},
		"foreign_doi_unsafe_accepted": {report: foreignDOI, reviewKind: "unsafe_pdf", reviewSHA: bytesSHA},
		"unsafe_pdf": {report: pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Encrypted: true},
			Text: pdf.TextReport{Chars: 2000}, Identity: pdf.IdentityDecision{Result: pdf.IdentityReview},
		}, reviewKind: "verify_identity", reviewSHA: bytesSHA},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			svc, jobs := newTestService(t)
			svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
				return test.report, nil
			}
			id, err := jobs.CreateRequest(ctx, "wr_override_"+name, work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
				AccessMode: config.ModeConservative, DesiredVersion: "any",
			}, nil, job.PrincipalUnknown)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.InsertCandidates(ctx, id, []job.Candidate{{
				JobID: id, Source: "fixture", URLRedacted: "https://example.test/" + name + ".pdf", URLKey: name,
				Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
				ReviewOverride: true,
			}}); err != nil {
				t.Fatal(err)
			}
			candidate, _ := jobs.NextPendingCandidate(ctx, id)
			if test.reviewKind != "" {
				if _, err := jobs.S.DB().ExecContext(ctx, `INSERT INTO human_actions
					(job_id, kind, status, detail, created_at, resolved_at, candidate_id, quarantine_path, quarantine_sha256)
					VALUES (?, ?, 'resolved', 'reviewed', '2026-09-23T00:00:00Z', '2026-09-23T00:00:01Z', ?, '/tmp/reviewed.pdf', ?)`,
					id, test.reviewKind, candidate.ID, test.reviewSHA); err != nil {
					t.Fatal(err)
				}
			}
			for _, edge := range [][2]string{
				{job.StateQueued, job.StateResolving},
				{job.StateResolving, job.StateFetching},
				{job.StateFetching, job.StateValidating},
			} {
				if err := jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
					t.Fatal(err)
				}
			}
			row, _ := jobs.Get(ctx, id)
			temp := t.TempDir() + "/candidate.pdf"
			if err := os.WriteFile(temp, pdfBytes(name), 0o600); err != nil {
				t.Fatal(err)
			}
			accepted, parked, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
				TempPath: temp, SHA256: bytesSHA, SniffedMIME: "application/pdf",
			})
			if err != nil {
				t.Fatal(err)
			}
			got, _ := jobs.Get(ctx, id)
			if name == "unsafe_pdf" {
				if accepted || !parked || got.State != job.StateNeedsReview {
					t.Fatalf("unsafe PDF bypassed by override: accepted=%t parked=%t job=%+v", accepted, parked, got)
				}
				return
			}
			if accepted || parked || got.State != job.StateFetching {
				t.Fatalf("identity reject bypassed by override: accepted=%t parked=%t job=%+v", accepted, parked, got)
			}
		})
	}
}
func TestValidateCandidateHoldsEmbeddedAndEncryptedPDFsForReview(t *testing.T) {
	// Embedded/active/encrypted PDFs must park needs_review with an unsafe_pdf
	// action holding the quarantine file — not return to fetching with a
	// manual_download "please supply a different file" ask. SAGE/T&F publisher
	// PDFs legitimately bundle supplementary files while returning Valid=false
	// (plus HasEmbeddedFiles=true), so the encrypted/active branch must precede
	// the generic invalid check.
	//
	// Sanitize is nil here, which is the seam's disabled contract: without it
	// every embedded-file PDF still parks. The embedded-only cases reach a
	// different outcome in production, pinned by
	// TestValidateCandidateAdoptsSanitizedEmbeddedPDF.
	cases := []struct {
		name   string
		report pdf.ValidationReport
	}{
		{
			name: "embedded_files_with_invalid_structure",
			report: pdf.ValidationReport{
				Payload:    pdf.PayloadReport{OK: true},
				Structural: pdf.StructuralReport{Valid: false, HasEmbeddedFiles: true, Reason: "PDF contains embedded files"},
				Text:       pdf.TextReport{Chars: 2000},
				Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
			},
		},
		{
			name: "embedded_files_with_valid_structure",
			report: pdf.ValidationReport{
				Payload:    pdf.PayloadReport{OK: true},
				Structural: pdf.StructuralReport{Valid: true, HasEmbeddedFiles: true},
				Text:       pdf.TextReport{Chars: 2000},
				Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
			},
		},
		{
			name: "javascript_with_invalid_structure",
			report: pdf.ValidationReport{
				Payload:    pdf.PayloadReport{OK: true},
				Structural: pdf.StructuralReport{Valid: false, HasJavaScript: true, Reason: "PDF contains JavaScript"},
				Text:       pdf.TextReport{Chars: 2000},
				Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
			},
		},
		{
			name: "encrypted_with_invalid_structure",
			report: pdf.ValidationReport{
				Payload:    pdf.PayloadReport{OK: true},
				Structural: pdf.StructuralReport{Valid: false, Encrypted: true, Reason: "encrypted PDF"},
				Text:       pdf.TextReport{Chars: 2000},
				Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
				return tc.report, nil
			}
			id, err := jobs.CreateRequest(context.Background(), "wr_hold_"+tc.name, work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
				AccessMode: config.ModeConservative, DesiredVersion: "any",
			}, nil, job.PrincipalUnknown)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.InsertCandidates(context.Background(), id, []job.Candidate{{
				JobID: id, Source: "fixture", URLRedacted: "https://example.test/" + tc.name + ".pdf", URLKey: tc.name,
				Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
			}}); err != nil {
				t.Fatal(err)
			}
			candidate, _ := jobs.NextPendingCandidate(context.Background(), id)
			for _, edge := range [][2]string{
				{job.StateQueued, job.StateResolving},
				{job.StateResolving, job.StateFetching},
				{job.StateFetching, job.StateValidating},
			} {
				if err := jobs.Transition(context.Background(), id, edge[0], edge[1], nil); err != nil {
					t.Fatal(err)
				}
			}
			row, _ := jobs.Get(context.Background(), id)
			temp := t.TempDir() + "/candidate.pdf"
			if err := os.WriteFile(temp, pdfBytes(tc.name), 0o600); err != nil {
				t.Fatal(err)
			}
			sha := strings.Repeat("b", 64)
			accepted, parked, err := svc.validateCandidate(context.Background(), row, candidate, fetch.Result{
				TempPath: temp, SHA256: sha, SniffedMIME: "application/pdf",
			})
			if err != nil {
				t.Fatal(err)
			}
			if accepted || !parked {
				t.Fatalf("embedded/active/encrypted must park unsafe_pdf: accepted=%t parked=%t", accepted, parked)
			}
			got, _ := jobs.Get(context.Background(), id)
			if got.State != job.StateNeedsReview {
				t.Fatalf("state = %s, want needs_review", got.State)
			}
			actions, err := jobs.ListHumanActions(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			var unsafe *job.HumanAction
			for i := range actions {
				if actions[i].JobID == id && actions[i].Kind == "unsafe_pdf" {
					unsafe = &actions[i]
					break
				}
			}
			if unsafe == nil || unsafe.Status != "open" {
				t.Fatalf("unsafe_pdf action = %+v, want open", unsafe)
			}
			if unsafe.CandidateID != candidate.ID || unsafe.QuarantineSHA256 != sha || unsafe.QuarantinePath != temp {
				t.Fatalf("unsafe_pdf binding = %+v, want candidate %d sha %s path %s", unsafe, candidate.ID, sha, temp)
			}
			if _, err := os.Stat(temp); err != nil {
				t.Fatalf("quarantined file missing at %s: %v", temp, err)
			}
			// Must not also have opened a manual_download replacement ask.
			for i := range actions {
				if actions[i].JobID == id && actions[i].Kind == "manual_download" && actions[i].Status == "open" {
					t.Fatalf("unexpected manual_download action alongside unsafe_pdf: %+v", &actions[i])
				}
			}
		})
	}
}

// A publisher PDF whose ONLY marker is an embedded file is stripped and adopted
// instead of parked. Measured live 2026-08-27: three papers sat in needs_review
// for up to twelve days, two of them embedded-file-only, correct titles, no
// JavaScript and not encrypted, with no resolution path at all — `--accept` is
// refused for unsafe_pdf and `--reject` only asks for a file papio already had.
//
// The rewrite must be re-validated end to end, so the second Validate call is
// what supplies the adopted report: reusing the first would file a document
// papio never checked.
func TestValidateCandidateAdoptsSanitizedEmbeddedPDF(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	embedded := pdf.ValidationReport{
		Payload:    pdf.PayloadReport{OK: true},
		Structural: pdf.StructuralReport{Valid: true, Pages: 18, HasEmbeddedFiles: true},
		Text:       pdf.TextReport{Chars: 2000},
		Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
	}
	clean := pdf.ValidationReport{
		Payload:    pdf.PayloadReport{OK: true},
		Structural: pdf.StructuralReport{Valid: true, Pages: 18},
		Text:       pdf.TextReport{Chars: 2000},
		Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
	}
	var validated []string
	svc.Validate = func(_ context.Context, path, _ string, _ work.Work) (pdf.ValidationReport, error) {
		validated = append(validated, path)
		if strings.HasSuffix(path, ".sanitized") {
			return clean, nil
		}
		return embedded, nil
	}
	sanitizedBytes := pdfBytes("sanitized-copy")
	svc.Sanitize = func(_ context.Context, _, dest string) (pdf.StructuralReport, error) {
		if err := os.WriteFile(dest, sanitizedBytes, 0o600); err != nil {
			return pdf.StructuralReport{}, err
		}
		return pdf.StructuralReport{Valid: true, Pages: 18}, nil
	}

	id, err := jobs.CreateRequest(ctx, "wr_sanitize", work.Work{DOI: "10.1177/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.InsertCandidates(ctx, id, []job.Candidate{{
		JobID: id, Source: "fixture", URLRedacted: "https://example.test/embedded.pdf", URLKey: "sanitize",
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
	}}); err != nil {
		t.Fatal(err)
	}
	candidate, _ := jobs.NextPendingCandidate(ctx, id)
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving},
		{job.StateResolving, job.StateFetching},
		{job.StateFetching, job.StateValidating},
	} {
		if err := jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	row, _ := jobs.Get(ctx, id)
	temp := t.TempDir() + "/candidate.pdf"
	if err := os.WriteFile(temp, pdfBytes("embedded"), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceSHA := strings.Repeat("c", 64)
	accepted, parked, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: temp, SHA256: sourceSHA, SniffedMIME: "application/pdf",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !accepted || parked {
		t.Fatalf("sanitized embedded PDF: accepted=%t parked=%t, want accepted", accepted, parked)
	}
	if len(validated) != 2 || !strings.HasSuffix(validated[1], ".sanitized") {
		t.Fatalf("validated paths = %v, want the rewrite re-validated", validated)
	}
	got, _ := jobs.Get(ctx, id)
	if got.State != job.StateReady {
		t.Fatalf("state = %s, want ready", got.State)
	}
	// The artifact must be the sanitized bytes, under their own digest.
	adoptedSHA := sha256.Sum256(sanitizedBytes)
	adopted := hex.EncodeToString(adoptedSHA[:])
	if _, err := jobs.GetArtifact(ctx, adopted); err != nil {
		t.Fatalf("artifact for the sanitized digest: %v", err)
	}
	if art, err := jobs.GetArtifact(ctx, sourceSHA); err == nil && art != nil {
		t.Fatal("the publisher's unsanitized bytes must never be promoted")
	}
	// Both digests are recorded: neither alone describes the artifact honestly.
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event["kind"] != "job.pdf_sanitized" {
			continue
		}
		found = true
		detail, _ := event["detail"].(map[string]any)
		if detail["source_sha256"] != sourceSHA || detail["adopted_sha256"] != adopted {
			t.Fatalf("job.pdf_sanitized detail = %+v, want both digests", detail)
		}
	}
	if !found {
		t.Fatal("want a job.pdf_sanitized event recording the rewrite")
	}
	if _, err := os.Stat(temp); err == nil {
		t.Fatal("the superseded original must not stay in quarantine")
	}
	actions, err := jobs.ListHumanActions(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range actions {
		if actions[i].JobID == id {
			t.Fatalf("a sanitized paper must ask nothing of the operator: %+v", &actions[i])
		}
	}
}

// Sanitizing is offered for exactly one marker. An encrypted PDF and one
// carrying JavaScript are different rewrites with different risks, so the seam
// must never be reached for them; and a rewrite that does not come back clean
// must leave the review in place rather than adopt a file papio failed to fix.
func TestValidateCandidateSanitizesOnlyWhatItCanMakeSafe(t *testing.T) {
	for _, tc := range []struct {
		name       string
		structural pdf.StructuralReport
		rewritten  pdf.StructuralReport
		wantCalled bool
	}{
		{
			name:       "encrypted is never rewritten",
			structural: pdf.StructuralReport{Valid: true, Pages: 3, Encrypted: true, HasEmbeddedFiles: true},
		},
		{
			name:       "javascript is never rewritten",
			structural: pdf.StructuralReport{Valid: true, Pages: 3, HasJavaScript: true, HasEmbeddedFiles: true},
		},
		{
			name:       "a rewrite that keeps the attachment is refused",
			structural: pdf.StructuralReport{Valid: true, Pages: 3, HasEmbeddedFiles: true},
			rewritten:  pdf.StructuralReport{Valid: true, Pages: 3, HasEmbeddedFiles: true},
			wantCalled: true,
		},
		{
			name:       "an invalid rewrite is refused",
			structural: pdf.StructuralReport{Valid: true, Pages: 3, HasEmbeddedFiles: true},
			rewritten:  pdf.StructuralReport{Valid: false, Reason: "pdfcpu validation"},
			wantCalled: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			ctx := context.Background()
			// A clean answer for the rewrite path, so the refusal below has to
			// come from the cheap structural gate rather than from this
			// re-validation covering for it.
			svc.Validate = func(_ context.Context, path, _ string, _ work.Work) (pdf.ValidationReport, error) {
				structural := tc.structural
				if strings.HasSuffix(path, ".sanitized") {
					structural = pdf.StructuralReport{Valid: true, Pages: 3}
				}
				return pdf.ValidationReport{
					Payload:    pdf.PayloadReport{OK: true},
					Structural: structural,
					Text:       pdf.TextReport{Chars: 2000},
					Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
				}, nil
			}
			called := false
			svc.Sanitize = func(_ context.Context, _, dest string) (pdf.StructuralReport, error) {
				called = true
				if err := os.WriteFile(dest, pdfBytes("rewrite"), 0o600); err != nil {
					return pdf.StructuralReport{}, err
				}
				return tc.rewritten, nil
			}
			id, err := jobs.CreateRequest(ctx, "wr_refuse_"+tc.name, work.Work{DOI: "10.1177/refuse"}, "", "", job.Policy{
				AccessMode: config.ModeConservative, DesiredVersion: "any",
			}, nil, job.PrincipalUnknown)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.InsertCandidates(ctx, id, []job.Candidate{{
				JobID: id, Source: "fixture", URLRedacted: "https://example.test/refuse.pdf", URLKey: tc.name,
				Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
			}}); err != nil {
				t.Fatal(err)
			}
			candidate, _ := jobs.NextPendingCandidate(ctx, id)
			for _, edge := range [][2]string{
				{job.StateQueued, job.StateResolving},
				{job.StateResolving, job.StateFetching},
				{job.StateFetching, job.StateValidating},
			} {
				if err := jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
					t.Fatal(err)
				}
			}
			row, _ := jobs.Get(ctx, id)
			temp := t.TempDir() + "/candidate.pdf"
			if err := os.WriteFile(temp, pdfBytes(tc.name), 0o600); err != nil {
				t.Fatal(err)
			}
			accepted, parked, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
				TempPath: temp, SHA256: strings.Repeat("d", 64), SniffedMIME: "application/pdf",
			})
			if err != nil {
				t.Fatal(err)
			}
			if accepted || !parked {
				t.Fatalf("accepted=%t parked=%t, want the unsafe_pdf review to stand", accepted, parked)
			}
			if called != tc.wantCalled {
				t.Fatalf("sanitize called = %t, want %t", called, tc.wantCalled)
			}
			// The review must still bind the file the operator can inspect.
			if _, err := os.Stat(temp); err != nil {
				t.Fatalf("quarantined original missing: %v", err)
			}
			if _, err := os.Stat(temp + ".sanitized"); err == nil {
				t.Fatal("a refused rewrite must leave no sanitized file behind")
			}
			got, _ := jobs.Get(ctx, id)
			if got.State != job.StateNeedsReview {
				t.Fatalf("state = %s, want needs_review", got.State)
			}
		})
	}
}

func TestValidateCandidateTrulyInvalidPayloadStillFetchesAgain(t *testing.T) {
	// A genuinely invalid payload with no embedded/JS/encrypted signal must still
	// return to fetching (and remove the temp file) rather than parking.
	svc, jobs := newTestService(t)
	svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: false, Reason: "too small"},
			Structural: pdf.StructuralReport{Valid: false},
			Identity:   pdf.IdentityDecision{Result: pdf.IdentityPass},
		}, nil
	}
	id, err := jobs.CreateRequest(context.Background(), "wr_invalid_payload", work.Work{DOI: "10.1002/example"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.InsertCandidates(context.Background(), id, []job.Candidate{{
		JobID: id, Source: "fixture", URLRedacted: "https://example.test/invalid_payload.pdf", URLKey: "invalid_payload",
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown",
	}}); err != nil {
		t.Fatal(err)
	}
	candidate, _ := jobs.NextPendingCandidate(context.Background(), id)
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving},
		{job.StateResolving, job.StateFetching},
		{job.StateFetching, job.StateValidating},
	} {
		if err := jobs.Transition(context.Background(), id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	row, _ := jobs.Get(context.Background(), id)
	temp := t.TempDir() + "/candidate.pdf"
	if err := os.WriteFile(temp, pdfBytes("invalid payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	accepted, parked, err := svc.validateCandidate(context.Background(), row, candidate, fetch.Result{
		TempPath: temp, SHA256: strings.Repeat("c", 64), SniffedMIME: "application/pdf",
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted || parked {
		t.Fatalf("invalid payload must not accept or park: accepted=%t parked=%t", accepted, parked)
	}
	got, _ := jobs.Get(context.Background(), id)
	if got.State != job.StateFetching {
		t.Fatalf("state = %s, want fetching", got.State)
	}
	if _, err := os.Stat(temp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file should have been removed at %s: stat err=%v", temp, err)
	}
	actions, err := jobs.ListHumanActions(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range actions {
		if a.JobID == id && a.Status == "open" {
			t.Fatalf("invalid payload should not open a human action, got %+v", &a)
		}
	}
}

func readyPipeline(svc *Service) {
	svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/auto-import.pdf",
		Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen, ReuseLicense: "cc-by-4.0",
		ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 1,
	}}}, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch = fakeDownload(&fetches)
	svc.Validate = passValidation()
}

func TestWatchSubmissionForcesAutoImportThroughReady(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = false
	importer := &fakeAutoImporter{status: "applied", parentKey: "PARENT01", attachmentKey: "ATTACH01"}
	svc.AutoImporter = importer
	readyPipeline(svc)

	watches := watch.NewStore(jobs.S)
	created, err := watches.Create(ctx, watch.CreateInput{
		Query: "auto import", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := &watch.Runner{
		Store: watches,
		Discovery: watchDiscoveryForApp{works: []discovery.DiscoveredWork{{
			Work:       work.Work{DOI: "10.1002/example", Title: "Watch paper", Authors: []string{"Ada"}, Year: 2026},
			OpenAlexID: "https://openalex.org/W2741809807",
		}}},
		Lookup:    watchLookupForApp{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: svc,
		DataDir:   svc.Config.DataDir,
	}
	result, err := runner.Run(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Queued != 1 || result.Failed != 0 {
		t.Fatalf("watch run = %+v", result)
	}
	row, err := jobs.ClaimNext(ctx, "watch-test", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("claim watch job = %+v, %v", row, err)
	}
	submitted, err := jobs.Get(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !submitted.Policy.AutoImport || submitted.Policy.Collection != "Reading" {
		t.Fatalf("watch job policy = %+v", submitted.Policy)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	if importer.calls != 1 {
		t.Fatalf("PlanAndApply calls = %d, want 1", importer.calls)
	}
}

func autoImportEvent(t *testing.T, jobs *job.Store, id string) map[string]any {
	t.Helper()
	events, err := jobs.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event["kind"] == "zotio.auto_import" {
			detail, ok := event["detail"].(map[string]any)
			if !ok {
				t.Fatalf("auto-import event detail = %#v", event["detail"])
			}
			return detail
		}
	}
	t.Fatalf("no zotio.auto_import event in %#v", events)
	return nil
}

func TestProcessReadyAutoImportsOnce(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	importer := &fakeAutoImporter{status: "applied", parentKey: "PARENT01", attachmentKey: "ATTACH01"}
	svc.AutoImporter = importer
	notifier := &fakeNotificationSink{}
	svc.Notifier = notifier
	readyPipeline(svc)

	id, err := svc.Submit(context.Background(), doiRequest("wr_auto_import_01"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	ready, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady {
		t.Fatalf("job state = %s, want ready", ready.State)
	}
	detail := autoImportEvent(t, jobs, id)
	if detail["status"] != "applied" || detail["parent_key"] != "PARENT01" || detail["attachment_key"] != "ATTACH01" {
		t.Fatalf("auto-import detail = %#v", detail)
	}
	if err := svc.Process(context.Background(), ready); err != nil {
		t.Fatal(err)
	}
	if importer.calls != 1 {
		t.Fatalf("auto-import calls = %d, want 1", importer.calls)
	}
	if notifier.imported != 0 {
		t.Fatalf("per-paper import notifications = %d, want none", notifier.imported)
	}
}

func TestProcessReadyAutoImportPausedPreservesOldPolicyAndResumes(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	importer := &fakeAutoImporter{status: "applied", parentKey: "PARENT01", attachmentKey: "ATTACH01"}
	svc.AutoImporter = importer
	readyPipeline(svc)
	id, err := svc.Submit(ctx, doiRequest("wr_auto_import_paused"))
	if err != nil {
		t.Fatal(err)
	}
	// The new-job default cannot revoke an old job's import policy. The
	// runtime pause must stop it even with the Zotero integration wired.
	svc.Config.Zotio.AutoImport = false
	svc.Config.Zotio.AutoImportPaused = true
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	ready, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady || ready.ArtifactSHA256 == "" || !ready.Policy.AutoImport {
		t.Fatalf("paused acquisition = %+v, want ready artifact and original import policy", ready)
	}
	if importer.calls != 0 {
		t.Fatalf("paused import calls = %d, want 0", importer.calls)
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event["kind"] == "zotio.auto_import" {
			t.Fatalf("pause recorded an import outcome: %#v", event)
		}
	}
	if !importNeedsRetry(events) {
		t.Fatal("paused acquisition lost import retry eligibility")
	}

	svc.Config.Zotio.AutoImportPaused = false
	for range 2 {
		if err := svc.ImportRetrier().RunDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if importer.calls != 1 {
		t.Fatalf("resumed import calls = %d, want exactly 1", importer.calls)
	}
	if detail := autoImportEvent(t, jobs, id); detail["status"] != "applied" {
		t.Fatalf("resumed import = %#v", detail)
	}
	after, err := jobs.Get(ctx, id)
	if err != nil || !after.Policy.AutoImport || after.ArtifactSHA256 != ready.ArtifactSHA256 {
		t.Fatalf("resumed job = %+v, %v; want original policy and artifact", after, err)
	}
}

func TestAutoImportCancellationDoesNotRecordFailure(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	importer := &fakeAutoImporter{err: context.Canceled}
	svc.AutoImporter = importer
	id, err := svc.Submit(context.Background(), doiRequest("wr_auto_import_cancelled"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.autoImportReady(ctx, row)
	events, err := jobs.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event["kind"] == "zotio.auto_import" {
			t.Fatalf("cancelled auto-import recorded a durable outcome: %#v", event)
		}
	}
	if !importNeedsRetry(events) {
		t.Fatal("cancelled auto-import must remain eligible for a later retry")
	}
}

func TestProcessReadyAutoImportFailureLeavesJobReady(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	importer := &fakeAutoImporter{err: zotio.WithErrorInfo(errors.New("zotio stderr: unknown item field at https://zotero.example.test/users/42 /Users/reader/private.db"))}
	svc.AutoImporter = importer
	readyPipeline(svc)

	id, err := svc.Submit(context.Background(), doiRequest("wr_auto_import_fail"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatalf("auto-import failure should be non-fatal: %v", err)
	}
	ready, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady {
		t.Fatalf("job state = %s, want ready", ready.State)
	}
	detail := autoImportEvent(t, jobs, id)
	if detail["status"] != "error" || detail["error_type"] == "" || detail["error_class"] != zotio.ErrorClassZoteroFieldValidation || detail["error_hint"] != "unknown item field" {
		t.Fatalf("auto-import failure detail = %#v", detail)
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "zotero.example.test") || strings.Contains(string(encoded), "/Users/reader") {
		t.Fatalf("auto-import event leaked private detail: %s", encoded)
	}
	if importer.calls != 1 {
		t.Fatalf("auto-import calls = %d, want 1", importer.calls)
	}
}

func TestProcessReadyAutoImportWithoutServiceRecordsSkip(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	readyPipeline(svc)

	id, err := svc.Submit(context.Background(), doiRequest("wr_auto_import_skip"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	detail := autoImportEvent(t, jobs, id)
	if detail["status"] != "skipped" || detail["reason"] != "zotio_not_configured" {
		t.Fatalf("auto-import skip detail = %#v", detail)
	}
}

func TestSubmitWithAutoImportOverrideBeatsConfigDefault(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	disabled := false
	// Two DISTINCT works. Each half asserts a property of NEW-job creation, and
	// re-submitting one work would dedup into the first job and read back its
	// policy rather than the one under test.
	id, err := svc.SubmitWithAutoImport(context.Background(), doiRequestFor("wr_auto_import_off"), &disabled)
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Policy.AutoImport {
		t.Fatal("explicit --auto-import=false did not override config")
	}
	id, err = svc.SubmitWithAutoImport(context.Background(), doiRequestFor("wr_auto_import_cfg"), nil)
	if err != nil {
		t.Fatal(err)
	}
	row, err = jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !row.Policy.AutoImport {
		t.Fatal("config zotio.auto_import did not become new-job default")
	}
}

func TestSubmitCarriesCollectionIntoJobPolicy(t *testing.T) {
	svc, jobs := newTestService(t)
	request := doiRequest("wr_collection_policy")
	request.Collection = "  Reading list  "
	id, err := svc.Submit(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Policy.Collection != "Reading list" {
		t.Fatalf("policy collection = %q", row.Policy.Collection)
	}
}

func TestSubmitResolverProfileAndUnknownValidation(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Config.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	svc.Config.Browser.Resolvers = map[string]config.Institution{
		"example":   {OpenURLBase: "https://example.primo.exlibrisgroup.com/nde/openurl?vid=61EXL_INST:61EXL_NDE"},
		"institute": {OpenURLBase: "https://onesearch.library.example-institute.edu/discovery/openurl?vid=61INS_INST:INS"},
	}
	request := doiRequest("wr_resolver_profile")
	request.Resolver = "institute"
	id, err := svc.Submit(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Policy.Resolver != "institute" {
		t.Fatalf("resolver policy = %q", row.Policy.Resolver)
	}
	svc.Config.Browser.DefaultResolver = "institute"
	request.RequestID = "wr_default_resolver"
	request.Resolver = ""
	defaultID, err := svc.Submit(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	defaultRow, err := jobs.Get(context.Background(), defaultID)
	if err != nil {
		t.Fatal(err)
	}
	if defaultRow.Policy.Resolver != "institute" {
		t.Fatalf("default resolver policy = %q, want institute", defaultRow.Policy.Resolver)
	}
	request.RequestID = "wr_unknown_resolver"
	request.Resolver = "missing"
	_, err = svc.Submit(context.Background(), request)
	if err == nil {
		t.Fatal("unknown resolver accepted")
	}
	for _, profile := range []string{"default", "example", "institute"} {
		if !strings.Contains(err.Error(), profile) {
			t.Fatalf("unknown resolver error %q does not list %q", err, profile)
		}
	}
}

type fakeNotificationSink struct {
	human, imported int
	reminders       []string
	intents         []notify.Intent
	routeErr        error
}

func (f *fakeNotificationSink) Route(_ context.Context, intent notify.Intent) error {
	if f.routeErr != nil {
		err := f.routeErr
		f.routeErr = nil
		return err
	}
	f.intents = append(f.intents, intent)
	switch intent.Category {
	case notify.CategoryDecisionOpened:
		f.human++
	case notify.CategoryDecisionPending:
		f.reminders = append(f.reminders, intent.Message)
	}
	return nil
}

func TestParkNotifiesAfterSuccessfulTransition(t *testing.T) {
	svc, jobs := newTestService(t)
	notifier := &fakeNotificationSink{}
	svc.Notifier = notifier
	ctx := context.Background()
	id, err := svc.Submit(ctx, doiRequest("wr_park_notification"))
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, map[string]any{"reason": "test"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.park(ctx, id, job.StateResolving, job.StateAwaitingHuman, map[string]any{"reason": "test"}); err != nil {
		t.Fatal(err)
	}
	if notifier.human != 1 {
		t.Fatalf("human notifications = %d, want 1", notifier.human)
	}
}

func TestImportNeedsRetry(t *testing.T) {
	ev := func(status string) map[string]any {
		return map[string]any{"kind": "zotio.auto_import", "detail": map[string]any{
			"status": status, "parent_key": "PARENT01", "attachment_key": "ATTACH01",
		}}
	}
	errN := func(n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = ev("error")
		}
		return out
	}
	cases := []struct {
		name   string
		events []map[string]any
		want   bool
	}{
		{"missing event", nil, true},
		{"applied", []map[string]any{ev("applied")}, false},
		{"no_op", []map[string]any{ev("no_op")}, false},
		{"duplicate", []map[string]any{ev("duplicate")}, false},
		{"skipped retries", []map[string]any{ev("skipped")}, true},
		{"error then applied wins", []map[string]any{ev("error"), ev("applied")}, false},
		{"under cap", errN(maxImportAttempts - 1), true},
		{"at cap gives up", errN(maxImportAttempts), false},
	}
	for _, c := range cases {
		if got := importNeedsRetry(c.events); got != c.want {
			t.Errorf("%s: importNeedsRetry = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRetryPendingImportsIsNoOpWithoutImporter(t *testing.T) {
	svc, _ := newTestService(t)
	svc.AutoImporter = nil
	if err := svc.retryPendingImports(context.Background()); err != nil {
		t.Fatalf("retry with no importer: %v", err)
	}
}

func TestRetryPendingImportsRedrivesFailedImportUntilCap(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	importer := &fakeAutoImporter{err: zotio.WithErrorInfo(errors.New("zotio stderr: transient outage"))}
	svc.AutoImporter = importer
	readyPipeline(svc)

	id, err := svc.Submit(ctx, doiRequest("wr_retry_cap"))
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
	if importer.calls != 1 {
		t.Fatalf("inline import calls = %d, want 1", importer.calls)
	}

	// Ready is terminal, so only the retry pass re-drives the failing import.
	// It must re-drive up to the attempt cap, then give up.
	pastImportBackoff(svc)
	for range 10 {
		if err := svc.retryPendingImports(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if importer.calls != maxImportAttempts {
		t.Fatalf("PlanAndApply calls = %d, want cap %d", importer.calls, maxImportAttempts)
	}
	ready, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady {
		t.Fatalf("job state after retries = %s, want ready (PDF stays a validated artifact)", ready.State)
	}
}

func TestRetryPendingImportsStopsAfterSuccess(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	importer := &fakeAutoImporter{err: zotio.WithErrorInfo(errors.New("zotio stderr: transient outage"))}
	svc.AutoImporter = importer
	readyPipeline(svc)

	id, err := svc.Submit(ctx, doiRequest("wr_retry_ok"))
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

	// Zotio recovers: the next retry imports, and no further retry re-drives it.
	pastImportBackoff(svc)
	importer.err = nil
	importer.status = "applied"
	importer.parentKey = "PARENT01"
	importer.attachmentKey = "ATTACH01"
	if err := svc.retryPendingImports(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.retryPendingImports(ctx); err != nil {
		t.Fatal(err)
	}
	if importer.calls != 2 {
		t.Fatalf("PlanAndApply calls = %d, want 2 (one inline failure + one successful retry)", importer.calls)
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if importNeedsRetry(events) {
		t.Fatal("a successfully imported job must not need another retry")
	}
}

func TestResolverRetryBudgetEscalatesAfterCap(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t) // conservative mode: exhaustion escalates to unavailable
	svc.RetryDelay = time.Millisecond
	svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/p.pdf", Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}, Policy: config.Source{Enabled: true}}}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, &fetch.Error{Class: fetch.ClassRetryable, HTTPStatus: 503, RetryAfter: time.Millisecond, Msg: "service unavailable"}
	}
	svc.Validate = passValidation()

	id, err := svc.Submit(ctx, doiRequest("wr_retry_budget"))
	if err != nil {
		t.Fatal(err)
	}
	// Drive the job repeatedly through its temporary-failure retry cycle. It
	// must retry exactly maxRetryAttempts times, then escalate instead of
	// cycling retry_wait forever.
	retryWaits := 0
	for range maxRetryAttempts + 4 {
		row, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if row.State != job.StateQueued && row.State != job.StateRetryWait {
			break
		}
		if err := svc.Process(ctx, row); err != nil {
			t.Fatal(err)
		}
		if after, _ := jobs.Get(ctx, id); after.State == job.StateRetryWait {
			retryWaits++
		}
	}
	if retryWaits != maxRetryAttempts {
		t.Fatalf("retry_wait cycles = %d, want cap %d", retryWaits, maxRetryAttempts)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateUnavailable {
		t.Fatalf("state after exhausting retry budget = %s, want unavailable (escalated, not retry_wait forever)", row.State)
	}
}

// A pass that only met closed source gates made no request, so it must not
// spend the bounded retry budget. Before this, a day-long OpenAlex quota gate
// alongside ordinary thirty-second gates burned all eight attempts within
// minutes and settled real jobs "temporary source failures did not clear" —
// naming a source that had never been called. Observed live on 8 jobs of a
// 309-job cohort.
func TestSourceGateParksDoNotSpendTheRetryBudget(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Budgets = budget.New(jobs.S)
	gate := time.Now().UTC().Add(18 * time.Hour)
	if err := svc.Budgets.Defer(ctx, "fixture", config.Source{Enabled: true}, gate); err != nil {
		t.Fatal(err)
	}
	adapter := &fakeResolver{name: "fixture"}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, errors.New("fetch must not run: the only source is gated")
	}
	svc.Validate = passValidation()
	id, err := svc.Submit(ctx, doiRequest("wr_gate_budget"))
	if err != nil {
		t.Fatal(err)
	}
	for range maxRetryAttempts + 4 {
		row, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if row.State != job.StateQueued && row.State != job.StateRetryWait {
			t.Fatalf("job left the retry cycle in %s; a closed gate is not a verdict", row.State)
		}
		if err := svc.Process(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateRetryWait {
		t.Fatalf("state after %d gate parks = %s, want retry_wait", maxRetryAttempts+4, row.State)
	}
	if adapter.calls != 0 {
		t.Fatalf("gated adapter was called %d times, want 0", adapter.calls)
	}
	parked, err := time.Parse(time.RFC3339Nano, row.RetryAt)
	if err != nil {
		t.Fatalf("retry_at %q: %v", row.RetryAt, err)
	}
	if parked.Sub(gate).Abs() > time.Minute {
		t.Fatalf("retry_at = %s, want the source gate %s", parked, gate)
	}
}

// The budget may legitimately run out on real temporary failures while a source
// gate is still closed. The gated source has never had its one call, so it gets
// exactly ONE post-exhaustion wait — and no more. An unlimited wait is not a
// safe generalisation: a temporary failure defers its own source, so a job
// failing for real keeps refreshing the gate that excuses it. Seen live at 41
// temporary transitions against a bound of 8, re-parking every thirty seconds
// forever, on a job that should have settled 33 cycles earlier.
func TestPendingGateOutranksAnExhaustedRetryBudget(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Budgets = budget.New(jobs.S)
	gate := time.Now().UTC().Add(18 * time.Hour)
	if err := svc.Budgets.Defer(ctx, "gated", config.Source{Enabled: true}, gate); err != nil {
		t.Fatal(err)
	}
	svc.RetryDelay = time.Millisecond
	flaky := &fakeResolver{name: "fixture", err: &resolver.TemporaryError{Err: errors.New("upstream blip")}}
	svc.Resolvers = []ResolverEntry{
		{Adapter: flaky, Policy: config.Source{Enabled: true}},
		{Adapter: &fakeResolver{name: "gated"}, Policy: config.Source{Enabled: true}},
	}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, errors.New("no candidate should reach fetch")
	}
	svc.Validate = passValidation()
	svc.Config.Sources["gated"] = config.Source{Enabled: true}
	id, err := svc.Submit(ctx, doiRequest("wr_gate_outranks"))
	if err != nil {
		t.Fatal(err)
	}
	// Drive to exhaustion; the one allowed post-exhaustion wait parks at the gate.
	var parkedAt string
	for range maxRetryAttempts + 4 {
		row, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if row.State != job.StateQueued && row.State != job.StateRetryWait {
			break
		}
		if err := svc.Process(ctx, row); err != nil {
			t.Fatal(err)
		}
		if after, _ := jobs.Get(ctx, id); after != nil && after.State == job.StateRetryWait {
			parkedAt = after.RetryAt
		}
	}
	parked, err := time.Parse(time.RFC3339Nano, parkedAt)
	if err != nil {
		t.Fatalf("retry_at %q: %v", parkedAt, err)
	}
	if parked.Sub(gate).Abs() > time.Minute {
		t.Fatalf("retry_at = %s, want the pending gate %s once the temporary budget is spent", parked, gate)
	}
	// A second post-exhaustion wait would mean the gate is being refreshed by
	// the failures rather than waited out, so the job must settle instead.
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !job.Terminal(row.State) {
		t.Fatalf("state = %s; a gate the job's own failures keep refreshing must not defer the verdict forever", row.State)
	}
}

func hookEvent(t *testing.T, jobs *job.Store, id string) map[string]any {
	t.Helper()
	events, err := jobs.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event["kind"] == "hook.on_ready" {
			detail, ok := event["detail"].(map[string]any)
			if !ok {
				t.Fatalf("hook event detail = %#v", event["detail"])
			}
			return detail
		}
	}
	return nil
}

func waitForHookEvent(t *testing.T, jobs *job.Store, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if detail := hookEvent(t, jobs, id); detail != nil {
			return detail
		}
		if time.Now().After(deadline) {
			t.Fatal("no hook.on_ready event recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func createFilingStateJob(t *testing.T, jobs *job.Store, requestID, state string) string {
	t.Helper()
	ctx := context.Background()
	id, err := jobs.CreateRequest(ctx, requestID, work.Work{
		Title: "Filing " + requestID,
		DOI:   "10.1000/" + requestID,
	}, "", "", job.Policy{
		AccessMode:     config.ModeConservative,
		DesiredVersion: "any",
		FetchMaxBytes:  1 << 20,
	}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	if state == job.StateQueued {
		return id
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if state == job.StateResolving {
		return id
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil); err != nil {
		t.Fatal(err)
	}
	if state == job.StateImported {
		if err := jobs.Transition(ctx, id, job.StateReady, job.StateImported, nil); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestUnfiledJobs(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	if _, _, err := svc.UnfiledJobs(ctx, UnfiledAll, 10); !errors.Is(err, ErrReadyHookNotConfigured) {
		t.Fatalf("unconfigured unfiled error = %v", err)
	}
	svc.ReadyHook = &hook.Runner{Command: "configured"}
	failedID := createFilingStateJob(t, jobs, "wr_unfiled_failed", job.StateReady)
	missingID := createFilingStateJob(t, jobs, "wr_unfiled_missing", job.StateImported)
	recoveredID := createFilingStateJob(t, jobs, "wr_unfiled_recovered", job.StateReady)
	if err := jobs.RecordEvent(ctx, failedID, "hook.on_ready", map[string]any{
		"status": "failed", "exit_code": 1, "duration_ms": 9, "trigger": "ready",
	}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.RecordEvent(ctx, recoveredID, "hook.on_ready", map[string]any{
		"status": "failed", "exit_code": 1, "duration_ms": 4, "trigger": "ready",
	}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.RecordEvent(ctx, recoveredID, "hook.on_ready", map[string]any{
		"status": "ok", "exit_code": 0, "duration_ms": 5, "trigger": "manual",
	}); err != nil {
		t.Fatal(err)
	}

	rows, truncated, err := svc.UnfiledJobs(ctx, UnfiledAll, 10)
	if err != nil {
		t.Fatal(err)
	}
	if truncated || len(rows) != 2 {
		t.Fatalf("unfiled page = %+v, truncated=%v, want failed and missing only", rows, truncated)
	}
	byID := make(map[string]UnfiledJob, len(rows))
	for _, row := range rows {
		byID[row.JobID] = row
	}
	failed := byID[failedID]
	if failed.Filing != "failed" || failed.LastStatus != "failed" || failed.LastExitCode != 1 ||
		failed.Attempts != 1 || failed.LastAttemptAt == "" || failed.DOI != "10.1000/wr_unfiled_failed" {
		t.Fatalf("failed filing = %+v", failed)
	}
	missing := byID[missingID]
	if missing.Filing != "missing" || missing.LastStatus != "" || missing.Attempts != 0 ||
		missing.LastAttemptAt != "" || missing.State != job.StateImported {
		t.Fatalf("missing filing = %+v", missing)
	}
	if _, listed := byID[recoveredID]; listed {
		t.Fatalf("job with newest successful filing was listed: %+v", byID[recoveredID])
	}

	failedOnly, _, err := svc.UnfiledJobs(ctx, UnfiledFailed, 10)
	if err != nil || len(failedOnly) != 1 || failedOnly[0].JobID != failedID {
		t.Fatalf("failed filter = %+v, %v", failedOnly, err)
	}
	missingOnly, _, err := svc.UnfiledJobs(ctx, UnfiledMissing, 10)
	if err != nil || len(missingOnly) != 1 || missingOnly[0].JobID != missingID {
		t.Fatalf("missing filter = %+v, %v", missingOnly, err)
	}
	if _, _, err := svc.UnfiledJobs(ctx, UnfiledFilter("pending"), 10); err == nil {
		t.Fatal("unknown filter accepted")
	}
	// The attempt time is normalized to whole-second RFC 3339 UTC, not the
	// store's nine-digit text.
	if at, err := time.Parse(time.RFC3339, failed.LastAttemptAt); err != nil || at.Location() != time.UTC || at.Nanosecond() != 0 || strings.Contains(failed.LastAttemptAt, ".") {
		t.Fatalf("last attempt at = %q, %v; want whole-second UTC", failed.LastAttemptAt, err)
	}
	// Live jobs have nothing to file yet and never appear.
	createFilingStateJob(t, jobs, "wr_unfiled_live", job.StateResolving)
	// A page smaller than the unfiled set reports truncation and keeps the
	// newest-first prefix.
	page, truncated, err := svc.UnfiledJobs(ctx, UnfiledAll, 1)
	if err != nil || !truncated || len(page) != 1 || page[0].JobID != rows[0].JobID {
		t.Fatalf("limit-1 page = %+v, truncated=%v, %v; want %s and truncated", page, truncated, err, rows[0].JobID)
	}
	full, truncated, err := svc.UnfiledJobs(ctx, UnfiledAll, 2)
	if err != nil || truncated || len(full) != 2 {
		t.Fatalf("exact-size page = %+v, truncated=%v, %v; want both rows untruncated", full, truncated, err)
	}
}

func TestProcessReadyFiresOnReadyHookOnce(t *testing.T) {
	svc, jobs := newTestService(t)
	readyPipeline(svc)
	var mu sync.Mutex
	var envs [][]string
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, env []string) hook.Result {
			mu.Lock()
			envs = append(envs, env)
			mu.Unlock()
			return hook.Result{Ran: true, ExitCode: 0}
		},
	}

	id, err := svc.Submit(context.Background(), doiRequest("wr_hook_ok_01"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	ready, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady {
		t.Fatalf("job state = %s, want ready", ready.State)
	}
	detail := waitForHookEvent(t, jobs, id)
	if detail["status"] != "ok" {
		t.Fatalf("hook detail = %#v, want status ok", detail)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(envs) != 1 {
		t.Fatalf("hook invocations = %d, want 1", len(envs))
	}
	byKey := map[string]string{}
	for _, kv := range envs[0] {
		key, value, _ := strings.Cut(kv, "=")
		byKey[key] = value
	}
	if byKey["PAPIO_DOI"] != "10.1002/example" || byKey["PAPIO_JOB_ID"] != id ||
		byKey["PAPIO_STATE"] != "ready" || byKey["PAPIO_SHA256"] != ready.ArtifactSHA256 ||
		!strings.HasSuffix(byKey["PAPIO_PDF"], ready.ArtifactSHA256+".pdf") {
		t.Fatalf("hook env = %#v", byKey)
	}
}

func TestProcessReadyHookExposesPMIDOnlyWork(t *testing.T) {
	svc, jobs := newTestService(t)
	readyPipeline(svc)
	envs := make(chan []string, 1)
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, env []string) hook.Result {
			envs <- env
			return hook.Result{Ran: true, ExitCode: 0}
		},
	}

	id, err := svc.Submit(context.Background(), protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		RequestID:     "wr_hook_pmid_01",
		Identifiers:   &protocol.Identifiers{PMID: "12345678"},
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if detail := waitForHookEvent(t, jobs, id); detail["status"] != "ok" {
		t.Fatalf("hook detail = %#v, want status ok", detail)
	}
	byKey := map[string]string{}
	for _, kv := range <-envs {
		key, value, _ := strings.Cut(kv, "=")
		byKey[key] = value
	}
	if byKey["PAPIO_DOI"] != "" || byKey["PAPIO_ARXIV"] != "" || byKey["PAPIO_PMID"] != "12345678" {
		t.Fatalf("hook identifiers = DOI %q, arXiv %q, PMID %q", byKey["PAPIO_DOI"], byKey["PAPIO_ARXIV"], byKey["PAPIO_PMID"])
	}
}

func TestOnReadyHookFailureLeavesJobReady(t *testing.T) {
	svc, jobs := newTestService(t)
	readyPipeline(svc)
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, _ []string) hook.Result {
			return hook.Result{Ran: true, ExitCode: 1, StderrTail: "boom"}
		},
	}

	id, err := svc.Submit(context.Background(), doiRequest("wr_hook_fail_01"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(context.Background(), "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(context.Background(), row); err != nil {
		t.Fatalf("hook failure must be non-fatal: %v", err)
	}
	detail := waitForHookEvent(t, jobs, id)
	if detail["status"] != "failed" || detail["trigger"] != "ready" {
		t.Fatalf("hook failure detail = %#v, want failed automatic filing", detail)
	}
	if _, leaked := detail["stderr_tail"]; leaked {
		t.Fatalf("raw hook stderr persisted to a durable event: %#v", detail)
	}
	ready, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.State != job.StateReady {
		t.Fatalf("job state = %s, want ready despite hook failure", ready.State)
	}
}

func TestRefileJob(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	readyPipeline(svc)
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, _ []string) hook.Result {
			return hook.Result{Ran: true, ExitCode: 1, Duration: 7 * time.Millisecond}
		},
	}
	id, err := svc.Submit(ctx, doiRequest("wr_refile_job"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	first := waitForHookEvent(t, jobs, id)
	if first["status"] != "failed" || first["trigger"] != "ready" {
		t.Fatalf("automatic filing event = %#v", first)
	}

	svc.ReadyHook.Exec = func(_ context.Context, _ string, env []string) hook.Result {
		foundState := false
		for _, pair := range env {
			if pair == "PAPIO_STATE=ready" {
				foundState = true
			}
		}
		if !foundState {
			t.Fatalf("manual hook did not receive the ready environment: %v", env)
		}
		return hook.Result{Ran: true, ExitCode: 0, Duration: 12 * time.Millisecond}
	}
	result, err := svc.RefileJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if result.JobID != id || result.Status != "ok" || result.ExitCode != 0 || result.DurationMS != 12 {
		t.Fatalf("refile result = %+v", result)
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var filings []map[string]any
	for _, event := range events {
		if event["kind"] == "hook.on_ready" {
			filings = append(filings, event["detail"].(map[string]any))
		}
	}
	if len(filings) != 2 || filings[1]["trigger"] != "manual" || filings[1]["status"] != "ok" {
		t.Fatalf("filing events = %#v", filings)
	}
	if _, err := svc.RefileJob(ctx, id); !errors.Is(err, job.ErrConflict) ||
		!strings.Contains(err.Error(), "paper is already filed") ||
		!strings.Contains(err.Error(), "papio jobs unfiled") {
		t.Fatalf("successful filing replay error = %v", err)
	}
	importedID := createFilingStateJob(t, jobs, "wr_refile_imported", job.StateImported)
	readyRow, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET artifact_sha256 = ? WHERE id = ?`, readyRow.ArtifactSHA256, importedID); err != nil {
		t.Fatal(err)
	}
	importedResult, err := svc.RefileJob(ctx, importedID)
	if err != nil || importedResult.Status != "ok" {
		t.Fatalf("imported refile result = %+v, %v", importedResult, err)
	}

	unconfigured, unconfiguredJobs := newTestService(t)
	readyID := createFilingStateJob(t, unconfiguredJobs, "wr_refile_unconfigured", job.StateReady)
	if _, err := unconfigured.RefileJob(ctx, readyID); !errors.Is(err, ErrReadyHookNotConfigured) {
		t.Fatalf("unconfigured refile error = %v", err)
	}
	if _, err := unconfigured.RefileJob(ctx, "job_missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing refile error = %v", err)
	}
	// Only a settled acquisition has a PDF to file: live and terminal-without-
	// artifact states refuse before any hook runs.
	queuedID := createFilingStateJob(t, jobs, "wr_refile_queued", job.StateQueued)
	resolvingID := createFilingStateJob(t, jobs, "wr_refile_resolving", job.StateResolving)
	cancelledID := createFilingStateJob(t, jobs, "wr_refile_cancelled", job.StateQueued)
	if err := jobs.Cancel(ctx, cancelledID, job.TerminalReasonBrowserCancelled); err != nil {
		t.Fatal(err)
	}
	svc.ReadyHook.Exec = func(context.Context, string, []string) hook.Result {
		t.Fatal("refile ran the hook for an unsettled job")
		return hook.Result{}
	}
	for _, refused := range []string{queuedID, resolvingID, cancelledID} {
		_, err := svc.RefileJob(ctx, refused)
		if !errors.Is(err, job.ErrConflict) || !strings.Contains(err.Error(), "refile needs ready or imported") || !strings.Contains(err.Error(), refused) {
			t.Fatalf("refile of %s error = %v, want ErrConflict naming the state", refused, err)
		}
	}
}

// PreviewRefile names the command a refile would run, runs nothing, and
// refuses exactly where RefileJob refuses, so a dry run never promises a refile
// that would be turned away.
func TestPreviewRefileNamesTheHookWithoutRunningIt(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.ReadyHook = &hook.Runner{
		Command: "file-it --library main",
		Exec: func(context.Context, string, []string) hook.Result {
			t.Fatal("a preview ran the hook")
			return hook.Result{}
		},
	}
	readyID := createFilingStateJob(t, jobs, "wr_preview_ready", job.StateReady)
	preview, err := svc.PreviewRefile(ctx, readyID)
	if err != nil || preview != (RefilePreview{JobID: readyID, State: job.StateReady, Command: "file-it --library main"}) {
		t.Fatalf("preview = %+v, %v", preview, err)
	}

	queuedID := createFilingStateJob(t, jobs, "wr_preview_queued", job.StateQueued)
	if _, err := svc.PreviewRefile(ctx, queuedID); !errors.Is(err, job.ErrConflict) {
		t.Fatalf("preview of an unsettled job = %v, want ErrConflict", err)
	}
	if _, err := svc.PreviewRefile(ctx, "job_missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("preview of a missing job = %v, want sql.ErrNoRows", err)
	}
	if err := jobs.RecordEvent(ctx, readyID, "hook.on_ready", map[string]any{"status": "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PreviewRefile(ctx, readyID); !errors.Is(err, job.ErrConflict) || !strings.Contains(err.Error(), "already filed") {
		t.Fatalf("preview of a filed paper = %v, want the already-filed conflict", err)
	}
	unconfigured, unconfiguredJobs := newTestService(t)
	unconfiguredID := createFilingStateJob(t, unconfiguredJobs, "wr_preview_unconfigured", job.StateReady)
	if _, err := unconfigured.PreviewRefile(ctx, unconfiguredID); !errors.Is(err, ErrReadyHookNotConfigured) {
		t.Fatalf("preview without a hook = %v, want ErrReadyHookNotConfigured", err)
	}
}

// A refile whose hook times out, or whose artifact path cannot be derived,
// reports that outcome and records it, so the paper stays on the unfiled list
// with the attempt counted instead of vanishing or looking filed.
func TestRefileJobRecordsTimeoutAndArtifactPathFailures(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(context.Context, string, []string) hook.Result {
			return hook.Result{Ran: true, ExitCode: -1, Duration: 30 * time.Millisecond, Err: context.DeadlineExceeded}
		},
	}
	timedOut := createFilingStateJob(t, jobs, "wr_refile_timeout", job.StateReady)
	const sha = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET artifact_sha256 = ? WHERE id = ?`, sha, timedOut); err != nil {
		t.Fatal(err)
	}
	result, err := svc.RefileJob(ctx, timedOut)
	if err != nil || result.Status != "timeout" || result.ExitCode != -1 || result.DurationMS != 30 {
		t.Fatalf("timed-out refile = %+v, %v", result, err)
	}

	noArtifact := createFilingStateJob(t, jobs, "wr_refile_no_artifact", job.StateReady)
	svc.ReadyHook.Exec = func(context.Context, string, []string) hook.Result {
		t.Fatal("hook ran without an artifact path")
		return hook.Result{}
	}
	result, err = svc.RefileJob(ctx, noArtifact)
	if err != nil || result.Status != "failed" || result.ExitCode != -1 {
		t.Fatalf("artifact-path refile = %+v, %v", result, err)
	}
	if detail := waitForHookEvent(t, jobs, noArtifact); detail["status"] != "failed" || detail["reason"] != "artifact_path" || detail["trigger"] != "manual" {
		t.Fatalf("artifact-path filing event = %#v", detail)
	}

	rows, _, err := svc.UnfiledJobs(ctx, UnfiledFailed, 10)
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]string{}
	for _, row := range rows {
		statuses[row.JobID] = row.LastStatus
	}
	if statuses[timedOut] != "timeout" || statuses[noArtifact] != "failed" || len(rows) != 2 {
		t.Fatalf("unfiled after failed refiles = %+v", rows)
	}
}

func TestOnReadyHookRejectsRefileWhileAutomaticRunIsInFlight(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	readyPipeline(svc)
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var callsMu sync.Mutex
	calls := 0
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, _ []string) hook.Result {
			callsMu.Lock()
			calls++
			callsMu.Unlock()
			startOnce.Do(func() { close(started) })
			<-release
			return hook.Result{Ran: true, ExitCode: 0}
		},
	}
	id, err := svc.Submit(ctx, doiRequest("wr_refile_automatic_inflight"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	<-started
	refileErr := make(chan error, 1)
	go func() {
		_, err := svc.RefileJob(ctx, id)
		refileErr <- err
	}()
	select {
	case err := <-refileErr:
		if !errors.Is(err, job.ErrConflict) {
			t.Fatalf("refile during automatic run error = %v", err)
		}
	case <-time.After(time.Second):
		unblock()
		err := <-refileErr
		_ = svc.DrainHooks(time.Second)
		t.Fatalf("refile waited for the automatic run instead of returning conflict: %v", err)
	}
	unblock()
	if !svc.DrainHooks(time.Second) {
		t.Fatal("automatic hook did not drain")
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	filings := 0
	for _, event := range events {
		if event["kind"] == "hook.on_ready" {
			filings++
		}
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if calls != 1 || filings != 1 {
		t.Fatalf("hook calls = %d, filing events = %d, want one of each", calls, filings)
	}
}

func TestRefileJobRejectsConcurrentRun(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_refile_concurrent", job.StateReady)
	const sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET artifact_sha256 = ? WHERE id = ?`, sha, id); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	var callsMu sync.Mutex
	calls := 0
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, _ []string) hook.Result {
			callsMu.Lock()
			calls++
			callsMu.Unlock()
			startOnce.Do(func() { close(started) })
			<-release
			return hook.Result{Ran: true, ExitCode: 0}
		},
	}
	first := make(chan error, 1)
	go func() {
		_, err := svc.RefileJob(ctx, id)
		first <- err
	}()
	<-started
	second := make(chan error, 1)
	go func() {
		_, err := svc.RefileJob(ctx, id)
		second <- err
	}()
	select {
	case err := <-second:
		if !errors.Is(err, job.ErrConflict) {
			t.Fatalf("second concurrent refile error = %v", err)
		}
	case <-time.After(time.Second):
		unblock()
		err := <-second
		t.Fatalf("second refile waited instead of returning conflict: %v (first refile: %v)", err, <-first)
	}
	unblock()
	if err := <-first; err != nil {
		t.Fatalf("first refile error = %v", err)
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	filings := 0
	for _, event := range events {
		if event["kind"] == "hook.on_ready" {
			filings++
		}
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if calls != 1 || filings != 1 {
		t.Fatalf("hook calls = %d, filing events = %d, want one of each", calls, filings)
	}
}

func TestDrainHooksCancellationRecordsOutcome(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_hook_shutdown", job.StateReady)
	const sha = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET artifact_sha256 = ? WHERE id = ?`, sha, id); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(ctx context.Context, _ string, _ []string) hook.Result {
			close(started)
			<-ctx.Done()
			return hook.Result{Ran: true, ExitCode: -1, Err: ctx.Err()}
		},
	}
	svc.runReadyHook(ctx, row, sha)
	<-started
	if svc.DrainHooks(10 * time.Millisecond) {
		t.Fatal("blocked hook drained before cancellation")
	}
	svc.CancelHooks()
	if !svc.DrainHooks(time.Second) {
		t.Fatal("cancelled hook did not record its outcome and drain")
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	filings := 0
	for _, event := range events {
		if event["kind"] != "hook.on_ready" {
			continue
		}
		filings++
		detail := event["detail"].(map[string]any)
		if detail["status"] != "cancelled" || detail["trigger"] != "ready" {
			t.Fatalf("cancelled filing event = %#v", detail)
		}
	}
	if filings != 1 {
		t.Fatalf("filing events = %d, want 1", filings)
	}
}

func TestDrainHooksCancelsManualRefileAndRecordsOutcome(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_manual_hook_shutdown", job.StateReady)
	const sha = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET artifact_sha256 = ? WHERE id = ?`, sha, id); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(ctx context.Context, _ string, _ []string) hook.Result {
			close(started)
			<-ctx.Done()
			return hook.Result{Ran: true, ExitCode: -1, Err: ctx.Err()}
		},
	}
	type outcome struct {
		result RefileResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := svc.RefileJob(ctx, id)
		done <- outcome{result: result, err: err}
	}()
	<-started
	if svc.DrainHooks(10 * time.Millisecond) {
		t.Fatal("manual hook drained before cancellation")
	}
	svc.CancelHooks()
	if !svc.DrainHooks(time.Second) {
		t.Fatal("cancelled manual hook did not record its outcome and drain")
	}
	got := <-done
	if got.err != nil || got.result.Status != "cancelled" {
		t.Fatalf("cancelled refile result = %+v, %v", got.result, got.err)
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var detail map[string]any
	for _, event := range events {
		if event["kind"] == "hook.on_ready" {
			detail, _ = event["detail"].(map[string]any)
		}
	}
	if detail["status"] != "cancelled" || detail["trigger"] != "manual" {
		t.Fatalf("cancelled manual filing event = %#v", detail)
	}
}

// CancelHooks must stop a hook that was admitted before the shared hook
// context existed. New pre-initializes the context/cancel pair, but a Service
// built as a struct literal initializes it lazily inside readyHookContext, so
// an admitted run can reach that initialization AFTER the cancel. On the old
// CancelHooks a nil hookCancel read as "no active work to stop": it set
// hooksClosing, cancelled nothing, and the admitted run then minted its own
// fresh uncancelled context and kept executing — holding DrainHooks until its
// own deadline while shutdown drained. The ordering below is that
// interleaving pinned in sequence rather than raced for.
func TestCancelHooksStopsHookAdmittedBeforeContextExists(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_hook_cancel_before_context", job.StateReady)
	const sha = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET artifact_sha256 = ? WHERE id = ?`, sha, id); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	lazy := &Service{Config: svc.Config, Jobs: jobs, Artifacts: svc.Artifacts, Now: svc.Now}
	lazy.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(ctx context.Context, _ string, _ []string) hook.Result {
			<-ctx.Done()
			return hook.Result{Ran: true, ExitCode: -1, Err: ctx.Err()}
		},
	}
	if lazy.hookCancel != nil {
		t.Fatal("a struct-literal Service already holds a hook cancel; this test no longer models the lazy path")
	}
	if !lazy.beginReadyHook(row.ID) {
		t.Fatal("beginReadyHook refused the admission")
	}
	lazy.CancelHooks()
	type outcome struct {
		result RefileResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		defer lazy.endReadyHook(row.ID)
		result, err := lazy.executeReadyHook(lazy.readyHookContext(), row, sha, "ready")
		done <- outcome{result: result, err: err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.result.Status != "cancelled" {
			t.Fatalf("admitted hook outcome = %+v, %v, want a cancelled run", got.result, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("hook admitted before the shared context existed never observed CancelHooks")
	}
	if !lazy.DrainHooks(5 * time.Second) {
		t.Fatal("cancelled hook did not release its admission")
	}
}

// An admitted automatic run must already be registered when DrainHooks starts:
// the old beginReadyHook admitted under hookMu but registered with hookWG
// after the unlock, so a drain could observe a zero counter and return true
// while the admitted hook still ran. Admitting directly (no hook body runs)
// isolates the contract: the admission alone must hold the drain, and only
// the paired release lets it go. On the old code the drain returns true
// immediately because nothing registered the admission.
func TestDrainHooksWaitsForAdmittedHook(t *testing.T) {
	svc, _ := newTestService(t)
	const id = "job_hook_admit_drain"
	if !svc.beginReadyHook(id) {
		t.Fatal("beginReadyHook refused the first admission")
	}
	if svc.DrainHooks(100 * time.Millisecond) {
		t.Fatal("drain returned true for an admitted but unreleased hook")
	}
	svc.endReadyHook(id)
	if !svc.DrainHooks(5 * time.Second) {
		t.Fatal("drain did not observe the released admission")
	}
}

// Shutdown closes admission before it drains: after CloseHookAdmission no new
// filing run may start, while an admission from before the close still holds
// the drain until it is released. On the old Close (drain before cancel, no
// admission close) a run admitted in that gap could outlive the store close.
func TestCloseHookAdmissionStopsNewRunsButDrainsInflight(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	if !svc.beginReadyHook("job_hook_closing_inflight") {
		t.Fatal("beginReadyHook refused the first admission")
	}
	svc.CloseHookAdmission()
	svc.CloseHookAdmission()
	if svc.beginReadyHook("job_hook_closing_new") {
		t.Fatal("beginReadyHook admitted after admission closed")
	}
	if svc.DrainHooks(100 * time.Millisecond) {
		t.Fatal("drain returned true while a pre-close admission still ran")
	}
	svc.endReadyHook("job_hook_closing_inflight")
	if !svc.DrainHooks(5 * time.Second) {
		t.Fatal("drain did not observe the released pre-close admission")
	}
	id := createFilingStateJob(t, jobs, "wr_hook_closing_refile", job.StateReady)
	svc.ReadyHook = &hook.Runner{Command: "configured"}
	_, err := svc.RefileJob(ctx, id)
	if !errors.Is(err, job.ErrConflict) || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("refile after admission closed = %v, want a shutting-down conflict", err)
	}
}

// A crashed daemon leaves hook.filing_reserved events whose deferred releases
// never run. Startup recovery must close every dead owner's reservation
// before Archive can use the job again, and mark each release as
// stale_after_restart instead of a normal completion — while a reservation
// owned by a live process keeps its fence. Job A carries three dead
// reservations (a dead pid with a foreign token, this pid with a foreign
// token for pid reuse after death, and an old unattested legacy row); job B
// carries this process's own reservation plus a fresh legacy row, both of
// which recovery must not touch: the first names a live owner, the second is
// newer than any possible run. On the old code nothing releases job A and
// the final Archive stays conflicted.
func TestStartupRecoveryReleasesOrphanedFilingReservation(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	// The age gate needs a bounded hook runtime; the timeout plus the pipe
	// wait plus margin bounds every possible run.
	svc.ReadyHook = &hook.Runner{Command: "configured", Timeout: time.Minute}
	id := createFilingStateJob(t, jobs, "wr_hook_orphan", job.StateResolving)
	sha := seedReadyArtifact(t, svc, jobs, id, "%PDF-1.4\norphan\n%%EOF")
	artifactPath, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.UpsertArtifact(ctx, job.Artifact{
		SHA256: sha, SizeBytes: 5000, MIME: "application/pdf",
		IdentityResult: "pass", Path: artifactPath,
	}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil, job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
	dead := map[string]any{"reservation_id": "hook_orphan_dead", "owner_pid": 999999999, "owner_token": "hook_dead"}
	reused := map[string]any{"reservation_id": "hook_orphan_reused", "owner_pid": os.Getpid(), "owner_token": "hook_dead"}
	legacy := map[string]any{"reservation_id": "hook_orphan_legacy"}
	for _, detail := range []map[string]any{dead, reused, legacy} {
		if err := jobs.RecordEvent(ctx, id, "hook.filing_reserved", detail); err != nil {
			t.Fatal(err)
		}
	}
	// The legacy row predates its writer's death by far: backdate it past
	// the bound (timeout + pipe wait + margin) so the age gate releases it.
	oldAt := store.FormatTime(time.Now().Add(-10 * time.Minute))
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE events SET at = ? WHERE job_id = ? AND kind = 'hook.filing_reserved' AND json_extract(detail_json, '$.reservation_id') = 'hook_orphan_legacy'`, oldAt, id); err != nil {
		t.Fatal(err)
	}
	liveID := createFilingStateJob(t, jobs, "wr_hook_live_owner", job.StateReady)
	live := map[string]any{"reservation_id": "hook_live", "owner_pid": os.Getpid(), "owner_token": hookProcessToken()}
	freshLegacy := map[string]any{"reservation_id": "hook_live_legacy"}
	for _, detail := range []map[string]any{live, freshLegacy} {
		if err := jobs.RecordEvent(ctx, liveID, "hook.filing_reserved", detail); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := jobs.Archive(ctx, id, true); !errors.Is(err, job.ErrConflict) {
		t.Fatalf("archive during unrecovered reservations = %v, want conflict", err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatal(err)
	}
	for _, reservation := range []string{"hook_orphan_dead", "hook_orphan_reused", "hook_orphan_legacy"} {
		var reason string
		err := jobs.S.DB().QueryRowContext(ctx, `
			SELECT COALESCE(json_extract(detail_json, '$.reason'), '')
			FROM events WHERE job_id = ? AND kind = 'hook.filing_released'
			AND json_extract(detail_json, '$.reservation_id') = ?
			ORDER BY seq DESC LIMIT 1`, id, reservation).Scan(&reason)
		if err != nil {
			t.Fatalf("recovery left no filing_released event for %s: %v", reservation, err)
		}
		if reason != "stale_after_restart" {
			t.Fatalf("recovery release for %s = reason %q, want stale_after_restart", reservation, reason)
		}
	}
	var liveReleases int
	if err := jobs.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE job_id = ? AND kind = 'hook.filing_released'`, liveID).Scan(&liveReleases); err != nil {
		t.Fatal(err)
	}
	if liveReleases != 0 {
		t.Fatalf("recovery released a live reservation %d times; job B holds this process's own plus a fresh legacy row", liveReleases)
	}
	result, err := jobs.Archive(ctx, id, true)
	if err != nil {
		t.Fatalf("archive after recovery = %v", err)
	}
	if result.Disposition != job.DispositionArchived {
		t.Fatalf("archive disposition = %q, want archived", result.Disposition)
	}
}

// An end-to-end handoff: the real runner exits 0 while a background sleep
// still holds the pipes past the 3 s WaitDelay, so runShell sees
// exec.ErrWaitDelay and records ok (not failed). The refile then succeeds
// and the fence closes normally. sleep 5 keeps the child past WaitDelay
// with only ~2 s of linger after the run returns.
func TestRefileHandoffHookRecordsOk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("background handoff uses POSIX shell semantics")
	}
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_hook_handoff_refile", job.StateReady)
	seedReadyArtifact(t, svc, jobs, id, "%PDF-1.4\nhandoff\n%%EOF")
	svc.ReadyHook = &hook.Runner{Command: `sleep 5 & exit 0`, Timeout: 10 * time.Second}
	result, err := svc.RefileJob(ctx, id)
	if err != nil || result.Status != "ok" || result.ExitCode != 0 {
		t.Fatalf("handoff refile = %+v, %v", result, err)
	}
	if err := svc.refuseFiledPaper(ctx, id); !errors.Is(err, job.ErrConflict) {
		t.Fatalf("refile guard after a handoff ok = %v, want conflict", err)
	}
	rows, _, err := svc.UnfiledJobs(ctx, UnfiledFailed, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.JobID == id {
			t.Fatalf("handed-off job listed as unfiled failed: %+v", row)
		}
	}
	var released int
	if err := jobs.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE job_id = ? AND kind = 'hook.filing_released'`, id).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if released != 1 {
		t.Fatalf("filing releases = %d, want 1", released)
	}
}

// seedReadyArtifact stores real artifact bytes and binds their digest to the
// job. Ready-hook recovery only dispatches for an artifact it can verify, so a
// bare sha256 column would leave nothing to file.
func seedReadyArtifact(t *testing.T, svc *Service, jobs *job.Store, jobID, body string) string {
	t.Helper()
	ctx := context.Background()
	digest := sha256.Sum256([]byte(body))
	sha := hex.EncodeToString(digest[:])
	staged := filepath.Join(t.TempDir(), "artifact.pdf")
	if err := os.WriteFile(staged, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Artifacts.Promote(staged, sha); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET artifact_sha256 = ? WHERE id = ?`, sha, jobID); err != nil {
		t.Fatal(err)
	}
	return sha
}

// A kill between the ready commit and the detached hook launch must surface
// through recovery: a settled ready job with no dispatch marker is launched
// once, and the marker keeps a second recovery from doubling it.
func TestRecoverMissingReadyHookDispatchesOnce(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, _ []string) hook.Result {
			return hook.Result{Ran: true, ExitCode: 0, Duration: 3 * time.Millisecond}
		},
	}
	id := createFilingStateJob(t, jobs, "wr_ready_hook_missing", job.StateReady)
	seedReadyArtifact(t, svc, jobs, id, "%PDF-1.4\nrecovered\n%%EOF")
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// The ready transition committed; the detached launch never ran.
	if err := svc.recoverMissingReadyHook(ctx, row); err != nil {
		t.Fatal(err)
	}
	if !svc.DrainHooks(5 * time.Second) {
		t.Fatal("recovered hook did not drain")
	}
	outcomes := waitForHookEvents(t, jobs, id, 1)
	if outcomes[0]["status"] != "ok" || outcomes[0]["trigger"] != "ready" {
		t.Fatalf("recovered filing event = %#v", outcomes[0])
	}
	// A restart after the dispatch marker must not launch the hook again.
	row, err = jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.recoverMissingReadyHook(ctx, row); err != nil {
		t.Fatal(err)
	}
	if !svc.DrainHooks(100 * time.Millisecond) {
		t.Fatal("second recovery queued unexpected hook work")
	}
	if got := waitForHookEvents(t, jobs, id, 1); len(got) != 1 {
		t.Fatalf("filing events = %#v, want exactly one launch", got)
	}
}

// Startup recovery replays the detached launch for settled jobs whose ready
// transition crashed before dispatching it.
func TestRecoverPreparedPublicationsDispatchesMissingReadyHook(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, _ []string) hook.Result {
			return hook.Result{Ran: true, ExitCode: 0, Duration: 3 * time.Millisecond}
		},
	}
	// The first startup with a hook configured records the hook epoch.
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatal(err)
	}
	id := createFilingStateJob(t, jobs, "wr_ready_hook_startup", job.StateReady)
	seedReadyArtifact(t, svc, jobs, id, "%PDF-1.4\nstartup\n%%EOF")
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatal(err)
	}
	if !svc.DrainHooks(5 * time.Second) {
		t.Fatal("startup-recovered hook did not drain")
	}
	if outcomes := waitForHookEvents(t, jobs, id, 1); outcomes[0]["trigger"] != "ready" {
		t.Fatalf("startup filing event = %#v", outcomes[0])
	}
}

// Jobs that settled before an on_ready hook was first configured must not
// fire it when startup recovery first sees the command.
func TestRecoverPreparedPublicationsSkipsJobsReadyBeforeHookEpoch(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_ready_hook_historical", job.StateReady)
	seedReadyArtifact(t, svc, jobs, id, "%PDF-1.4\nhistorical\n%%EOF")
	var ran atomic.Int32
	svc.ReadyHook = &hook.Runner{
		Command: "configured",
		Exec: func(_ context.Context, _ string, _ []string) hook.Result {
			ran.Add(1)
			return hook.Result{Ran: true}
		},
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatal(err)
	}
	if !svc.DrainHooks(5 * time.Second) {
		t.Fatal("hooks did not drain")
	}
	if ran.Load() != 0 {
		t.Fatalf("historical job fired the hook %d times", ran.Load())
	}
	// A later transition (ready -> imported) must not make the job look newer
	// than the epoch: only the transition into ready counts.
	if err := jobs.Transition(ctx, id, job.StateReady, job.StateImported, nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatal(err)
	}
	if !svc.DrainHooks(5 * time.Second) {
		t.Fatal("hooks did not drain")
	}
	if ran.Load() != 0 {
		t.Fatalf("historical job moved to imported fired the hook %d times", ran.Load())
	}
}

// waitForHookEvents waits for at least want hook.on_ready events, then
// returns every hook.on_ready detail in order.
func waitForHookEvents(t *testing.T, jobs *job.Store, id string, want int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		events, err := jobs.Events(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		var out []map[string]any
		for _, event := range events {
			if event["kind"] != "hook.on_ready" {
				continue
			}
			detail, ok := event["detail"].(map[string]any)
			if !ok {
				t.Fatalf("hook event detail = %#v", event["detail"])
			}
			out = append(out, detail)
		}
		if len(out) >= want {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("hook.on_ready events = %d, want at least %d", len(out), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// retryWaitDetail returns the detail of the job's most recent transition
// into retry_wait, so tests can inspect what a park actually reported.
func retryWaitDetail(t *testing.T, jobs *job.Store, id string) map[string]any {
	t.Helper()
	events, err := jobs.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "job.transition" {
			continue
		}
		detail, ok := events[i]["detail"].(map[string]any)
		if !ok {
			continue
		}
		if to, _ := detail["to"].(string); to == job.StateRetryWait {
			return detail
		}
	}
	t.Fatal("no retry_wait transition event recorded")
	return nil
}

// Regression coverage for the DOI 10.3389/feduc.2018.00095 incident: both
// candidates failed permanently (403, classified invalid) while an unrelated
// resolver was the thing actually temporary, yet every park asserted
// "candidate_temporarily_unavailable" — a cause the pass never observed. The
// retry_wait detail must now name what actually happened instead.
func TestRetryPlanReportsWhatItObserved(t *testing.T) {
	t.Run("permanent_candidate_and_temporary_resolver", func(t *testing.T) {
		svc, jobs := newTestService(t)
		ctx := context.Background()
		svc.Config.Sources["flaky"] = config.Source{Enabled: true}
		working := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
			Source: "fixture", URL: "https://example.test/expired-sas.pdf", Version: resolver.VersionPublished,
			AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
		}}}
		flaky := &fakeResolver{name: "flaky", err: &resolver.TemporaryError{Err: errors.New("upstream rate limited")}}
		svc.Resolvers = []ResolverEntry{
			{Adapter: working, Policy: config.Source{Enabled: true}},
			{Adapter: flaky, Policy: config.Source{Enabled: true}},
		}
		// The publisher link's signature is expired: every fetch is a
		// permanent 403, never a retryable one — the candidate is dead, not
		// waiting.
		svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
			return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "sas token expired"}
		}
		svc.Validate = passValidation()
		id, err := svc.Submit(ctx, doiRequest("wr_observed_mixed"))
		if err != nil {
			t.Fatal(err)
		}
		row, err := jobs.ClaimNext(ctx, "w", time.Minute)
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
		if got.State != job.StateRetryWait {
			t.Fatalf("state = %s, want retry_wait", got.State)
		}
		detail := retryWaitDetail(t, jobs, id)
		if detail["reason"] != "acquisition_inputs_temporarily_unavailable" {
			t.Fatalf("reason = %v, want acquisition_inputs_temporarily_unavailable", detail["reason"])
		}
		if n, _ := detail["retryable_candidates"].(float64); n != 0 {
			t.Fatalf("retryable_candidates = %v, want 0 (the candidate failed permanently)", detail["retryable_candidates"])
		}
		if n, _ := detail["temporary_resolvers"].(float64); n != 1 {
			t.Fatalf("temporary_resolvers = %v, want 1", detail["temporary_resolvers"])
		}
		if n, _ := detail["closed_source_gates"].(float64); n != 0 {
			t.Fatalf("closed_source_gates = %v, want 0", detail["closed_source_gates"])
		}
	})

	t.Run("pure_gate_pass_not_counted_against_budget", func(t *testing.T) {
		svc, jobs := newTestService(t)
		ctx := context.Background()
		svc.RetryDelay = time.Millisecond
		svc.Budgets = budget.New(jobs.S)
		gate := time.Now().UTC().Add(18 * time.Hour)
		if err := svc.Budgets.Defer(ctx, "fixture", config.Source{Enabled: true}, gate); err != nil {
			t.Fatal(err)
		}
		adapter := &fakeResolver{name: "fixture"}
		svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
		svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
			return fetch.Result{}, errors.New("fetch must not run: the only source is gated")
		}
		svc.Validate = passValidation()
		id, err := svc.Submit(ctx, doiRequest("wr_observed_gate"))
		if err != nil {
			t.Fatal(err)
		}
		// Drive it well past the retry budget cap; a pass that made no
		// request must never be counted against it.
		for range maxRetryAttempts + 4 {
			row, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if row.State != job.StateQueued && row.State != job.StateRetryWait {
				t.Fatalf("job left the retry cycle in %s; a closed gate is not a verdict", row.State)
			}
			if err := svc.Process(ctx, row); err != nil {
				t.Fatal(err)
			}
		}
		got, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != job.StateRetryWait {
			t.Fatalf("state after %d gate parks = %s, want retry_wait (never exhausted)", maxRetryAttempts+4, got.State)
		}
		detail := retryWaitDetail(t, jobs, id)
		if detail["retry_kind"] != retryKindSourceGate {
			t.Fatalf("retry_kind = %v, want %q", detail["retry_kind"], retryKindSourceGate)
		}
	})

	t.Run("wake_time_is_earliest_of_all_three_observations", func(t *testing.T) {
		base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		plan := retryPlan{}
		plan.observeCandidateTemporary(base, 3*time.Minute, time.Second)
		plan.observeResolverTemporary(base, time.Minute, time.Second) // earliest
		plan.observeBudgetRefusal(&budget.ErrDeferred{Until: base.Add(2 * time.Minute)})
		want := base.Add(1 * time.Minute)
		if got := plan.at(); !got.Equal(want) {
			t.Fatalf("retry wake = %v, want earliest observation %v", got, want)
		}
		if got := plan.temporary(); !got.Equal(want) {
			t.Fatalf("temporary retry = %v, want %v", got, want)
		}
	})

	// Verified in production 2026-08-12: openaire's process-local token bucket
	// refused a request every few seconds while openalex sat behind a real
	// 24-hour quota gate. Both surfaced as budget.ErrDeferred, the plan kept
	// only the earliest, and every job woke on the token bucket, re-ran every
	// source, learned nothing and re-parked — 10,437 durable transitions in 97
	// minutes across 82 jobs, uncharged because a source_gate park spends no
	// attempt. The durable gate is the only honest wake time here.
	t.Run("advisory_throttle_never_outranks_a_durable_gate", func(t *testing.T) {
		base := time.Date(2026, 8, 12, 1, 37, 0, 0, time.UTC)
		plan := retryPlan{}
		plan.observeBudgetRefusal(&budget.ErrDeferred{
			Source: "openalex", Until: base.Add(23 * time.Hour),
		})
		plan.observeBudgetRefusal(&budget.ErrDeferred{
			Source: "openaire", Until: base.Add(5 * time.Second), Advisory: true,
		})
		if got, want := plan.at(), base.Add(23*time.Hour); !got.Equal(want) {
			t.Fatalf("retry wake = %v, want the durable gate %v", got, want)
		}
		if !plan.hasClosedSourceGate() || plan.advisoryOnly() {
			t.Fatal("a pass holding a durable gate must stay distinct from advisory-only")
		}
		if plan.kind() != retryKindSourceGate {
			t.Fatalf("kind = %q, want %q", plan.kind(), retryKindSourceGate)
		}
	})

	// With no durable gate the throttle is the only observation. It is not a
	// wake time — sub-second parks are the spin itself — so the job falls back
	// to the ordinary retry cadence. It is also not an attempt: no request was
	// made, so charging it would let papio's own throttle settle a job
	// "temporary source failures did not clear" about sources it never called.
	// Liveness comes from the cadence floor, not from the budget.
	// The exemption must be narrow. A pass where sources WERE reached and simply
	// had nothing is a real answer: it stays chargeable, so the retry budget can
	// still bound it and the job can eventually settle. Exempting it turned an
	// answered-but-empty pass into an uncharged 30-second re-park forever.
	t.Run("a_pass_that_reached_sources_is_still_charged", func(t *testing.T) {
		now := time.Date(2026, 8, 12, 1, 37, 0, 0, time.UTC)
		plan := retryPlan{}
		plan.observeSourceCalled()
		plan.observeSourceCalled()
		plan.observeBudgetRefusal(&budget.ErrDeferred{
			Source: "openaire", Until: now.Add(3 * time.Second), Advisory: true,
		})
		if plan.advisoryOnly() {
			t.Fatal("a pass that called sources is not advisory-only")
		}
		if plan.kind() != retryKindTemporary {
			t.Fatalf("kind = %q, want %q so the retry budget bounds it", plan.kind(), retryKindTemporary)
		}
		if plan.empty() {
			t.Fatal("a throttled source papio never asked must not settle the job")
		}
	})

	t.Run("advisory_only_pass_uses_retry_cadence_and_is_not_charged", func(t *testing.T) {
		svc, jobs := newTestService(t)
		ctx := context.Background()
		now := time.Date(2026, 8, 12, 1, 37, 0, 0, time.UTC)
		svc.Now = func() time.Time { return now }
		svc.RetryDelay = 30 * time.Second
		id, err := svc.Submit(ctx, doiRequest("wr_advisory_only"))
		if err != nil {
			t.Fatal(err)
		}
		if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving,
			map[string]any{"reason": "scheduler_dispatch"}); err != nil {
			t.Fatal(err)
		}
		row, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		plan := retryPlan{}
		plan.observeBudgetRefusal(&budget.ErrDeferred{
			Source: "openaire", Until: now.Add(3 * time.Second), Advisory: true,
		})
		if !plan.advisoryOnly() || plan.empty() {
			t.Fatalf("advisory-only plan = %+v, want advisory-only and non-empty", plan)
		}
		if plan.kind() != retryKindAdvisory {
			t.Fatalf("kind = %q, want %q", plan.kind(), retryKindAdvisory)
		}
		if err := svc.parkForRetry(ctx, row, job.StateResolving, plan,
			map[string]any{"reason": "resolver_temporarily_unavailable"},
			job.TerminalReasonTemporarySourceFailuresDidNotClear, ""); err != nil {
			t.Fatal(err)
		}
		got, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		retryAt, err := time.Parse(time.RFC3339Nano, got.RetryAt)
		if err != nil {
			t.Fatalf("parsing retry_at %q: %v", got.RetryAt, err)
		}
		if wake := retryAt.Sub(now); wake < svc.RetryDelay {
			t.Fatalf("retry_at is %v out, want at least the %v retry cadence", wake, svc.RetryDelay)
		}
		// The defect this guards: charging advisory parks let eight of them —
		// four minutes at a 30s cadence — exhaust the budget and settle the job
		// as though its sources had failed.
		for range maxRetryAttempts + 2 {
			cur, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if cur.State != job.StateRetryWait {
				t.Fatalf("job left the retry cycle in %s; a self-inflicted throttle is not a verdict", cur.State)
			}
			if err := jobs.Transition(ctx, id, job.StateRetryWait, job.StateResolving,
				map[string]any{"reason": "scheduler_dispatch"}); err != nil {
				t.Fatal(err)
			}
			again, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.parkForRetry(ctx, again, job.StateResolving, plan,
				map[string]any{"reason": "resolver_temporarily_unavailable"},
				job.TerminalReasonTemporarySourceFailuresDidNotClear, ""); err != nil {
				t.Fatal(err)
			}
		}
		if svc.retryBudgetExhausted(ctx, id) {
			t.Fatal("advisory parks exhausted the retry budget; no request was ever made")
		}
	})
}

// onceTemporaryResolver stands in for the "unrelated temporary source/gate"
// that populated the pass-wide retry plan in the verified production
// incident: it fails once (a transient outage), then clears, contributing no
// candidates either way in both calls.
type onceTemporaryResolver struct {
	name  string
	calls int
}

func (r *onceTemporaryResolver) Name() string { return r.name }
func (r *onceTemporaryResolver) Resolve(context.Context, work.Work) ([]resolver.Candidate, error) {
	r.calls++
	if r.calls == 1 {
		return nil, &resolver.TemporaryError{Err: errors.New("gate down"), RetryAfter: time.Millisecond}
	}
	return nil, nil
}

// runOABrowserHintFixture reproduces the verified incident
// (10.3389/feduc.2018.00095: fully open access, expired Azure SAS link) over
// two passes. A blocked direct candidate becomes invalid; a non-direct article
// page becomes skipped without a fetch. An unrelated resolver gate makes pass
// 1 retry. Pass 2 must retain the OA browser route even though neither settled
// candidate returns to the pending queue.
func runOABrowserHintFixture(t *testing.T, requestID, oaURL string, direct bool) (*Service, *job.Store, string) {
	t.Helper()
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = config.ModeDelegated
	svc.RetryDelay = time.Millisecond
	oa := &fakeResolver{name: "oa", cands: []resolver.Candidate{{
		Source: "oa", URL: oaURL, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: direct, IdentityConfidence: 1,
	}}}
	gate := &onceTemporaryResolver{name: "gate"}
	svc.Resolvers = []ResolverEntry{
		{Adapter: oa, Policy: config.Source{Enabled: true}},
		{Adapter: gate, Policy: config.Source{Enabled: true}},
	}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "forbidden"}
	}
	svc.Validate = passValidation()

	id, err := svc.Submit(ctx, doiRequest(requestID))
	if err != nil {
		t.Fatal(err)
	}

	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	afterPass1, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if afterPass1.State != job.StateRetryWait {
		t.Fatalf("pass 1 state = %s, want retry_wait (unrelated gate should have parked, not exhausted, the job)", afterPass1.State)
	}

	row, err = jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	return svc, jobs, id
}

// This is the incident itself: without the durable hint, pass 2's empty
// pending queue never re-runs isOABrowserBlocked, oaBrowserURL resets to ""
// in memory, and exhaustedCandidates falls through to an institutional
// OpenURL handoff for a paper that needs no institution.
func TestOABrowserHintSurvivesEmptyPendingQueueOnLaterPass(t *testing.T) {
	const oaURL = "https://example.test/oa-survives.pdf"
	_, jobs, id := runOABrowserHintFixture(t, "wr_oa_hint_survives", oaURL, true)
	ctx := context.Background()

	got, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != job.StateAwaitingHuman {
		t.Fatalf("pass 2 state = %s, want awaiting_human", got.State)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 1 || actions[0].JobID != id || actions[0].Kind != "openurl_handoff" {
		t.Fatalf("actions = %+v, want one openurl_handoff", actions)
	}
	// The routing decision on pass 2 must match pass 1's: open-access browser
	// handoff, never the institutional OpenURL sign-in this paper never needed.
	if actions[0].Detail != OABrowserHandoffActionDetail(oaURL) {
		t.Fatalf("handoff detail = %q, want OA browser handoff for %q (institutional handoff would mean the hint was lost)", actions[0].Detail, oaURL)
	}
	if actions[0].RequiresAuth {
		t.Fatalf("OA browser handoff must not require auth: %+v", actions[0])
	}
}

func TestNonDirectOAHandoffSurvivesRetry(t *testing.T) {
	const landing = "https://example.test/article?token=PRIVATE_ROUTE_TOKEN"
	_, jobs, id := runOABrowserHintFixture(t, "wr_oa_landing_survives", landing, false)
	ctx := context.Background()
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 1 || actions[0].JobID != id || actions[0].Kind != "openurl_handoff" ||
		actions[0].RequiresAuth || actions[0].Detail != OABrowserHandoffActionDetail(landing) {
		t.Fatalf("want the same unauthenticated article handoff after retry, got %+v", actions)
	}
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE_ROUTE_TOKEN") {
		t.Fatalf("the durable handoff hint leaked a bearer token: %s", encoded)
	}
}

// safeType, redacted candidate rows, and now the oa_browser_hint event all
// exist so upstream bearer URLs never reach durable storage. This asserts on
// the actual event detail contents, not just the event kind, so a future
// change that widens the hint payload to "just store the URL" is caught here
// rather than in production.
func TestOABrowserHintEventNeverStoresBearerURL(t *testing.T) {
	const oaURL = "https://example.test/oa-secret.pdf?sig=SHOULD_NEVER_PERSIST"
	_, jobs, id := runOABrowserHintFixture(t, "wr_oa_hint_no_leak", oaURL, true)
	ctx := context.Background()

	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), oaURL) || strings.Contains(string(encoded), "SHOULD_NEVER_PERSIST") {
		t.Fatalf("a job event leaked the bearer OA URL: %s", encoded)
	}

	found := false
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != oaBrowserHintEventKind {
			continue
		}
		found = true
		detail, _ := event["detail"].(map[string]any)
		if _, hasURL := detail["url"]; hasURL {
			t.Fatalf("oa_browser_hint event detail carries a url field: %+v", detail)
		}
		urlKey, _ := detail["url_key"].(string)
		if urlKey == "" {
			t.Fatalf("oa_browser_hint event detail missing url_key: %+v", detail)
		}
	}
	if !found {
		t.Fatalf("expected an %s event, events = %+v", oaBrowserHintEventKind, events)
	}
}

// fakeLandingReader stands in for internal/landingmeta.Reader: it maps a
// landing URL to the citation_pdf_url the fixture page would advertise,
// without any real network I/O.
type fakeLandingReader struct {
	pdfURLFor map[string]string
	err       error
	calls     int
}

func (f *fakeLandingReader) PDFURLFor(_ context.Context, landingURL string) (string, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	return f.pdfURLFor[landingURL], nil
}

// landingExpansionFetch classifies every candidate URL other than pdfURL as
// the incident's dead, permanently-403ing publisher link, and only succeeds
// for the derived citation_pdf_url candidate — so a passing test proves the
// job actually walked through expansion rather than acquiring by luck.
func landingExpansionFetch(pdfURL string) FetchFunc {
	return func(_ context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
		if c.URL != pdfURL {
			return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "sas token expired"}
		}
		body := pdfBytes(c.URL)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fetch.Result{}, err
		}
		sum := sha256.Sum256(body)
		return fetch.Result{
			TempPath: path, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(body)),
			SniffedMIME: "application/pdf", ContentType: "application/pdf", HTTPStatus: 200,
			FinalHost: "frontiersin.example",
		}, nil
	}
}

// TestLandingExpansionRecoversDeadOpenAccessPDF reproduces the verified
// incident (DOI 10.3389/feduc.2018.00095): Unpaywall and OpenAlex both
// return the SAME dead, SAS-expired publisher URL as separate open-access
// candidates, both carrying the same doi.org Landing URL. Both 403
// permanently, but that landing page advertises a working citation_pdf_url,
// and the job must acquire it in the same Process pass instead of parking
// or falling through to an institutional handoff. Two dead candidates
// sharing one landing page must also cost exactly one landing GET, not one
// per candidate.
func TestLandingExpansionRecoversDeadOpenAccessPDF(t *testing.T) {
	const deadURL = "https://blob.example/expired-sas.pdf?se=2021-02-16"
	const landingURL = "https://doi.org/10.3389/feduc.2018.00095"
	const pdfURL = "https://frontiersin.example/articles/pdf/valid.pdf"

	svc, jobs := newTestService(t)
	ctx := context.Background()
	unpaywall := &fakeResolver{name: "unpaywall", cands: []resolver.Candidate{{
		Source: "unpaywall", URL: deadURL, Landing: landingURL, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "cc-by-4.0", Direct: true, IdentityConfidence: 1,
	}}}
	openalex := &fakeResolver{name: "openalex", cands: []resolver.Candidate{{
		Source: "openalex", URL: deadURL, Landing: landingURL, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "cc-by-4.0", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{
		{Adapter: unpaywall, Policy: config.Source{Enabled: true}},
		{Adapter: openalex, Policy: config.Source{Enabled: true}},
	}
	svc.Fetch = landingExpansionFetch(pdfURL)
	svc.Validate = passValidation()
	reader := &fakeLandingReader{pdfURLFor: map[string]string{landingURL: pdfURL}}
	svc.LandingReader = reader

	id, err := svc.Submit(ctx, doiRequest("wr_landing_expansion_recovers"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "w", time.Minute)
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
	if got.State != job.StateReady {
		t.Fatalf("state = %s, want ready (the job had a working recovery route and must not park)", got.State)
	}
	if reader.calls != 1 {
		t.Fatalf("landing reader called %d times, want 1 (both dead candidates share one landing page)", reader.calls)
	}
}

// TestLandingExpansionNilReaderLeavesParkingUnchanged asserts the nil-safety
// contract: without a wired LandingReader, a job with the exact shape of the
// verified incident (permanent open-access 403 plus an unrelated temporary
// resolver) must park exactly as it did before this feature existed, byte
// for byte — same state, same reason, same observation counts.
func TestLandingExpansionNilReaderLeavesParkingUnchanged(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	svc.Config.Sources["flaky"] = config.Source{Enabled: true}
	const landingURL = "https://doi.org/10.3389/feduc.2018.00095"
	working := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: "https://example.test/expired-sas.pdf", Landing: landingURL, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	flaky := &fakeResolver{name: "flaky", err: &resolver.TemporaryError{Err: errors.New("upstream rate limited")}}
	svc.Resolvers = []ResolverEntry{
		{Adapter: working, Policy: config.Source{Enabled: true}},
		{Adapter: flaky, Policy: config.Source{Enabled: true}},
	}
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "sas token expired"}
	}
	svc.Validate = passValidation()
	// svc.LandingReader is left nil: expansion must be a strict no-op.

	id, err := svc.Submit(ctx, doiRequest("wr_landing_expansion_nil_reader"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "w", time.Minute)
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
	if got.State != job.StateRetryWait {
		t.Fatalf("state = %s, want retry_wait (nil reader must change nothing)", got.State)
	}
	detail := retryWaitDetail(t, jobs, id)
	if detail["reason"] != "acquisition_inputs_temporarily_unavailable" {
		t.Fatalf("reason = %v, want acquisition_inputs_temporarily_unavailable", detail["reason"])
	}
	if n, _ := detail["retryable_candidates"].(float64); n != 0 {
		t.Fatalf("retryable_candidates = %v, want 0", detail["retryable_candidates"])
	}
	if n, _ := detail["temporary_resolvers"].(float64); n != 1 {
		t.Fatalf("temporary_resolvers = %v, want 1", detail["temporary_resolvers"])
	}
	if n, _ := detail["closed_source_gates"].(float64); n != 0 {
		t.Fatalf("closed_source_gates = %v, want 0", detail["closed_source_gates"])
	}
}

// TestLandingExpansionEventNeverStoresBearerURLs asserts the same
// redacted-URL discipline as TestOABrowserHintEventNeverStoresBearerURL: the
// landing_derived provenance event, and every other event this Process call
// records, must carry the parent's url_key only — never the dead candidate
// URL, the landing URL, or the derived PDF URL.
func TestLandingExpansionEventNeverStoresBearerURLs(t *testing.T) {
	const deadURL = "https://blob.example/expired.pdf?sig=DEAD_SHOULD_NEVER_PERSIST"
	const landingURL = "https://doi.org/10.3389/feduc.2018.00095?ref=LANDING_SHOULD_NEVER_PERSIST"
	const pdfURL = "https://frontiersin.example/valid.pdf?tok=PDF_SHOULD_NEVER_PERSIST"

	svc, jobs := newTestService(t)
	ctx := context.Background()
	adapter := &fakeResolver{name: "fixture", cands: []resolver.Candidate{{
		Source: "fixture", URL: deadURL, Landing: landingURL, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	svc.Fetch = landingExpansionFetch(pdfURL)
	svc.Validate = passValidation()
	svc.LandingReader = &fakeLandingReader{pdfURLFor: map[string]string{landingURL: pdfURL}}

	id, err := svc.Submit(ctx, doiRequest("wr_landing_expansion_no_leak"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "w", time.Minute)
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
	if got.State != job.StateReady {
		t.Fatalf("state = %s, want ready", got.State)
	}

	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{deadURL, landingURL, pdfURL, "SHOULD_NEVER_PERSIST"} {
		if strings.Contains(string(encoded), leaked) {
			t.Fatalf("a job event leaked a bearer URL (%q): %s", leaked, encoded)
		}
	}

	found := false
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != landingDerivedEventKind {
			continue
		}
		found = true
		detail, _ := event["detail"].(map[string]any)
		if detail["derived"] != "citation_pdf_url" {
			t.Fatalf("landing_derived event detail = %+v, want derived=citation_pdf_url", detail)
		}
		if _, hasKey := detail["parent_url_key"]; !hasKey {
			t.Fatalf("landing_derived event detail missing parent_url_key: %+v", detail)
		}
	}
	if !found {
		t.Fatalf("expected a %s event, events = %+v", landingDerivedEventKind, events)
	}
}

// TestLandingExpansionSurvivesRetryableDerivedFetchFailure is the fix for
// the defect expandLandingSeeds' original tried-map comment falsified: a
// landing-derived candidate is never reproduced by any resolver, so once
// live is rebuilt fresh on the next pass it has no entry for the derived
// candidate's url_key. A 503 on pass 1 flips it retryable, ResetCandidates
// flips it back to pending on pass 2, and — without the fix —
// NextPendingCandidate hands back a url_key live can't find, so it is
// marked skipped, which ResetCandidates never revives: the recovery this
// whole mechanism exists to provide is permanently erased by one transient
// failure, and the job falls back to an institutional OpenURL handoff for a
// paper that needs no institution. This asserts the opposite: pass 2 must
// re-read the same landing page (rederivableLandingSeeds), rediscover the
// identical PDF URL, and let the pending-queue loop fetch it again — at
// most once per pass, and without ever opening that handoff.
func TestLandingExpansionSurvivesRetryableDerivedFetchFailure(t *testing.T) {
	const deadURL = "https://blob.example/expired-sas.pdf?se=2021-02-16"
	const landingURL = "https://doi.org/10.3389/feduc.2018.00095"
	const pdfURL = "https://frontiersin.example/articles/pdf/valid.pdf"

	svc, jobs := newTestService(t)
	ctx := context.Background()
	svc.RetryDelay = time.Millisecond
	unpaywall := &fakeResolver{name: "unpaywall", cands: []resolver.Candidate{{
		Source: "unpaywall", URL: deadURL, Landing: landingURL, Version: resolver.VersionPublished,
		AccessBasis: resolver.AccessOpen, ReuseLicense: "cc-by-4.0", Direct: true, IdentityConfidence: 1,
	}}}
	svc.Resolvers = []ResolverEntry{{Adapter: unpaywall, Policy: config.Source{Enabled: true}}}

	pdfFetchAttempts := 0
	svc.Fetch = func(_ context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
		if c.URL != pdfURL {
			return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "sas token expired"}
		}
		pdfFetchAttempts++
		if pdfFetchAttempts == 1 {
			return fetch.Result{}, &fetch.Error{Class: fetch.ClassRetryable, HTTPStatus: 503, Msg: "upstream unavailable"}
		}
		body := pdfBytes(c.URL)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fetch.Result{}, err
		}
		sum := sha256.Sum256(body)
		return fetch.Result{
			TempPath: path, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(body)),
			SniffedMIME: "application/pdf", ContentType: "application/pdf", HTTPStatus: 200,
			FinalHost: "frontiersin.example",
		}, nil
	}
	svc.Validate = passValidation()
	reader := &fakeLandingReader{pdfURLFor: map[string]string{landingURL: pdfURL}}
	svc.LandingReader = reader

	id, err := svc.Submit(ctx, doiRequest("wr_landing_expansion_retryable_derived"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "w", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	afterPass1, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if afterPass1.State != job.StateRetryWait {
		t.Fatalf("pass 1 state = %s, want retry_wait (a 503 on the derived candidate must park for retry, not exhaust or park as manual)", afterPass1.State)
	}
	if reader.calls != 1 {
		t.Fatalf("landing reader called %d times after pass 1, want 1", reader.calls)
	}

	row, err = jobs.Get(ctx, id)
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
	if got.State != job.StateReady {
		t.Fatalf("state = %s, want ready (a transient 503 on the recovered candidate must not discard the recovery)", got.State)
	}
	if pdfFetchAttempts != 2 {
		t.Fatalf("pdf fetch attempts = %d, want 2 (503 then success on the SAME re-derived url_key)", pdfFetchAttempts)
	}
	if reader.calls != 2 {
		t.Fatalf("landing reader called %d times total, want 2 (at most once per pass, across both passes)", reader.calls)
	}

	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range actions {
		if a.Kind == "openurl_handoff" {
			t.Fatalf("job opened an institutional handoff despite a fully open-access recovery route: %+v", a)
		}
	}
	if len(actions) != 0 {
		t.Fatalf("actions = %+v, want none (the job must acquire cleanly)", actions)
	}
}

// Programmer-error guard: a partially wired Service must fail before any state
// change when fetch or validation dependencies are missing.
func TestProcessRejectsMissingFetchOrValidateDependencies(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()

	id, err := svc.Submit(ctx, doiRequest("wr_nil_fetch_validate"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "worker", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("claim = %+v, %v", row, err)
	}
	before, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	const wantErr = "acquisition service is missing fetch/validation dependencies"
	fetches := 0
	for _, tc := range []struct {
		name string
		wire func(*Service)
	}{
		{
			name: "nil Fetch",
			wire: func(s *Service) {
				s.Fetch = nil
				s.Validate = passValidation()
			},
		},
		{
			name: "nil Validate",
			wire: func(s *Service) {
				s.Fetch = fakeDownload(&fetches)
				s.Validate = nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.wire(svc)
			err := svc.Process(ctx, row)
			if err == nil {
				t.Fatal("expected error")
			}
			if err.Error() != wantErr {
				t.Fatalf("error = %q, want %q", err, wantErr)
			}
			after, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if after.State != before.State || after.UpdatedAt != before.UpdatedAt {
				t.Fatalf("job mutated: before=%+v after=%+v", before, after)
			}
		})
	}
}
func TestDeliveryJoinPollAtBoundaries(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(4 * time.Hour).Format(time.RFC3339Nano)
	past := now.Add(-time.Hour).Format(time.RFC3339Nano)
	justFuture := now.Add(time.Nanosecond).Format(time.RFC3339Nano)
	exactNow := now.Format(time.RFC3339Nano)
	defaultNext := now.Add(time.Hour) // NextCheck(now,0,0) == now+60m

	cases := []struct {
		name string
		ex   *delivery.Request
		want time.Time
	}{
		{"nil request falls back to default cadence", nil, defaultNext},
		{"empty NextCheckAt falls back to default cadence", &delivery.Request{}, defaultNext},
		{"invalid NextCheckAt falls back to default cadence", &delivery.Request{NextCheckAt: "not-a-time"}, defaultNext},
		{"past NextCheckAt falls back to default cadence", &delivery.Request{NextCheckAt: past}, defaultNext},
		{"exact now is not after, falls back to default cadence", &delivery.Request{NextCheckAt: exactNow}, defaultNext},
		{"future NextCheckAt is reused verbatim", &delivery.Request{NextCheckAt: future}, mustParseRFC3339Nano(t, future)},
		{"just-after-now is still in the future and reused", &delivery.Request{NextCheckAt: justFuture}, mustParseRFC3339Nano(t, justFuture)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := deliveryJoinPollAt(now, c.ex)
			if !got.Equal(c.want) {
				t.Fatalf("deliveryJoinPollAt(%v,%v)=%v want %v (delta %v)", now, exSummary(c.ex), got, c.want, got.Sub(c.want))
			}
		})
	}

	// Perturbation guard: the fallback must be exactly NextCheck(now,0,0)
	// (60m default). If the default or base ever changes, this fails.
	t.Run("fallback arithmetic is exactly 60m", func(t *testing.T) {
		got := deliveryJoinPollAt(now, nil)
		if got != now.Add(time.Hour) {
			t.Fatalf("fallback = %v, want %v (exactly 60m)", got, now.Add(time.Hour))
		}
		// One nanosecond earlier must still reuse; one nanosecond equal must not.
		futureOneNs := now.Add(time.Nanosecond).Format(time.RFC3339Nano)
		if g := deliveryJoinPollAt(now, &delivery.Request{NextCheckAt: futureOneNs}); !g.Equal(mustParseRFC3339Nano(t, futureOneNs)) {
			t.Fatalf("nanosecond-future not reused: %v", g)
		}
		if g := deliveryJoinPollAt(now, &delivery.Request{NextCheckAt: now.Format(time.RFC3339Nano)}); !g.Equal(now.Add(time.Hour)) {
			t.Fatalf("exact-now should fall back to 60m, got %v", g)
		}
	})
}

func mustParseRFC3339Nano(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return v
}

func exSummary(ex *delivery.Request) string {
	if ex == nil {
		return "<nil>"
	}
	if ex.NextCheckAt == "" {
		return "<empty>"
	}
	return ex.NextCheckAt
}
func TestReconciliationAttemptCountSemantics(t *testing.T) {
	ctx := context.Background()
	reconCases := []struct {
		name      string
		requestID int64
		seed      func(*testing.T, *job.Store, string)
		want      int
	}{
		{
			name:      "empty events returns zero",
			requestID: 42,
			seed:      func(t *testing.T, jobs *job.Store, id string) {},
			want:      0,
		},
		{
			name:      "counts only delivery.reconciliation_attempt for matching request",
			requestID: 7,
			seed: func(t *testing.T, jobs *job.Store, id string) {
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(7), "attempt": 1})
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(7), "attempt": 2})
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(8), "attempt": 1})
				_ = jobs.RecordEvent(ctx, id, "zotio.auto_import", map[string]any{"status": "applied"})
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": "not-a-number"})
			},
			want: 2,
		},
		{
			name:      "other request id counted separately",
			requestID: 9,
			seed: func(t *testing.T, jobs *job.Store, id string) {
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(7)})
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(7)})
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(9)})
			},
			want: 1,
		},
		{
			name:      "zero request id matches only zero",
			requestID: 0,
			seed: func(t *testing.T, jobs *job.Store, id string) {
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(0)})
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(1)})
			},
			want: 1,
		},
		{
			name:      "non-numeric detail ignored (not counted)",
			requestID: 7,
			seed: func(t *testing.T, jobs *job.Store, id string) {
				_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": "oops"})
			},
			want: 0,
		},
	}
	for _, c := range reconCases {
		t.Run(c.name, func(t *testing.T) {
			svc, jobs := newTestService(t)
			// Build a valid request_id from the case name: A-Za-z0-9_- only, 8-128 chars.
			safe := strings.ReplaceAll(c.name, " ", "_")
			safe = strings.ReplaceAll(safe, ".", "_")
			safe = strings.ReplaceAll(safe, "(", "_")
			safe = strings.ReplaceAll(safe, ")", "_")
			id, err := svc.Submit(ctx, doiRequestFor("wr_recon_"+safe))
			if err != nil {
				t.Fatal(err)
			}
			_ = c.name
			c.seed(t, jobs, id)
			got := reconciliationAttemptCount(ctx, jobs, id, c.requestID)
			if got != c.want {
				t.Fatalf("reconciliationAttemptCount(...,%d)=%d want %d", c.requestID, got, c.want)
			}
		})
	}

	t.Run("missing job returns zero not panic", func(t *testing.T) {
		_, jobs := newTestService(t)
		if got := reconciliationAttemptCount(ctx, jobs, "does-not-exist", 1); got != 0 {
			t.Fatalf("missing job got %d want 0", got)
		}
	})

	t.Run("counts across interleaved events exactly", func(t *testing.T) {
		svc, jobs := newTestService(t)
		id, err := svc.Submit(ctx, doiRequestFor("wr_count_interleaved"))
		if err != nil {
			t.Fatal(err)
		}
		_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(99)})
		_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(99)})
		_ = jobs.RecordEvent(ctx, id, "delivery.reconciliation_attempt", map[string]any{"delivery_request_id": float64(100)})
		if got := reconciliationAttemptCount(ctx, jobs, id, 99); got != 2 {
			t.Fatalf("count for 99 = %d, want 2", got)
		}
		if got := reconciliationAttemptCount(ctx, jobs, id, 100); got != 1 {
			t.Fatalf("count for 100 = %d, want 1", got)
		}
		if got := reconciliationAttemptCount(ctx, jobs, id, 101); got != 0 {
			t.Fatalf("count for 101 = %d, want 0", got)
		}
	})
}

// TestReconcileConsumesRedundantPublicationAndItsQuarantineBytes covers the
// state that wedged a job: a journal row whose acquisition edge is already
// committed. processNext reads ANY prepared publication as unfinished work, so
// skipping the row (which recovery used to do) meant the job was passed over on
// every scheduler tick forever. Consuming it must also discard the quarantined
// copy, whose bytes the promoted artifact already holds — the component-stage
// sweep runs before this reconciliation, so an orphan left here would wait for
// the next daemon start, and a main-role file is never swept.
func TestReconcileConsumesRedundantPublicationAndItsQuarantineBytes(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Validate = passValidation()
	row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs, "wr_redundant_pub", "redundant-pub", "redundant-pub")
	if _, _, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
		TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)), SniffedMIME: "application/pdf",
	}); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if edge, err := jobs.HasPublicationEdge(ctx, row.ID, sha, job.PublicationRoleMain); err != nil || !edge {
		t.Fatalf("edge = %v, %v; want the acquisition committed", edge, err)
	}

	// A second journal row for the same job, digest and role, naming a
	// quarantine file that still exists: the shape a duplicate adoption leaves
	// behind once the edge is committed.
	qdir, err := svc.Artifacts.QuarantineDir(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	quarantined := filepath.Join(qdir, "redundant.pdf")
	if err := os.WriteFile(quarantined, body, 0o600); err != nil {
		t.Fatal(err)
	}
	stored, err := jobs.GetArtifact(ctx, sha)
	if err != nil || stored == nil {
		t.Fatalf("artifact metadata = %+v, %v", stored, err)
	}
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_redundant", JobID: row.ID, Role: job.PublicationRoleMain, SHA256: sha,
		QuarantinePath: quarantined, Artifact: *stored,
	}); err != nil {
		t.Fatal(err)
	}

	if err := svc.reconcilePreparedPublications(ctx, row.ID); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	prepared, err := jobs.PreparedPublications(ctx, row.ID)
	if err != nil || len(prepared) != 0 {
		t.Fatalf("prepared = %+v, %v; want none, so the scheduler can process the job", prepared, err)
	}
	if _, err := os.Stat(quarantined); !os.IsNotExist(err) {
		t.Fatalf("quarantine bytes remain after consumption: %v", err)
	}
	// The published copy and its metadata are what the edge owns; neither may
	// be collateral of the cleanup.
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("promoted artifact = %v; want it retained", err)
	}
	if art, err := jobs.GetArtifact(ctx, sha); err != nil || art == nil {
		t.Fatalf("artifact metadata after consumption = %+v, %v; want retained", art, err)
	}

	// A component publication stages its bytes in a whole component-stage_
	// directory, and SweepOrphanComponentStages only collects one that no
	// journal row claims — at the next daemon start. Consumption must take the
	// directory with it.
	supplement := []byte("%PDF-1.4\nsupplement\n%%EOF")
	supplementSHA := hex.EncodeToString(func() []byte { d := sha256.Sum256(supplement); return d[:] }())
	stageDir, err := svc.Artifacts.QuarantineDir("component-stage_redundant")
	if err != nil {
		t.Fatal(err)
	}
	supplementDest, err := svc.Artifacts.ArtifactPath(supplementSHA)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stageDir, "supplement.pdf")
	if err := os.WriteFile(staged, supplement, 0o600); err != nil {
		t.Fatal(err)
	}
	component := job.PublicationInput{
		ID: "publication_component_first", JobID: row.ID, Role: job.PublicationRoleSupplement,
		SHA256: supplementSHA, QuarantinePath: staged,
		Artifact: job.Artifact{
			SHA256: supplementSHA, SizeBytes: int64(len(supplement)), MIME: "application/pdf",
			PageCount: 1, Path: supplementDest, IdentityResult: "pass",
		},
	}
	if err := jobs.PreparePublication(ctx, component); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.FinalizePublication(ctx, component.ID, func() (job.PromotionResult, error) {
		path, created, promoteErr := svc.Artifacts.Promote(staged, supplementSHA)
		return job.PromotionResult{Path: path, Created: created}, promoteErr
	}); err != nil {
		t.Fatal(err)
	}
	// Re-stage the same bytes under the same role: the redundant component row.
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, supplement, 0o600); err != nil {
		t.Fatal(err)
	}
	redundant := component
	redundant.ID = "publication_component_redundant"
	if err := jobs.PreparePublication(ctx, redundant); err != nil {
		t.Fatal(err)
	}
	if err := svc.reconcilePreparedPublications(ctx, row.ID); err != nil {
		t.Fatalf("reconcile component: %v", err)
	}
	if prepared, err := jobs.PreparedPublications(ctx, row.ID); err != nil || len(prepared) != 0 {
		t.Fatalf("prepared after component consumption = %+v, %v; want none", prepared, err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("component stage directory remains after consumption: %v", err)
	}
	if edge, err := jobs.HasPublicationEdge(ctx, row.ID, supplementSHA, job.PublicationRoleSupplement); err != nil || !edge {
		t.Fatalf("supplement edge = %v, %v; want retained", edge, err)
	}
}

// TestReconcileRedundantPublicationPreservesSharedQuarantineOwnership proves
// that consuming one redundant journal row cannot remove bytes which another
// prepared publication still owns.
func TestReconcileRedundantPublicationPreservesSharedQuarantineOwnership(t *testing.T) {
	t.Run("exact path", func(t *testing.T) {
		ctx := context.Background()
		svc, jobs := newTestService(t)
		svc.Validate = passValidation()
		row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs,
			"wr_shared_path_edge", "shared-path-edge", "shared-path-edge")
		if _, _, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
			TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)), SniffedMIME: "application/pdf",
		}); err != nil {
			t.Fatalf("validate edge owner: %v", err)
		}
		stored, err := jobs.GetArtifact(ctx, sha)
		if err != nil || stored == nil {
			t.Fatalf("artifact metadata = %+v, %v", stored, err)
		}
		otherJob, err := svc.Submit(ctx, doiRequestFor("wr_shared_path_live"))
		if err != nil {
			t.Fatal(err)
		}
		qdir, err := svc.Artifacts.QuarantineDir("shared-publication-path")
		if err != nil {
			t.Fatal(err)
		}
		sharedPath := filepath.Join(qdir, "shared.pdf")
		if err := os.WriteFile(sharedPath, body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := jobs.PreparePublication(ctx, job.PublicationInput{
			ID: "publication_shared_path_live", JobID: otherJob, Role: job.PublicationRoleMain,
			SHA256: sha, QuarantinePath: sharedPath, Artifact: *stored,
		}); err != nil {
			t.Fatal(err)
		}
		if err := jobs.PreparePublication(ctx, job.PublicationInput{
			ID: "publication_shared_path_redundant", JobID: row.ID, Role: job.PublicationRoleMain,
			SHA256: sha, QuarantinePath: sharedPath, Artifact: *stored,
		}); err != nil {
			t.Fatal(err)
		}

		if err := svc.reconcilePreparedPublications(ctx, row.ID); err != nil {
			t.Fatalf("reconcile redundant publication: %v", err)
		}
		if got, err := os.ReadFile(sharedPath); err != nil || string(got) != string(body) {
			t.Fatalf("shared quarantine bytes = %q, %v; want intact", got, err)
		}
		if prepared, err := jobs.PreparedPublications(ctx, row.ID); err != nil || len(prepared) != 0 {
			t.Fatalf("redundant publication = %+v, %v; want consumed", prepared, err)
		}
		if prepared, err := jobs.PreparedPublications(ctx, otherJob); err != nil || len(prepared) != 1 {
			t.Fatalf("remaining publication = %+v, %v; want one durable owner", prepared, err)
		}
	})

	t.Run("component stage directory", func(t *testing.T) {
		ctx := context.Background()
		svc, jobs := newTestService(t)
		svc.Validate = passValidation()
		row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs,
			"wr_shared_stage_edge", "shared-stage-edge", "shared-stage-edge")
		if _, _, err := svc.validateCandidate(ctx, row, candidate, fetch.Result{
			TempPath: tempPath, SHA256: sha, SizeBytes: int64(len(body)), SniffedMIME: "application/pdf",
		}); err != nil {
			t.Fatalf("validate edge owner: %v", err)
		}
		stored, err := jobs.GetArtifact(ctx, sha)
		if err != nil || stored == nil {
			t.Fatalf("artifact metadata = %+v, %v", stored, err)
		}
		otherJob, err := svc.Submit(ctx, doiRequestFor("wr_shared_stage_live"))
		if err != nil {
			t.Fatal(err)
		}
		stageDir, err := svc.Artifacts.QuarantineDir("component-stage_shared")
		if err != nil {
			t.Fatal(err)
		}
		redundantPath := filepath.Join(stageDir, "main.pdf")
		if err := os.WriteFile(redundantPath, body, 0o600); err != nil {
			t.Fatal(err)
		}
		componentBody := []byte("%PDF-1.4\nshared component\n%%EOF")
		componentSum := sha256.Sum256(componentBody)
		componentSHA := hex.EncodeToString(componentSum[:])
		componentPath := filepath.Join(stageDir, "supplement.pdf")
		if err := os.WriteFile(componentPath, componentBody, 0o600); err != nil {
			t.Fatal(err)
		}
		componentDest, err := svc.Artifacts.ArtifactPath(componentSHA)
		if err != nil {
			t.Fatal(err)
		}
		if err := jobs.PreparePublication(ctx, job.PublicationInput{
			ID: "publication_shared_stage_live", JobID: otherJob, Role: job.PublicationRoleSupplement,
			SHA256: componentSHA, QuarantinePath: componentPath,
			Artifact: job.Artifact{
				SHA256: componentSHA, SizeBytes: int64(len(componentBody)), MIME: "application/pdf",
				PageCount: 1, Path: componentDest, IdentityResult: "pass",
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := jobs.PreparePublication(ctx, job.PublicationInput{
			ID: "publication_shared_stage_redundant", JobID: row.ID, Role: job.PublicationRoleMain,
			SHA256: sha, QuarantinePath: redundantPath, Artifact: *stored,
		}); err != nil {
			t.Fatal(err)
		}

		if err := svc.reconcilePreparedPublications(ctx, row.ID); err != nil {
			t.Fatalf("reconcile redundant stage publication: %v", err)
		}
		if got, err := os.ReadFile(componentPath); err != nil || string(got) != string(componentBody) {
			t.Fatalf("shared component bytes = %q, %v; want intact", got, err)
		}
		if prepared, err := jobs.PreparedPublications(ctx, row.ID); err != nil || len(prepared) != 0 {
			t.Fatalf("redundant publication = %+v, %v; want consumed", prepared, err)
		}
		if prepared, err := jobs.PreparedPublications(ctx, otherJob); err != nil || len(prepared) != 1 {
			t.Fatalf("remaining publication = %+v, %v; want one durable owner", prepared, err)
		}
	})
}

// A browser OA hint keeps the open-access route alive only until the OA route
// itself reports no entitlement: the later of the two events decides.
func TestOpenAccessRouteRemainsFollowsHintAndFallbackOrder(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id, err := svc.Submit(ctx, doiRequest("wr_oa_route_remains"))
	if err != nil {
		t.Fatal(err)
	}
	remains := func(want bool, why string) {
		t.Helper()
		got, err := svc.OpenAccessRouteRemains(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s: OpenAccessRouteRemains = %t, want %t", why, got, want)
		}
	}
	record := func(kind string) {
		t.Helper()
		if err := jobs.RecordEvent(ctx, id, kind, map[string]any{}); err != nil {
			t.Fatal(err)
		}
	}
	remains(false, "no hint, no candidates")
	record(oaBrowserHintEventKind)
	remains(true, "hint with no fallback")
	record(oaHandoffFallbackEventKind)
	remains(false, "fallback after the hint spent the OA route")
	record(oaBrowserHintEventKind)
	remains(true, "a fresh hint after the fallback")
}

// oaRouteRun drives one delegated job with a library through its open-access
// browser routes, as the bridge would.
type oaRouteRun struct {
	t    *testing.T
	svc  *Service
	jobs *job.Store
	id   string
}

func newOARouteRun(t *testing.T) *oaRouteRun {
	t.Helper()
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = config.ModeDelegated
	svc.Config.Browser.OpenURLBase = "https://openurl.example.edu/resolve"
	svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
		return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid, HTTPStatus: 403, Msg: "forbidden"}
	}
	svc.Validate = passValidation()
	id, err := svc.Submit(context.Background(), doiRequest("wr_oa_untried_routes"))
	if err != nil {
		t.Fatal(err)
	}
	return &oaRouteRun{t: t, svc: svc, jobs: jobs, id: id}
}

// list adds a source that names one open-access address. A resolver may only
// return candidates under its own name, so each source is its own resolver.
func (r *oaRouteRun) list(source, url string, direct bool) {
	r.svc.Resolvers = append(r.svc.Resolvers, ResolverEntry{
		Adapter: &fakeResolver{name: source, cands: []resolver.Candidate{{
			Source: source, URL: url, Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen,
			ReuseLicense: "unknown", Direct: direct, IdentityConfidence: 1,
		}}},
		Policy: config.Source{Enabled: true},
	})
}

func (r *oaRouteRun) process() *job.Row {
	r.t.Helper()
	ctx := context.Background()
	row, err := r.jobs.Get(ctx, r.id)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.svc.Process(ctx, row); err != nil {
		r.t.Fatal(err)
	}
	if row, err = r.jobs.Get(ctx, r.id); err != nil {
		r.t.Fatal(err)
	}
	return row
}

func (r *oaRouteRun) parkedOn(row *job.Row, want string) job.HumanAction {
	r.t.Helper()
	open := handoffActionsForJob(r.t, r.jobs, r.id)
	if row.State != job.StateAwaitingHuman || len(open) != 1 || open[0].Detail != OABrowserHandoffActionDetail(want) {
		r.t.Fatalf("state %s, handoffs %+v; want one open-access handoff to %s", row.State, open, want)
	}
	return open[0]
}

func (r *oaRouteRun) leave() {
	r.t.Helper()
	ctx := context.Background()
	for _, action := range handoffActionsForJob(r.t, r.jobs, r.id) {
		if err := r.jobs.ResolveHumanAction(ctx, action.ID, "resolved"); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := r.jobs.Transition(ctx, r.id, job.StateAwaitingHuman, job.StateResolving, map[string]any{"reason": "no_entitlement_rediscovery"}); err != nil {
		r.t.Fatal(err)
	}
}

// refuseBoth fails the open-access handoff, then the library that follows it.
func (r *oaRouteRun) refuseBoth(action job.HumanAction) {
	r.t.Helper()
	ctx := context.Background()
	if changed, err := r.jobs.AdvanceBlockedHandoff(ctx, action, InstitutionalOpenURLHandoffDetail, "ui_changed", ""); err != nil || !changed {
		r.t.Fatalf("library fallback = %v, %v", changed, err)
	}
	if err := r.jobs.RecordNoEntitlementRequeue(ctx, r.id, "no_entitlement"); err != nil {
		r.t.Fatal(err)
	}
	r.leave()
}

func (r *oaRouteRun) settled(row *job.Row) {
	r.t.Helper()
	open, err := r.jobs.ListOpenHumanActionsForJobs(context.Background(), []string{r.id})
	if err != nil {
		r.t.Fatal(err)
	}
	if row.State != job.StateUnavailable || row.TerminalReason != string(job.TerminalReasonNoEntitlement) || len(open) != 0 {
		r.t.Fatalf("job = %s/%q, open actions %+v; want unavailable/no_entitlement with none", row.State, row.TerminalReason, open)
	}
}

// An open-access address the browser already tried is not parked on again,
// whichever source lists it, while a distinct address still gets its one turn.
// An explicit retry gives the tried address back.
func TestRediscoveryParksOnlyOnUntriedOpenAccessRoutes(t *testing.T) {
	const tried, other = "https://repository.example.org/tried", "https://repository.example.org/other"
	for _, tc := range []struct {
		name string
		late string // the address a source first lists after the refusals
		want string // the one address left to park on
	}{
		{name: "one address from several sources"},
		{name: "the tried address from a new source", late: tried},
		{name: "a distinct address", late: other, want: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			run := newOARouteRun(t)
			run.list("source-a", tried, false)
			run.list("source-b", tried, false)
			run.list("source-c", tried, true)

			run.refuseBoth(run.parkedOn(run.process(), tried))
			if tc.late != "" {
				run.list("source-d", tc.late, false)
			}

			row := run.process()
			if tc.want != "" {
				run.parkedOn(row, tc.want)
				if remains, err := run.svc.SpendOpenAccessRoute(ctx, run.id, tc.want, "ui_changed"); err != nil || remains {
					t.Fatalf("a route remains after the last one failed: %v, %v", remains, err)
				}
				run.leave()
				row = run.process()
			}
			run.settled(row)

			if err := run.jobs.Retry(ctx, run.id); err != nil {
				t.Fatal(err)
			}
			run.parkedOn(run.process(), tried)
		})
	}
}

// A source that signs its links lists a new address on every pass. The first
// rediscovery may use one, but the addresses that later passes find must not
// keep the job moving between the browser and rediscovery without an end. An
// explicit retry offers an address that this limit withheld.
func TestRediscoveryEndsWhenOpenAccessAddressesRotate(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct=%t", direct), func(t *testing.T) {
			ctx := context.Background()
			run := newOARouteRun(t)
			address := func(source string, pass int) string {
				return fmt.Sprintf("https://repository.example.org/%s?signature=%d", source, pass)
			}
			pass := 0
			process := func() *job.Row {
				t.Helper()
				pass++
				run.svc.Resolvers = nil
				for _, source := range []string{"source-a", "source-b"} {
					run.list(source, address(source, pass), direct)
				}
				return run.process()
			}

			run.refuseBoth(run.parkedOn(process(), address("source-a", 1)))
			run.parkedOn(process(), address("source-a", 2))
			if remains, err := run.svc.SpendOpenAccessRoute(ctx, run.id, address("source-a", 2), "download_not_pdf"); err != nil || !remains {
				t.Fatalf("the other listed route does not remain: %v, %v", remains, err)
			}
			run.leave()
			run.settled(process())

			if err := run.jobs.Retry(ctx, run.id); err != nil {
				t.Fatal(err)
			}
			run.parkedOn(run.process(), address("source-a", 3))
		})
	}
}
