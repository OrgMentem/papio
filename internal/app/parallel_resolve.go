// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"papio/internal/job"
	"papio/internal/resolver"
	"papio/internal/syspause"
	"papio/internal/work"
)

// Each paper has two readers. Across papers, keep a source exclusive from
// admission through its retry write, so the next reader sees any new gate.
// The scheduler already bounds the number of papers in flight.
type resolverReadGate struct {
	mu      sync.Mutex
	busy    map[string]bool
	changed chan struct{}
}

type resolverRead struct {
	entry   *ResolverEntry
	name    string
	started bool // guarded by resolverReadGate.mu

	// One reader owns these until both readers have joined.
	venue      work.Venue
	candidates []resolver.Candidate
	plan       retryPlan
}

// claim skips busy sources rather than making both readers wait behind
// another paper. Only wait when every remaining source is busy.
func (g *resolverReadGate) claim(reads []resolverRead) (*resolverRead, <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	pending := false
	for i := range reads {
		r := &reads[i]
		if r.started {
			continue
		}
		if g.busy[r.name] {
			pending = true
			continue
		}
		if g.busy == nil {
			g.busy = make(map[string]bool)
		}
		g.busy[r.name], r.started = true, true
		return r, nil
	}
	if !pending {
		return nil, nil
	}
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return nil, g.changed
}

func (g *resolverReadGate) release(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.busy, name)
	if len(g.busy) == 0 {
		g.busy = nil
	}
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

func (s *Service) resolveSources(ctx context.Context, row *job.Row, plan *retryPlan) ([]resolver.Candidate, error) {
	reads := make([]resolverRead, 0, len(s.Resolvers))
	for i := range s.Resolvers {
		entry := &s.Resolvers[i]
		if entry.Adapter == nil || !entry.Policy.Enabled {
			continue
		}
		if name := entry.Adapter.Name(); row.Policy.SourceAllowed(name) {
			reads = append(reads, resolverRead{entry: entry, name: name})
		}
	}
	if len(reads) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, s.Pause.Check(ctx)
	}

	readCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	run := func() error {
		for readCtx.Err() == nil {
			if err := s.Pause.Check(readCtx); err != nil {
				return err
			}
			r, changed := s.resolverReads.claim(reads)
			if changed != nil {
				select {
				case <-changed:
				case <-readCtx.Done():
				}
				continue
			}
			if r == nil {
				break
			}
			err := s.readSource(readCtx, row, r)
			if err != nil && !errors.Is(err, syspause.ErrPaused) {
				cancel(err) // storage failure: interrupt the other reader, then join it
			}
			s.resolverReads.release(r.name)
			if err != nil {
				return err
			}
		}
		return nil
	}
	var wg sync.WaitGroup
	var otherErr error
	if len(reads) > 1 {
		wg.Go(func() { otherErr = run() })
	}
	err := run()
	wg.Wait()

	// Completion order must not decide a venue tie or candidate precedence.
	var all []resolver.Candidate
	for i := range reads {
		r := &reads[i]
		plan.merge(r.plan)
		s.recordVenue(ctx, row, r.name, r.venue)
		if all == nil {
			all = r.candidates
		} else {
			all = append(all, r.candidates...)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if cause := context.Cause(readCtx); cause != nil {
		return nil, cause
	}
	if err != nil {
		return nil, err
	}
	return all, otherErr
}

func (s *Service) readSource(ctx context.Context, row *job.Row, r *resolverRead) error {
	entry, name := r.entry, r.name
	attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", name)
	if err != nil {
		return err
	}
	// Cancellation can race admission, an adapter returning success, or the
	// final UPDATE. Once started, every attempt still needs an outcome.
	settle := context.WithoutCancel(ctx)
	chosen := entry.Policy
	if s.Budgets != nil {
		chosen, err = s.Budgets.AcquireAny(ctx, name, acquirePolicies(name, entry.Policy), entry.EstimatedCost)
	}
	if ctx.Err() != nil {
		s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
		return ctx.Err()
	}
	if err != nil {
		if finishErr := s.Jobs.FinishAttempt(settle, attempt, "budget_blocked", 0, safeType(err)); finishErr != nil {
			return finishErr
		}
		if r.plan.observeBudgetRefusal(err) {
			return nil
		}
		return err
	}
	if err := s.checkResolverAttempt(ctx, attempt); err != nil {
		return err
	}
	r.plan.observeSourceCalled()
	callCtx := anonymousIfFallback(ctx, entry.Policy, chosen)
	cands, err := entry.Adapter.Resolve(resolver.WithVenueSink(callCtx, &r.venue), row.Work)
	if ctx.Err() != nil {
		s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
		// A server's Retry-After still binds the next paper if this pass
		// stops as the response arrives. A cancelled request alone does not.
		if delay, temporary := resolver.Temporary(err); temporary && delay > 0 && s.Budgets != nil {
			retry := r.plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
			if deferErr := s.Budgets.Defer(settle, name, chosen, retry); deferErr != nil {
				return deferErr
			}
		}
		return ctx.Err()
	}
	if err != nil {
		if r.plan.observeWireRefusal(err) {
			return s.Jobs.FinishAttempt(settle, attempt, "budget_blocked", 0, safeType(err))
		}
		delay, temporary := resolver.Temporary(err)
		if !temporary {
			return s.Jobs.FinishAttempt(settle, attempt, "failed", 0, safeType(err))
		}
		retry := r.plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
		// Neither write may suppress the other: another paper can claim
		// this source as soon as we return, even on an attempt-store fault.
		finishErr := s.Jobs.FinishAttempt(settle, attempt, "retryable", 0, safeType(err))
		if s.Budgets == nil {
			return finishErr
		}
		return errors.Join(finishErr, s.Budgets.Defer(settle, name, chosen, retry))
	}
	for _, c := range cands {
		if c.Source == "" {
			c.Source = name
		}
		if c.Source == name && resolver.ValidateCandidate(c) == nil && !conflicts(row.Work, c.ResolvedWork) {
			r.candidates = append(r.candidates, c)
		}
	}
	return s.Jobs.FinishAttempt(settle, attempt, "success", 0, fmt.Sprintf("candidates=%d", len(r.candidates)))
}
