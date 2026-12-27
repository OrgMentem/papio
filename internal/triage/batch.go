// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package triage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"papio/internal/job"
	"papio/internal/watch"
)

const (
	// DecisionReject rejects a parked review. Only DecideBatch accepts it:
	// Decide has no revision guard to receive.
	DecisionReject DecisionOperation = "reject"

	// DecisionError reports a batch entry that failed or cannot be batched.
	DecisionError DecisionOutcome = "error"
)

// BatchEntry is one decision in a batch. ExpectedRevision is required for a
// human action and must be zero for a watch hit.
type BatchEntry struct {
	ItemID           string
	Operation        DecisionOperation
	ExpectedRevision int64
}

// BatchResult is the outcome of one entry. JobID is set when a human action
// was decided.
type BatchResult struct {
	ItemID  string
	Outcome DecisionOutcome
	Detail  string
	JobID   string
}

// BatchActions supplies the two revision-guarded human-action mutations. They
// live outside this package, and each transport adds its own follow-up work
// (preview revocation, capture leases) after a committed change.
type BatchActions struct {
	Dismiss func(ctx context.Context, actionID, expectedRevision int64) (jobID string, err error)
	Reject  func(ctx context.Context, actionID, expectedRevision int64) (job.ReviewResolution, error)
}

// DecideBatch applies each entry on its own, in order, and returns one result
// per entry. An entry that fails never stops or reverts another. Captured PDF
// grabs and retraction notices are refused: a grab dismissal deletes the only
// copy of a file, and a retraction notice is worth reading one at a time.
func (s *Service) DecideBatch(ctx context.Context, entries []BatchEntry, runner *watch.Runner, actions BatchActions) []BatchResult {
	results := make([]BatchResult, 0, len(entries))
	for _, entry := range entries {
		result := s.decideBatchEntry(ctx, entry, runner, actions)
		result.ItemID = entry.ItemID
		results = append(results, result)
	}
	return results
}

func (s *Service) decideBatchEntry(ctx context.Context, entry BatchEntry, runner *watch.Runner, actions BatchActions) BatchResult {
	fail := func(format string, args ...any) BatchResult {
		return BatchResult{Outcome: DecisionError, Detail: fmt.Sprintf(format, args...)}
	}
	if err := ctx.Err(); err != nil {
		return fail("not attempted: %v", err)
	}
	if number, ok := strings.CutPrefix(entry.ItemID, HumanActionIDPrefix); ok {
		actionID, err := strconv.ParseInt(number, 10, 64)
		if err != nil || actionID <= 0 {
			return fail("no inbox item %s", entry.ItemID)
		}
		if entry.ExpectedRevision <= 0 {
			return fail("expected_revision is required for a human action")
		}
		if entry.Operation == DecisionRetry {
			result, err := s.retryAction(ctx, DecisionInput{
				ItemID: entry.ItemID, Operation: DecisionRetry, ExpectedRevision: entry.ExpectedRevision,
			})
			if err != nil {
				return fail("%v", err)
			}
			if result.Outcome == DecisionInvalid {
				return fail("%s", result.Detail)
			}
			return BatchResult{Outcome: result.Outcome, Detail: result.Detail, JobID: result.JobID}
		}
		return decideBatchAction(ctx, entry, actionID, actions)
	}
	if !strings.HasPrefix(entry.ItemID, WatchHitIDPrefix) {
		return fail("only watch hits and human actions can be decided in a batch")
	}
	if entry.ExpectedRevision != 0 {
		return fail("expected_revision is only valid for a human action")
	}
	if entry.Operation != DecisionAcquire && entry.Operation != DecisionDismiss {
		return fail("a watch hit can only be acquired or dismissed")
	}
	decided, err := s.Decide(ctx, DecisionInput{
		ItemID: entry.ItemID, Operation: entry.Operation, Scope: WatchScope{All: true},
	}, runner)
	if err != nil {
		return fail("%v", err)
	}
	if decided.Outcome == DecisionInvalid {
		return fail("%s", decided.Detail)
	}
	return BatchResult{Outcome: decided.Outcome, Detail: decided.Detail}
}

func decideBatchAction(ctx context.Context, entry BatchEntry, actionID int64, actions BatchActions) BatchResult {
	switch entry.Operation {
	case DecisionDismiss:
		if actions.Dismiss == nil {
			return BatchResult{Outcome: DecisionError, Detail: "jobs are not configured"}
		}
		jobID, err := actions.Dismiss(ctx, actionID, entry.ExpectedRevision)
		if errors.Is(err, job.ErrConflict) {
			return BatchResult{Outcome: DecisionConflict, JobID: jobID}
		}
		if err != nil {
			return BatchResult{Outcome: DecisionError, Detail: err.Error(), JobID: jobID}
		}
		return BatchResult{Outcome: DecisionApplied, JobID: jobID}
	case DecisionReject:
		if actions.Reject == nil {
			return BatchResult{Outcome: DecisionError, Detail: "jobs are not configured"}
		}
		resolution, err := actions.Reject(ctx, actionID, entry.ExpectedRevision)
		if errors.Is(err, job.ErrConflict) {
			return BatchResult{Outcome: DecisionConflict}
		}
		if err != nil {
			return BatchResult{Outcome: DecisionError, Detail: err.Error()}
		}
		return BatchResult{Outcome: DecisionOutcome(resolution.Outcome), JobID: resolution.JobID}
	default:
		return BatchResult{Outcome: DecisionError, Detail: "a human action can only be dismissed, rejected or retried in a batch"}
	}
}
