// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"errors"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/resolver"
	"papio/internal/work"
)

// WorkTypeLookup is the optional enricher capability that reads what kind of
// work a DOI's own Crossref record describes.
type WorkTypeLookup interface {
	LookupWorkType(ctx context.Context, doi string) (work.BookContext, error)
}

// enrichWorkType learns whether a DOI names a book or a chapter, so the
// OpenURL and the identity check can treat it as one. It asks Crossref at most
// once per work, and only for a DOI that has an ISBN built into it: an article
// DOI costs no request. The type is optional: a refused budget or a failed
// request leaves the question open and never delays a route the job already
// has. Persistence failures abort like every other enrichment.
func (s *Service) enrichWorkType(ctx context.Context, row *job.Row) error {
	lookup, ok := s.Enricher.(WorkTypeLookup)
	if !ok || row.Work.Book.Type != "" || work.DOIBookISBN(row.Work.DOI) == "" {
		return nil
	}
	name := config.SourceCrossrefMetadata
	policy := s.sourcePolicy(name)
	if !policy.Enabled || !row.Policy.SourceAllowed(name) {
		return nil
	}
	doi, err := s.Jobs.PendingWorkTypeDOI(ctx, row.ID)
	if err != nil || doi == "" || doi != row.Work.DOI {
		return err
	}
	attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", name)
	if err != nil {
		return err
	}
	// The lookup is optional, so the pass parks on nothing it observes.
	var ignored retryPlan
	chosen := policy
	if s.Budgets != nil {
		var acquireErr error
		chosen, acquireErr = s.Budgets.AcquireAny(ctx, name, acquirePolicies(name, policy), 0)
		if acquireErr != nil {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(acquireErr)); err != nil {
				return err
			}
			if ignored.observeBudgetRefusal(acquireErr) {
				return nil
			}
			return acquireErr
		}
	}
	book, err := lookup.LookupWorkType(ctx, doi)
	if errors.Is(err, resolver.ErrNotApplicable) {
		return s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "not_applicable")
	}
	if err != nil {
		if ctx.Err() != nil {
			s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
			return ctx.Err()
		}
		if ignored.observeWireRefusal(err) {
			return s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(err))
		}
		delay, temporary := resolver.Temporary(err)
		if !temporary {
			return s.Jobs.FinishAttempt(ctx, attempt, "failed", 0, safeType(err))
		}
		if err := s.Jobs.FinishAttempt(ctx, attempt, "retryable", 0, safeType(err)); err != nil {
			return err
		}
		if s.Budgets != nil {
			// The source's own refusal still paces every other request to it.
			return s.Budgets.Defer(ctx, name, chosen, earlierRetry(time.Time{}, s.Now(), delay, s.RetryDelay))
		}
		return nil
	}
	if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "work_type="+book.Type); err != nil {
		return err
	}
	if err := s.Jobs.RecordWorkType(ctx, row.ID, doi, book); err != nil {
		return err
	}
	row.Work.Book = book
	return nil
}
