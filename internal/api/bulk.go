// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"papio/internal/app"
	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/recovery"
)

// The operations jobs.bulk_v1 accepts.
const (
	BulkRetry   = "retry"
	BulkCancel  = "cancel"
	BulkRedrive = "redrive"
)

// The outcomes a BulkRow reports. A dry run reports would_<op> or skipped.
const (
	BulkSkipped = "skipped"
	BulkFailed  = "failed"
)

// BulkFilter selects jobs for jobs.bulk_v1. At least one field is required.
type BulkFilter struct {
	State    string `json:"state,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Provider string `json:"provider,omitempty"`
	Since    string `json:"since,omitempty"`
	Consumer string `json:"consumer,omitempty"`
}

// BulkParams is the jobs.bulk_v1 request.
type BulkParams struct {
	Op     string     `json:"op"`
	Filter BulkFilter `json:"filter"`
	Limit  int        `json:"limit,omitempty"`
	DryRun bool       `json:"dry_run,omitempty"`
}

// BulkRow is one matched job. State is the state it was matched in.
type BulkRow struct {
	JobID    string `json:"job_id"`
	State    string `json:"state"`
	Provider string `json:"provider"`
	Reason   string `json:"reason"`
	Outcome  string `json:"outcome"`
	Detail   string `json:"detail,omitempty"`
}

// BulkPage is the jobs.bulk_v1 result.
type BulkPage struct {
	Jobs      []BulkRow `json:"jobs"`
	Truncated bool      `json:"truncated"`
}

// bulkOp binds one verb to the states it accepts and the function that applies
// or checks it.
type bulkOp struct {
	done string
	// states are the accepted values of filter.state; defaults are the ones
	// used when it is empty.
	states, defaults []string
	eligible         func(job.RecoveryCandidate) bool
	run              func(ctx context.Context, system *bootstrap.System, row job.RecoveryCandidate, dryRun bool) error
}

var bulkOps = map[string]bulkOp{
	BulkRetry: {
		done:   "retried",
		states: []string{job.StateFailed, job.StateUnavailable, job.StateRetryWait},
		// A retry_wait job already has a scheduled attempt, and retrying it
		// drops the wait a provider asked for, so it must be named.
		defaults: []string{job.StateFailed, job.StateUnavailable},
		run: func(ctx context.Context, system *bootstrap.System, row job.RecoveryCandidate, dryRun bool) error {
			// The library may still fill this request; a retry could lodge a
			// second one (ADR-0017).
			if row.LiveDelivery {
				return fmt.Errorf("%w: a document-delivery request may still be open at the library", job.ErrConflict)
			}
			if dryRun {
				return recoveryService(system).CheckRetry(ctx, row.JobID)
			}
			return recoveryService(system).Retry(ctx, row.JobID)
		},
	},
	BulkCancel: {
		done:     "cancelled",
		states:   nonterminalStates(),
		defaults: nonterminalStates(),
		run: func(ctx context.Context, system *bootstrap.System, row job.RecoveryCandidate, dryRun bool) error {
			if dryRun {
				return nil
			}
			return cancelOne(ctx, system, row.JobID)
		},
	},
	BulkRedrive: {
		done: "redriven",
		// needs_review is absent: that redrive depends on the operator having
		// removed one job's own adopted file.
		states:   []string{job.StateAwaitingHuman, job.StateUnavailable},
		defaults: []string{job.StateAwaitingHuman, job.StateUnavailable},
		// Redrive accepts an unavailable job only after browser_rejected.
		// Listing the others as skipped would bury the parked jobs.
		eligible: func(row job.RecoveryCandidate) bool {
			return row.State != job.StateUnavailable || row.TerminalReason == string(job.TerminalReasonBrowserRejected)
		},
		run: func(ctx context.Context, system *bootstrap.System, row job.RecoveryCandidate, dryRun bool) error {
			service := recoveryService(system)
			revision, err := service.OpenActionRevision(ctx, row.JobID)
			if err != nil {
				return err
			}
			if dryRun {
				return service.CheckRedrive(ctx, row.JobID, revision)
			}
			return service.Redrive(ctx, row.JobID, revision)
		},
	},
}

func recoveryService(system *bootstrap.System) *recovery.Service {
	return &recovery.Service{Jobs: system.Jobs, Captures: system.Captures, Config: &system.Config}
}

func nonterminalStates() []string {
	var out []string
	for _, state := range job.States {
		if !job.Terminal(state) {
			out = append(out, state)
		}
	}
	return out
}

// bulkJobs applies one verb to every job a filter selects. Each job commits on
// its own through the same path as the single-job method, so one refusal never
// undoes or blocks the others.
//
// limit counts the jobs acted on, not the rows examined: jobs the verb refuses
// stay matched, and counting them would let the oldest refusals fill every
// page. truncated means matching jobs, or skipped rows, were left out.
func bulkJobs(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params BulkParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	op, ok := bulkOps[params.Op]
	if !ok {
		return badParams(errors.New("op must be retry, cancel, or redrive"))
	}
	filter, err := params.Filter.resolve(params.Op, op)
	if err != nil {
		return badParams(err)
	}
	if params.Limit < 0 {
		return badParams(errors.New("limit must not be negative"))
	}
	if system == nil || system.Jobs == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "jobs are not configured"}
	}
	limit := job.EffectiveListLimit(params.Limit)
	matched, err := system.Jobs.RecoveryCandidates(ctx, filter)
	if err != nil {
		return failure(err)
	}
	page := BulkPage{Jobs: []BulkRow{}}
	acted, skipped := 0, 0
	for _, row := range matched {
		if op.eligible != nil && !op.eligible(row) {
			continue
		}
		if acted == limit {
			page.Truncated = true
			break
		}
		if err := ctx.Err(); err != nil {
			return failure(err)
		}
		out := BulkRow{JobID: row.JobID, State: row.State, Provider: row.Provider, Reason: row.Reason, Outcome: op.done}
		if params.DryRun {
			out.Outcome = "would_" + params.Op
		}
		switch err := op.run(ctx, system, row, params.DryRun); {
		case err == nil:
			acted++
		case job.IsConflict(err):
			skipped++
			if skipped > limit {
				page.Truncated = true
				continue
			}
			out.Outcome, out.Detail = BulkSkipped, safeMessage(errors.New(job.ConflictDetail(err)), "the job changed")
		default:
			acted++
			_, rpcErr := jobFailure(err, row.JobID)
			out.Outcome, out.Detail = BulkFailed, rpcErr.Message
		}
		page.Jobs = append(page.Jobs, out)
	}
	if !params.DryRun {
		log.Printf("papio: bulk %s matched %d job(s), acted on %d, skipped %d", params.Op, len(matched), acted, skipped)
	}
	return marshal(page)
}

func (f BulkFilter) resolve(name string, op bulkOp) (job.RecoveryFilter, error) {
	out := job.RecoveryFilter{
		States: op.defaults, Reason: strings.TrimSpace(f.Reason),
		Provider: strings.TrimSpace(f.Provider), Consumer: strings.TrimSpace(f.Consumer),
	}
	state, since := strings.TrimSpace(f.State), strings.TrimSpace(f.Since)
	if state == "" && out.Reason == "" && out.Provider == "" && since == "" && out.Consumer == "" {
		return out, errors.New("at least one filter (state, reason, provider, since, or consumer) is required")
	}
	// The failure reports print "multiple" for a column that spans several
	// values. It names no job.
	if out.Reason == "multiple" || out.Provider == "multiple" {
		return out, errors.New(`"multiple" is how the failures report marks a group with several values; name one reason or provider`)
	}
	if state != "" {
		if !slices.Contains(op.states, state) {
			return out, fmt.Errorf("%s does not apply to state %q; use one of: %s", name, state, strings.Join(op.states, ", "))
		}
		out.States = []string{state}
	}
	var err error
	out.Since, err = ParseSince(since, time.Now().UTC())
	return out, err
}

// cancelOne is jobs.cancel for one row of a bulk request. A job that finished
// between the match and the cancel is a conflict, not a cancellation.
func cancelOne(ctx context.Context, system *bootstrap.System, jobID string) error {
	err := system.App.CancelJob(ctx, jobID, "cancelled by user")
	if err != nil && !errors.Is(err, app.ErrCompensationIncomplete) {
		return err
	}
	releaseCaptureLeaseAfterCommit(ctx, system, jobID)
	if err != nil {
		return err
	}
	row, err := system.Jobs.Get(ctx, jobID)
	if err != nil {
		return err
	}
	if row.State != job.StateCancelled {
		return fmt.Errorf("%w: the job is already %s", job.ErrConflict, row.State)
	}
	return nil
}
