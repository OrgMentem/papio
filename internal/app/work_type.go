// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"errors"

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
// DOI costs no request. The type is optional, so a failure never fails the job;
// persistence failures abort like every other enrichment.
func (s *Service) enrichWorkType(ctx context.Context, row *job.Row) (retryPlan, error) {
	var plan retryPlan
	lookup, ok := s.Enricher.(WorkTypeLookup)
	if !ok || row.Work.Book.Type != "" || work.DOIBookISBN(row.Work.DOI) == "" {
		return plan, nil
	}
	name := config.SourceCrossrefMetadata
	policy := s.sourcePolicy(name)
	if !policy.Enabled || !row.Policy.SourceAllowed(name) {
		return plan, nil
	}
	doi, err := s.Jobs.PendingWorkTypeDOI(ctx, row.ID)
	if err != nil || doi == "" || doi != row.Work.DOI {
		return plan, err
	}
	attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", name)
	if err != nil {
		return plan, err
	}
	chosen := policy
	if s.Budgets != nil {
		var acquireErr error
		chosen, acquireErr = s.Budgets.AcquireAny(ctx, name, acquirePolicies(name, policy), 0)
		if acquireErr != nil {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(acquireErr)); err != nil {
				return plan, err
			}
			if plan.observeBudgetRefusal(acquireErr) {
				return plan, nil
			}
			return plan, acquireErr
		}
	}
	book, err := lookup.LookupWorkType(ctx, doi)
	if errors.Is(err, resolver.ErrNotApplicable) {
		return plan, s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "not_applicable")
	}
	plan.observeSourceCalled()
	if err != nil {
		if ctx.Err() != nil {
			s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
			return plan, ctx.Err()
		}
		if plan.observeWireRefusal(err) {
			return plan, s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(err))
		}
		delay, temporary := resolver.Temporary(err)
		if !temporary {
			return plan, s.Jobs.FinishAttempt(ctx, attempt, "failed", 0, safeType(err))
		}
		sourceRetry := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
		if err := s.Jobs.FinishAttempt(ctx, attempt, "retryable", 0, safeType(err)); err != nil {
			return plan, err
		}
		if s.Budgets != nil {
			return plan, s.Budgets.Defer(ctx, name, chosen, sourceRetry)
		}
		return plan, nil
	}
	if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "work_type="+book.Type); err != nil {
		return plan, err
	}
	if err := s.Jobs.RecordWorkType(ctx, row.ID, doi, book); err != nil {
		return plan, err
	}
	row.Work.Book = book
	return plan, nil
}
