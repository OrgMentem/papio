// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"papio/internal/agentjson"
	"papio/internal/app"
	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/triage"
)

// TriageBatchMethod is the RPC that applies several inbox decisions.
const TriageBatchMethod = "triage.decide_batch"

// TriageBatchEntry is one decision in a triage.decide_batch request.
type TriageBatchEntry struct {
	ItemID           string `json:"item_id"`
	Op               string `json:"op"`
	ExpectedRevision int64  `json:"expected_revision,omitempty"`
}

// TriageBatchParams is the triage.decide_batch request.
type TriageBatchParams struct {
	Entries []TriageBatchEntry `json:"entries"`
}

// TriageBatchResult is the outcome of one entry: applied, already_applied,
// conflict or error. JobID and JobState are set for a human action whose job
// is known; JobState is the state after the decision.
type TriageBatchResult struct {
	ItemID   string `json:"item_id"`
	Outcome  string `json:"outcome"`
	Detail   string `json:"detail,omitempty"`
	JobID    string `json:"job_id,omitempty"`
	JobState string `json:"job_state,omitempty"`
}

func triageDecideBatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params TriageBatchParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if len(params.Entries) == 0 || len(params.Entries) > protocol.MaxTriageDecideBatch {
		return badParams(fmt.Errorf("entries must hold 1 to %d decisions", protocol.MaxTriageDecideBatch))
	}
	entries := make([]triage.BatchEntry, 0, len(params.Entries))
	seen := make(map[string]bool, len(params.Entries))
	for _, entry := range params.Entries {
		if entry.ItemID == "" || seen[entry.ItemID] {
			return badParams(errors.New("each entry needs its own item_id"))
		}
		seen[entry.ItemID] = true
		switch triage.DecisionOperation(entry.Op) {
		case triage.DecisionAcquire, triage.DecisionDismiss, triage.DecisionReject, triage.DecisionRetry:
		default:
			return badParams(errors.New("op must be acquire, dismiss, reject or retry"))
		}
		entries = append(entries, triage.BatchEntry{
			ItemID: entry.ItemID, Operation: triage.DecisionOperation(entry.Op), ExpectedRevision: entry.ExpectedRevision,
		})
	}
	if system == nil || system.Triage == nil || system.WatchRunner == nil || system.Jobs == nil || system.App == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "triage inbox is not configured"}
	}
	decided := system.Triage.DecideBatch(ctx, entries, system.WatchRunner, triage.BatchActions{
		Dismiss: func(ctx context.Context, actionID, expectedRevision int64) (string, error) {
			jobID, err := system.App.DismissAction(ctx, actionID, expectedRevision)
			if errors.Is(err, app.ErrCompensationIncomplete) {
				// The dismissal committed, so a retry would only conflict.
				log.Printf("papio: %v", err)
				err = nil
			}
			return jobID, err
		},
		Reject: func(ctx context.Context, actionID, expectedRevision int64) (job.ReviewResolution, error) {
			resolution, err := system.Jobs.ResolveReviewCAS(ctx, job.ResolveReviewInput{
				ActionID: actionID, Verdict: "reject", ExpectedRevision: expectedRevision,
			})
			if err == nil && (resolution.Outcome == job.ReviewApplied || resolution.Outcome == job.ReviewAlreadyApplied) {
				releaseCaptureLeaseAfterCommit(ctx, system, resolution.JobID)
				if system.Preview != nil {
					system.Preview.Revoke(actionID)
				}
			}
			return resolution, err
		},
	})
	results := make([]TriageBatchResult, 0, len(decided))
	for _, one := range decided {
		result := TriageBatchResult{ItemID: one.ItemID, Outcome: string(one.Outcome), Detail: one.Detail, JobID: one.JobID}
		if one.JobID != "" {
			if row, err := system.Jobs.Get(ctx, one.JobID); err == nil {
				result.JobState = string(row.State)
			}
		}
		results = append(results, result)
	}
	return marshal(agentjson.Envelope("results", results, false))
}
