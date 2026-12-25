// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"log"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/triage"
)

// triageDecideBatch answers one triage_decide_batch frame. Every ordinary
// failure is an outcome on its own entry, so it never ends the session.
func (b *Bridge) triageDecideBatch(ctx context.Context, request *protocol.TriageDecideBatchPayload) ([]json.RawMessage, error) {
	results := make([]protocol.TriageDecideBatchEntryResult, 0, len(request.Entries))
	if b.triage == nil || b.watchRunner == nil || b.jobs == nil {
		for _, entry := range request.Entries {
			results = append(results, protocol.TriageDecideBatchEntryResult{
				ItemID: entry.ItemID, Outcome: "error", Detail: "triage mutations are not configured",
			})
		}
	} else {
		entries := make([]triage.BatchEntry, 0, len(request.Entries))
		for _, entry := range request.Entries {
			next := triage.BatchEntry{ItemID: entry.ItemID, Operation: triage.DecisionOperation(entry.Op)}
			if entry.ExpectedRevision != nil {
				next.ExpectedRevision = *entry.ExpectedRevision
			}
			entries = append(entries, next)
		}
		for _, decided := range b.triage.DecideBatch(ctx, entries, b.watchRunner, triage.BatchActions{
			Dismiss: b.batchDismissAction, Reject: b.batchRejectReview,
		}) {
			results = append(results, protocol.TriageDecideBatchEntryResult{
				ItemID: decided.ItemID, Outcome: string(decided.Outcome),
				Detail: truncate(decided.Detail, protocol.MaxTriageBatchDetailChars),
			})
		}
	}
	frame, err := b.frame(protocol.MsgTriageDecideBatchResult, "", protocol.TriageDecideBatchResultPayload{
		RequestID: request.RequestID, Results: results,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) batchDismissAction(ctx context.Context, actionID, expectedRevision int64) (string, error) {
	jobID, err := b.dismissAction(ctx, actionID, expectedRevision)
	if errors.Is(err, app.ErrCompensationIncomplete) {
		// The dismissal committed; humanActionResolve explains why this
		// reports success.
		log.Printf("papio: %v", err)
		err = nil
	}
	if err == nil && b.preview != nil {
		b.preview.Revoke(actionID)
	}
	return jobID, err
}

func (b *Bridge) batchRejectReview(ctx context.Context, actionID, expectedRevision int64) (job.ReviewResolution, error) {
	resolution, err := b.jobs.ResolveReviewCAS(ctx, job.ResolveReviewInput{
		ActionID: actionID, Verdict: "reject", ExpectedRevision: expectedRevision,
	})
	if err == nil && b.preview != nil && (resolution.Outcome == job.ReviewApplied || resolution.Outcome == job.ReviewAlreadyApplied) {
		b.preview.Revoke(actionID)
	}
	return resolution, err
}
