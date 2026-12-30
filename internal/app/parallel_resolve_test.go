// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/resolver"
	"papio/internal/syspause"
	"papio/internal/work"
)

type controlledResolver struct {
	name string
	read func(context.Context, work.Work) ([]resolver.Candidate, error)
}

func (r controlledResolver) Name() string { return r.name }
func (r controlledResolver) Resolve(ctx context.Context, w work.Work) ([]resolver.Candidate, error) {
	return r.read(ctx, w)
}

func assertResolveAttempts(t *testing.T, jobs *job.Store, id string, want int, outcome string) {
	t.Helper()
	var attempts, settled int
	if err := jobs.S.DB().QueryRowContext(t.Context(), `SELECT COUNT(*),
		COUNT(CASE WHEN ended_at IS NOT NULL AND outcome = ? THEN 1 END)
		FROM attempts WHERE job_id = ? AND stage = 'resolve'`, outcome, id).Scan(&attempts, &settled); err != nil {
		t.Fatal(err)
	}
	if attempts != want || settled != want {
		t.Fatalf("%s: %d attempts, %d settled as %s, want %d", id, attempts, settled, outcome, want)
	}
}

func parallelRow(t *testing.T, svc *Service, request string) *job.Row {
	t.Helper()
	id, err := svc.Submit(t.Context(), doiRequestFor(request))
	if err != nil {
		t.Fatal(err)
	}
	row, err := svc.Jobs.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

type readCall struct {
	source  string
	doi     string
	release chan struct{}
}

// Every adapter reports its start and waits for an explicit release. The
// timeout bounds a broken implementation; elapsed time proves nothing.
func controlledSources(svc *Service) <-chan readCall {
	started := make(chan readCall, 6)
	for _, name := range []string{"one", "two", "three"} {
		adapter := controlledResolver{name, func(ctx context.Context, w work.Work) ([]resolver.Candidate, error) {
			call := readCall{name, w.DOI, make(chan struct{})}
			started <- call
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-call.release:
			}
			resolver.ReportVenue(ctx, work.Venue{Container: "Journal " + name})
			return []resolver.Candidate{pauseCandidate(name, name+".pdf", 1)}, nil
		}}
		svc.Resolvers = append(svc.Resolvers, ResolverEntry{Adapter: adapter, Policy: config.Source{Enabled: true}})
	}
	return started
}

type readPass struct {
	cancel context.CancelFunc
	done   chan struct{}
	cands  []resolver.Candidate
	plan   retryPlan
	err    error
}

func startReadPass(t *testing.T, svc *Service, row *job.Row) *readPass {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	p := &readPass{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.cands, p.err = svc.resolveSources(ctx, row, &p.plan)
	}()
	t.Cleanup(func() { cancel(); <-p.done })
	return p
}

func (p *readPass) next(t *testing.T, started <-chan readCall, row *job.Row) readCall {
	t.Helper()
	select {
	case call := <-started:
		if call.doi != row.Work.DOI {
			t.Fatalf("%s started on %s, want %s", call.source, call.doi, row.Work.DOI)
		}
		return call
	case <-p.done:
		t.Fatalf("pass stopped before expected read: %v", p.err)
		return readCall{}
	}
}

func TestParallelResolveProgressAndOrder(t *testing.T) {
	svc, jobs := newTestService(t)
	started := controlledSources(svc)
	a := parallelRow(t, svc, "wr_parallel_a")
	b := parallelRow(t, svc, "wr_parallel_b")
	b.Policy.SourcesDeny = []string{"two"}
	first := startReadPass(t, svc, a)
	one, two := first.next(t, started, a), first.next(t, started, a)
	if one.source == "two" {
		one, two = two, one
	}
	if one.source != "one" || two.source != "two" {
		t.Fatalf("first reads = %s and %s", one.source, two.source)
	}
	// A holds both slots. B must skip the busy source and run three,
	// rather than starting another read of one or waiting behind it.
	second := startReadPass(t, svc, b)
	other := second.next(t, started, b)
	if other.source != "three" {
		t.Fatalf("second job started %s while first job holds one and two", other.source)
	}
	close(other.release)
	close(two.release)
	three := first.next(t, started, a)
	if three.source != "three" {
		t.Fatalf("next source = %s", three.source)
	}
	close(three.release)
	close(one.release)
	last := second.next(t, started, b)
	if last.source != "one" {
		t.Fatalf("last source = %s", last.source)
	}
	close(last.release)
	for p, row := range map[*readPass]*job.Row{first: a, second: b} {
		<-p.done
		want := []string{"one", "two", "three"}
		if row == b {
			want = []string{"one", "three"}
		}
		if p.err != nil || len(p.cands) != len(want) || p.plan.sourcesCalled != len(want) {
			t.Fatalf("%s: candidates=%v plan=%+v err=%v", row.ID, p.cands, p.plan, p.err)
		}
		for i, source := range want {
			if p.cands[i].Source != source {
				t.Fatalf("candidate %d from %s, want %s", i, p.cands[i].Source, source)
			}
		}
		var source string
		if err := jobs.S.DB().QueryRowContext(t.Context(), `SELECT source FROM work_request_venues WHERE work_request_id = ?`, row.WorkRequestID).Scan(&source); err != nil || source != "one" {
			t.Fatalf("venue source = %q, %v; want one", source, err)
		}
		assertResolveAttempts(t, jobs, row.ID, len(want), "success")
	}
}

func TestParallelResolveCancellation(t *testing.T) {
	svc, jobs := newTestService(t)
	started := controlledSources(svc)
	a := parallelRow(t, svc, "wr_parallel_cancel")
	b := parallelRow(t, svc, "wr_parallel_wait")
	first := startReadPass(t, svc, a)
	first.next(t, started, a)
	first.next(t, started, a)
	// B has one active adapter and needs two sources that A still holds.
	second := startReadPass(t, svc, b)
	second.next(t, started, b)
	second.cancel()
	<-second.done
	if !errors.Is(second.err, context.Canceled) {
		t.Fatalf("waiting job: %v", second.err)
	}
	assertResolveAttempts(t, jobs, b.ID, 1, "cancelled")
	first.cancel()
	<-first.done
	if !errors.Is(first.err, context.Canceled) {
		t.Fatalf("active job: %v", first.err)
	}
	assertResolveAttempts(t, jobs, a.ID, 2, "cancelled")
}

func TestParallelResolveCancelledDuringPauseCheck(t *testing.T) {
	svc, jobs := newTestService(t)
	row := parallelRow(t, svc, "wr_cancel_during_check")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	adapter := &fakeResolver{name: "fixture"}
	svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
	// Interrupt the final pause read, after budget admission has begun.
	admitting := false
	svc.Budgets = budget.New(jobs.S, budget.WithNow(func() time.Time {
		admitting = true
		return time.Now()
	}))
	svc.Pause = syspause.New(jobs)
	svc.Pause.Now = func() time.Time {
		if admitting {
			cancel()
		}
		return time.Now()
	}
	_, err := svc.resolveSources(ctx, row, &retryPlan{})
	if !errors.Is(err, context.Canceled) || adapter.calls != 0 {
		t.Fatalf("adapter calls=%d, err=%v; want cancellation before the request", adapter.calls, err)
	}
	assertResolveAttempts(t, jobs, row.ID, 1, "cancelled")
}

func TestParallelResolvePreservesRetryAfterOnAbort(t *testing.T) {
	for _, fault := range []string{"cancel", "finish"} {
		t.Run(fault, func(t *testing.T) {
			svc, jobs := newTestService(t)
			svc.Budgets = budget.New(jobs.S)
			row := parallelRow(t, svc, "wr_retry_after_abort")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if fault == "finish" {
				if _, err := jobs.S.DB().ExecContext(ctx, `CREATE TRIGGER refuse_retry_finish BEFORE UPDATE ON attempts
					WHEN NEW.outcome = 'retryable' BEGIN SELECT RAISE(ABORT, 'refused retry outcome'); END`); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			adapter := controlledResolver{"fixture", func(context.Context, work.Work) ([]resolver.Candidate, error) {
				calls++
				if fault == "cancel" {
					cancel()
				}
				return nil, &resolver.TemporaryError{Err: errors.New("429"), RetryAfter: time.Hour}
			}}
			svc.Resolvers = []ResolverEntry{{Adapter: adapter, Policy: config.Source{Enabled: true}}}
			if _, err := svc.resolveSources(ctx, row, &retryPlan{}); err == nil {
				t.Fatal("first pass did not report the interruption")
			}
			next := startReadPass(t, svc, parallelRow(t, svc, "wr_after_abort"))
			<-next.done
			if next.err != nil || calls != 1 || next.plan.closedSourceGates != 1 {
				t.Fatalf("next paper: calls=%d plan=%+v err=%v; want the original Retry-After gate", calls, next.plan, next.err)
			}
		})
	}
}

func TestParallelResolveGatesAndCredentialFallback(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := t.Context()
	svc.Budgets = budget.New(jobs.S)
	keyed := config.Source{Enabled: true, APIKey: "fixture-key"}
	if err := svc.Budgets.Defer(ctx, budget.QuotaSourceName(config.SourceOpenAlex), keyed, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var calls int
	adapter := controlledResolver{config.SourceOpenAlex, func(ctx context.Context, _ work.Work) ([]resolver.Candidate, error) {
		calls++
		if !resolver.AnonymousCredentials(ctx) {
			t.Error("admission fell back but adapter retained credentials")
		}
		return nil, &resolver.TemporaryError{Err: errors.New("offline"), RetryAfter: time.Minute}
	}}
	wireGate := &fakeResolver{name: "other", err: &budget.ErrDeferred{Until: time.Now().Add(time.Hour)}}
	svc.Resolvers = []ResolverEntry{
		{Adapter: adapter, Policy: keyed},
		{Adapter: adapter, Policy: keyed},
		{Adapter: wireGate, Policy: config.Source{Enabled: true}},
	}
	row := parallelRow(t, svc, "wr_parallel_gate")
	_, plan, err := svc.resolve(ctx, row)
	if err != nil || calls != 1 || wireGate.calls != 1 || plan.sourcesCalled != 1 || plan.temporaryResolvers != 1 || plan.closedSourceGates != 2 {
		t.Fatalf("adapter calls=%d/%d plan=%+v err=%v", calls, wireGate.calls, plan, err)
	}
	snapshot, err := svc.Budgets.Snapshot(ctx, config.SourceOpenAlex, config.Source{Enabled: true})
	if err != nil || snapshot.RequestsInWindow != 1 || snapshot.NextAllowedAt == nil || !snapshot.NextAllowedAt.Equal(plan.temporary()) {
		t.Fatalf("anonymous budget=%+v err=%v, retry at %v", snapshot, err, plan.temporary())
	}
}
