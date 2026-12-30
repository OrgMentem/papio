// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/syspause"
	"papio/internal/work"
)

func pauseRequest(id string) protocol.WorkRequest {
	return protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: id,
		Identifiers: &protocol.Identifiers{DOI: "10.1002/example"}, Title: "Example", Authors: []string{"A"}, Year: 2024,
	}
}

func pauseCandidate(name, file string, confidence float64) resolver.Candidate {
	return resolver.Candidate{
		Source: name, URL: "https://example.test/" + file, Version: resolver.VersionPublished, AccessBasis: resolver.AccessOpen,
		ReuseLicense: "unknown", Direct: true, IdentityConfidence: confidence,
	}
}

// resumeAndProcess releases the paused lease the way the scheduler does, then
// lifts the pause and runs the job again.
func resumeAndProcess(t *testing.T, svc *Service, jobs *job.Store, id string) *job.Row {
	t.Helper()
	ctx := context.Background()
	if err := jobs.Release(ctx, id, "w"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Pause.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.ClaimNext(ctx, "w", time.Minute)
	if err != nil || row == nil || row.ID != id {
		t.Fatalf("claim after resume = %+v, %v", row, err)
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

// pausingResolver pauses acquisition while its own request is running.
type pausingResolver struct {
	*fakeResolver
	gate *syspause.Gate
}

func (r pausingResolver) Resolve(ctx context.Context, requested work.Work) ([]resolver.Candidate, error) {
	if r.calls == 0 {
		if _, err := r.gate.Pause(ctx, ""); err != nil {
			return nil, err
		}
	}
	return r.fakeResolver.Resolve(ctx, requested)
}

func TestPauseStopsResolvingBeforeTheNextSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc, jobs := newTestService(t)
	svc.Config.Sources["third"] = config.Source{Enabled: true}
	svc.Pause = syspause.New(jobs)
	secondStarted, paused := make(chan struct{}), make(chan struct{})
	first := &fakeResolver{name: "fixture"}
	second := &fakeResolver{name: "second"}
	third := &fakeResolver{name: "third", cands: []resolver.Candidate{pauseCandidate("third", "p.pdf", 1)}}
	svc.Resolvers = []ResolverEntry{
		{Adapter: controlledResolver{first.name, func(ctx context.Context, w work.Work) ([]resolver.Candidate, error) {
			if first.calls == 0 {
				select {
				case <-secondStarted:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if _, err := svc.Pause.Pause(ctx, ""); err != nil {
					return nil, err
				}
				close(paused)
			}
			return first.Resolve(ctx, w)
		}}, Policy: config.Source{Enabled: true}},
		{Adapter: controlledResolver{second.name, func(ctx context.Context, w work.Work) ([]resolver.Candidate, error) {
			if second.calls == 0 {
				close(secondStarted)
				select {
				case <-paused:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return second.Resolve(ctx, w)
		}}, Policy: config.Source{Enabled: true}},
		{Adapter: third, Policy: config.Source{Enabled: true}},
	}
	fetches := 0
	svc.Fetch, svc.Validate = fakeDownload(&fetches), passValidation()
	id, err := svc.Submit(ctx, pauseRequest("wr_pause_resolve"))
	if err != nil {
		t.Fatal(err)
	}
	row, _ := jobs.ClaimNext(ctx, "w", time.Minute)
	if err := svc.Process(ctx, row); !errors.Is(err, syspause.ErrPaused) {
		t.Fatalf("Process = %v, want ErrPaused", err)
	}
	got, _ := jobs.Get(ctx, id)
	if got.State != job.StateResolving || first.calls != 1 || second.calls != 1 || third.calls != 0 || fetches != 0 {
		t.Fatalf("paused job state=%s calls=%d/%d/%d fetches=%d", got.State, first.calls, second.calls, third.calls, fetches)
	}
	if actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{id}); err != nil || len(actions) != 0 {
		t.Fatalf("a pause opened human work: %+v, %v", actions, err)
	}
	assertResolveAttempts(t, jobs, id, 2, "success")
	if got := resumeAndProcess(t, svc, jobs, id); got.State != job.StateReady || fetches != 1 {
		t.Fatalf("after resume state=%s fetches=%d", got.State, fetches)
	}
}

func TestPauseStopsBetweenTypedSiblingLookups(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Pause = syspause.New(jobs)
	svc.Budgets = budget.New(jobs.S)
	svc.Enricher = &fakeRelations{siblings: []string{"10.1234/first", "10.1234/second"}}
	first := &fakeResolver{name: "fixture"}
	second := &fakeResolver{name: "other"}
	policy := config.Source{Enabled: true}
	svc.Resolvers = []ResolverEntry{
		{Adapter: pausingResolver{first, svc.Pause}, Policy: policy},
		{Adapter: second, Policy: policy},
	}
	row := parallelRow(t, svc, "wr_pause_siblings")
	_, _, err := svc.typedSiblings(t.Context(), row)
	if !errors.Is(err, syspause.ErrPaused) || first.calls != 1 || second.calls != 0 {
		t.Fatalf("calls=%d/%d err=%v; want pause after the first sibling", first.calls, second.calls, err)
	}
	snapshot, err := svc.Budgets.Snapshot(t.Context(), first.name, policy)
	if err != nil || snapshot.RequestsInWindow != 1 {
		t.Fatalf("first source budget=%+v err=%v; want one lookup", snapshot, err)
	}
	var open int
	if err := jobs.S.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attempts WHERE job_id = ? AND ended_at IS NULL`, row.ID).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open attempts=%d err=%v", open, err)
	}
}

func TestCancelledTypedSiblingSettlesLastLookup(t *testing.T) {
	svc, jobs := newTestService(t)
	svc.Enricher = &fakeRelations{siblings: []string{"10.1234/last"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	adapter := controlledResolver{"fixture", func(context.Context, work.Work) ([]resolver.Candidate, error) {
		cancel()
		return []resolver.Candidate{pauseCandidate("fixture", "last.pdf", 1)}, nil
	}}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	row := parallelRow(t, svc, "wr_cancel_last_sibling")
	cands, _, err := svc.typedSiblings(ctx, row)
	if !errors.Is(err, context.Canceled) || len(cands) != 0 {
		t.Fatalf("candidates=%v err=%v; want cancellation", cands, err)
	}
	assertResolveAttempts(t, jobs, row.ID, 2, "success")
}

// A wrong first PDF is only a verdict once every other candidate was tried. A
// pause in between must not turn it into a review, and must not lose it either.
func TestPauseStopsFetchingWithoutAVerdict(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Pause = syspause.New(jobs)
	svc.Resolvers = []ResolverEntry{{Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{
		pauseCandidate("fixture", "one.pdf", 1), pauseCandidate("fixture", "two.pdf", .9),
	}}, Policy: config.Source{Enabled: true}}}
	fetches, validations := 0, 0
	download := fakeDownload(&fetches)
	var urls []string
	svc.Fetch = func(ctx context.Context, c resolver.Candidate, path string) (fetch.Result, error) {
		urls = append(urls, c.URL)
		return download(ctx, c, path)
	}
	svc.Validate = func(ctx context.Context, _ string, _ string, _ work.Work) (pdf.ValidationReport, error) {
		validations++
		if validations == 1 {
			if _, err := svc.Pause.Pause(ctx, ""); err != nil {
				return pdf.ValidationReport{}, err
			}
		}
		// The candidate ranked first is the wrong paper, on every pass.
		decision := pdf.IdentityReject
		if urls[len(urls)-1] != urls[0] {
			decision = pdf.IdentityPass
		}
		return pdf.ValidationReport{
			Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 1},
			Text: pdf.TextReport{Chars: 1500}, Identity: pdf.IdentityDecision{Result: decision},
		}, nil
	}
	id, err := svc.Submit(ctx, pauseRequest("wr_pause_fetch"))
	if err != nil {
		t.Fatal(err)
	}
	row, _ := jobs.ClaimNext(ctx, "w", time.Minute)
	if err := svc.Process(ctx, row); !errors.Is(err, syspause.ErrPaused) {
		t.Fatalf("Process = %v, want ErrPaused", err)
	}
	got, _ := jobs.Get(ctx, id)
	if got.State != job.StateFetching || fetches != 1 {
		t.Fatalf("paused job state=%s fetches=%d", got.State, fetches)
	}
	if actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{id}); err != nil || len(actions) != 0 {
		t.Fatalf("a pause opened human work: %+v, %v", actions, err)
	}
	if got := resumeAndProcess(t, svc, jobs, id); got.State != job.StateReady {
		t.Fatalf("after resume state=%s urls=%v", got.State, urls)
	}
}

func TestPauseStopsBeforeTheExhaustedRoutes(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Pause = syspause.New(jobs)
	svc.Resolvers = []ResolverEntry{{Adapter: pausingResolver{&fakeResolver{name: "fixture"}, svc.Pause}, Policy: config.Source{Enabled: true}}}
	fetches := 0
	svc.Fetch, svc.Validate = fakeDownload(&fetches), passValidation()
	id, err := svc.Submit(ctx, pauseRequest("wr_pause_exhausted"))
	if err != nil {
		t.Fatal(err)
	}
	row, _ := jobs.ClaimNext(ctx, "w", time.Minute)
	if err := svc.Process(ctx, row); !errors.Is(err, syspause.ErrPaused) {
		t.Fatalf("Process = %v, want ErrPaused", err)
	}
	if got, _ := jobs.Get(ctx, id); got.State != job.StateResolving {
		t.Fatalf("a paused job settled as %s (%s)", got.State, got.TerminalReason)
	}
	if got := resumeAndProcess(t, svc, jobs, id); got.State != job.StateUnavailable {
		t.Fatalf("after resume state=%s", got.State)
	}
}

func TestPauseHoldsImportRetries(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Config.Zotio.AutoImport = true
	importer := &fakeAutoImporter{err: errors.New("transient outage")}
	svc.AutoImporter = importer
	svc.Pause = syspause.New(jobs)
	readyPipeline(svc)
	if _, err := svc.Submit(ctx, doiRequest("wr_pause_import")); err != nil {
		t.Fatal(err)
	}
	row, _ := jobs.ClaimNext(ctx, "w", time.Minute)
	if err := svc.Process(ctx, row); err != nil {
		t.Fatal(err)
	}
	pastImportBackoff(svc)
	inline := importer.calls
	if _, err := svc.Pause.Pause(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.retryPendingImports(ctx); err != nil || importer.calls != inline {
		t.Fatalf("paused import pass: err=%v calls=%d, want %d", err, importer.calls, inline)
	}
	if _, err := svc.Pause.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.retryPendingImports(ctx); err != nil || importer.calls != inline+1 {
		t.Fatalf("resumed import pass: err=%v calls=%d, want %d", err, importer.calls, inline+1)
	}
}
