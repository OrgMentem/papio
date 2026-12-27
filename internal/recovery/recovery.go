// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package recovery puts stopped or parked jobs back to work on an explicit
// request. The IPC methods and the inbox share it, so one rule decides which
// verb applies to a job and in which order its side effects run.
package recovery

import (
	"context"
	"fmt"
	"time"

	"papio/internal/app"
	"papio/internal/captures"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/triage"
)

// Service applies one recovery verb to one job.
type Service struct {
	Jobs     *job.Store
	Captures *captures.Store
	Config   *config.Config
}

// Retry reopens a retry-wait, failed, or unavailable job the caller named.
//
// It releases the capture lease BEFORE the job becomes active again: once
// Retry commits, a new attempt can pin its own captures under the same job,
// and a late release would drop them. A refused retry commits nothing, so the
// same retryability rule Retry enforces gates the release: a job Retry would
// refuse keeps its lease even when it has no stale lease to drop (for example
// a job parked awaiting_human with a pinned capture after this read). A
// release failure here leaves nothing committed and the retry can simply be
// repeated.
func (s *Service) Retry(ctx context.Context, jobID string) error {
	if s.Captures != nil {
		if err := s.Jobs.CheckRetry(ctx, jobID); err != nil {
			return err
		}
		if err := s.Captures.ReleaseJob(ctx, jobID); err != nil {
			return err
		}
	}
	return s.Jobs.Retry(ctx, jobID)
}

// CheckSweptRetry answers whether a retry that did not single this job out (a
// bulk filter, an inbox button) may reopen it. Beyond Retry's own rule, it
// leaves a stopped job whose paper another job has or is getting, and a job
// whose library request may still be open, where a second one could be lodged
// (ADR-0017).
func (s *Service) CheckSweptRetry(ctx context.Context, jobID string) error {
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return err
	}
	open, err := s.Jobs.DeliveryMayBeOpen(ctx, jobID)
	if err != nil {
		return err
	}
	if open {
		return fmt.Errorf("%w: a document-delivery request may still be open at the library", job.ErrConflict)
	}
	if err := s.CheckPaperFree(ctx, row); err != nil {
		return err
	}
	return s.Jobs.CheckRetry(ctx, jobID)
}

// SweptRetry is Retry behind CheckSweptRetry.
func (s *Service) SweptRetry(ctx context.Context, jobID string) error {
	if err := s.CheckSweptRetry(ctx, jobID); err != nil {
		return err
	}
	return s.Retry(ctx, jobID)
}

// CheckPaperFree refuses a stopped job whose paper another job holds. A job
// that is not stopped already holds it.
func (s *Service) CheckPaperFree(ctx context.Context, row *job.Row) error {
	if row.State != job.StateUnavailable && row.State != job.StateFailed {
		return nil
	}
	holder, err := s.Jobs.WorkHolder(ctx, row.ID)
	if err != nil {
		return err
	}
	if holder != nil {
		return holder
	}
	return nil
}

// Redrive replaces a job's spent route through the store function `papio jobs
// redrive` uses. revision is the open action's, or 0 when none is open. It
// never vouches for a removed adoption file, so a needs_review park is refused.
func (s *Service) Redrive(ctx context.Context, jobID string, revision int64) error {
	_, err := s.Jobs.RedriveInstitutionalHandoff(ctx, jobID, revision, s.Config.OpenURLBaseFor,
		isOAHandoff, false, app.InstitutionalOpenURLHandoffDetail)
	return err
}

// CheckRedrive answers whether Redrive would accept the job, changing nothing.
func (s *Service) CheckRedrive(ctx context.Context, jobID string, revision int64) error {
	return s.Jobs.CheckRedriveInstitutionalHandoff(ctx, jobID, revision, s.Config.OpenURLBaseFor, isOAHandoff)
}

// OpenActionRevision returns the revision Redrive expects for a job: its one
// open action's, or 0 when it has none.
func (s *Service) OpenActionRevision(ctx context.Context, jobID string) (int64, error) {
	actions, err := s.Jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil || len(actions) == 0 {
		return 0, err
	}
	return actions[0].Revision, nil
}

func isOAHandoff(detail string) bool {
	_, ok := app.OABrowserHandoffURL(detail)
	return ok
}

// CanRetryAction reports whether the inbox offers retry on a human action.
func (s *Service) CanRetryAction(ctx context.Context, action triage.HumanAction) (bool, error) {
	err := s.checkAction(ctx, action)
	if job.IsConflict(err) {
		return false, nil
	}
	return err == nil, err
}

// RetryAction applies the inbox's retry. A stopped job is retried. A parked
// job is redriven, because Retry refuses parked jobs by decision (ADR-0007)
// and redrive is the verb that replaces a spent route.
func (s *Service) RetryAction(ctx context.Context, action triage.HumanAction) error {
	if err := s.checkAction(ctx, action); err != nil {
		return err
	}
	if action.JobState == job.StateAwaitingHuman {
		return s.Jobs.RedriveFromAction(ctx, action.JobID, action.ActionID, action.Revision,
			s.Config.OpenURLBaseFor, isOAHandoff, app.InstitutionalOpenURLHandoffDetail)
	}
	var release func(context.Context, string) error
	if s.Captures != nil {
		release = s.Captures.ReleaseJob
	}
	return s.Jobs.RetryFromAction(ctx, action.JobID, action.ActionID, action.Revision, release)
}

func (s *Service) checkAction(ctx context.Context, action triage.HumanAction) error {
	// A retried delivery job could submit a second library request, so
	// ADR-0017 gives that action its own reconciliation verbs only.
	if action.ActionKind == job.ActionKindDocumentDelivery {
		return fmt.Errorf("%w: a document-delivery request is reconciled, not retried", job.ErrConflict)
	}
	switch action.JobState {
	case job.StateUnavailable, job.StateFailed, job.StateRetryWait:
		return s.CheckSweptRetry(ctx, action.JobID)
	case job.StateAwaitingHuman:
		created, err := time.Parse(time.RFC3339Nano, action.CreatedAt)
		if err != nil || time.Since(created) < s.Config.Actions.EffectiveActionStaleAfter() {
			return fmt.Errorf("%w: the action is not stale yet", job.ErrConflict)
		}
		return s.CheckRedrive(ctx, action.JobID, action.Revision)
	}
	return fmt.Errorf("%w: %s cannot be retried from the inbox", job.ErrConflict, action.JobState)
}
