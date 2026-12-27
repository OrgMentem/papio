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
	LookupWorkType(ctx context.Context, doi string) (work.Work, error)
}

// enrichWorkType learns whether a DOI names a book or a chapter, so the
// OpenURL and the identity check can treat it as one. Only likely books
// need an extra lookup. The type is optional: a refused budget or a failed
// request leaves the question open and never delays a route the job already
// has. Persistence failures abort like every other enrichment.
func (s *Service) enrichWorkType(ctx context.Context, row *job.Row) error {
	lookup, ok := s.Enricher.(WorkTypeLookup)
	if !ok || row.Work.Book.Type != "" || !row.Work.MayNameBook() {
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
	metadata, err := lookup.LookupWorkType(ctx, doi)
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
	if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "work_type="+metadata.Book.Type); err != nil {
		return err
	}
	return s.recordWorkType(ctx, row, metadata)
}

func (s *Service) recordWorkType(ctx context.Context, row *job.Row, metadata work.Work) error {
	if row.Work.Book.Type != "" || metadata.Book.Type == "" || metadata.DOI != row.Work.DOI {
		return nil
	}
	doi, err := s.Jobs.PendingWorkTypeDOI(ctx, row.ID)
	if err != nil || doi == "" || doi != metadata.DOI {
		return err
	}
	if err := s.Jobs.RecordWorkType(ctx, row.ID, doi, metadata.Title, metadata.Book); err != nil {
		return err
	}
	row.Work.Book = metadata.Book
	if row.Work.Title == "" {
		row.Work.Title = metadata.Title
	}
	return nil
}
