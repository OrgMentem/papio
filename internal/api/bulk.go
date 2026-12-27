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
	"sync"
	"time"

	"papio/internal/app"
	"papio/internal/batch"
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

// The outcomes a BulkRow reports. A preview reports would_<op> or skipped.
const (
	BulkSkipped = "skipped"
	BulkFailed  = "failed"
)

// BulkFilter selects jobs for jobs.bulk_v1. At least one field is required.
type BulkFilter struct {
	State          string `json:"state,omitempty"`
	Reason         string `json:"reason,omitempty"`
	TerminalReason string `json:"terminal_reason,omitempty"`
	Provider       string `json:"provider,omitempty"`
	Since          string `json:"since,omitempty"`
	Consumer       string `json:"consumer,omitempty"`
}

// BulkParams is the jobs.bulk_v1 request. Retry and redrive act at once unless
// DryRun is set. A cancel takes one approval: without Approval it previews the
// jobs and returns one, and with it, and nothing else, it cancels those jobs.
type BulkParams struct {
	Op       string     `json:"op"`
	Filter   BulkFilter `json:"filter"`
	Limit    int        `json:"limit,omitempty"`
	DryRun   bool       `json:"dry_run,omitempty"`
	Approval string     `json:"approval,omitempty"`
}

// LabeledBulkParams uses a separate method so an old daemon can never
// interpret a scoped recovery as a request for every matching job.
type LabeledBulkParams struct {
	BulkParams
	Label string `json:"label"`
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

// BulkPage is the jobs.bulk_v1 result. Approval is set on a cancel preview that
// lists at least one job to cancel.
type BulkPage struct {
	Jobs      []BulkRow `json:"jobs"`
	Truncated bool      `json:"truncated"`
	Approval  string    `json:"approval,omitempty"`
}

// bulkApprovals holds the job sets cancel previews showed, so the approval a
// cancel takes names exactly those jobs. An approval works once and lasts as
// long as the daemon.
type bulkApprovals struct {
	mu    sync.Mutex
	sets  map[string][]job.RecoveryCandidate
	order []string
}

const maxBulkApprovals = 32

func (a *bulkApprovals) put(rows []job.RecoveryCandidate) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sets == nil {
		a.sets = map[string][]job.RecoveryCandidate{}
	}
	if len(a.order) == maxBulkApprovals {
		delete(a.sets, a.order[0])
		a.order = a.order[1:]
	}
	id := job.NewID("approval")
	a.sets[id] = rows
	a.order = append(a.order, id)
	return id
}

func (a *bulkApprovals) take(id string) ([]job.RecoveryCandidate, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, ok := a.sets[id]
	delete(a.sets, id)
	a.order = slices.DeleteFunc(a.order, func(other string) bool { return other == id })
	return rows, ok
}

// bulkOp binds one verb to the states it accepts and the function that applies
// or checks it.
type bulkOp struct {
	done string
	// states are the accepted values of filter.state; defaults are the ones
	// used when it is empty.
	states, defaults []string
	eligible         func(job.RecoveryCandidate) bool
	run              func(ctx context.Context, system *bootstrap.System, row job.RecoveryCandidate, preview bool) error
}

var bulkOps = map[string]bulkOp{
	BulkRetry: {
		done:   "retried",
		states: []string{job.StateFailed, job.StateUnavailable, job.StateRetryWait},
		// A retry_wait job already has a scheduled attempt, and retrying it
		// drops the wait a provider asked for, so it must be named.
		defaults: []string{job.StateFailed, job.StateUnavailable},
		run: func(ctx context.Context, system *bootstrap.System, row job.RecoveryCandidate, preview bool) error {
			if preview {
				return recoveryService(system).CheckSweptRetry(ctx, row.JobID)
			}
			return recoveryService(system).SweptRetry(ctx, row.JobID)
		},
	},
	BulkCancel: {
		done:     "cancelled",
		states:   nonterminalStates(),
		defaults: nonterminalStates(),
		// A cancel runs from an approval; its filtered form only previews.
		run: func(context.Context, *bootstrap.System, job.RecoveryCandidate, bool) error { return nil },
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
		run: func(ctx context.Context, system *bootstrap.System, row job.RecoveryCandidate, preview bool) error {
			service := recoveryService(system)
			stored, err := system.Jobs.Get(ctx, row.JobID)
			if err != nil {
				return err
			}
			if err := service.CheckPaperFree(ctx, stored); err != nil {
				return err
			}
			revision, err := service.OpenActionRevision(ctx, row.JobID)
			if err != nil {
				return err
			}
			if preview {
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
// its own through the same rule as the single-job method, so one refusal never
// undoes or blocks the others. Stopped jobs for one paper are put back to work
// once.
//
// limit counts the jobs acted on, not the rows examined: jobs the verb refuses
// stay matched, and counting them would let the oldest refusals fill every
// page. truncated means matching jobs, or skipped rows, were left out.
func bulkJobs(ctx context.Context, raw json.RawMessage, system *bootstrap.System, approvals *bulkApprovals, byLabel bool) ([]byte, *ipc.RPCError) {
	var params LabeledBulkParams
	if byLabel {
		if err := ipc.DecodeParams(raw, &params); err != nil {
			return badParams(err)
		}
		params.Label = strings.TrimSpace(params.Label)
		if params.Label == "" || params.Approval != "" {
			return badParams(errors.New("a nonempty label is required and cannot be combined with approval"))
		}
	} else if err := ipc.DecodeParams(raw, &params.BulkParams); err != nil {
		return badParams(err)
	}
	op, ok := bulkOps[params.Op]
	if !ok {
		return badParams(errors.New("op must be retry, cancel, or redrive"))
	}
	if params.Limit < 0 {
		return badParams(errors.New("limit must not be negative"))
	}
	if system == nil || system.Jobs == nil || system.App == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "jobs are not configured"}
	}
	if params.Approval != "" {
		if params.Op != BulkCancel || params.Filter != (BulkFilter{}) || params.Limit != 0 || params.DryRun {
			return badParams(errors.New("approval belongs to a cancel and replaces its filter, limit and dry run"))
		}
		approved, ok := approvals.take(params.Approval)
		if !ok {
			return badParams(errors.New("unknown approval: it works once, until the daemon restarts; preview the cancel again"))
		}
		return cancelApproved(ctx, system, approved)
	}
	filter, err := params.Filter.resolve(params.Op, op, byLabel)
	if err != nil {
		return badParams(err)
	}
	var members map[string]bool
	if byLabel {
		members, err = batch.JobsByLabel(ctx, system.Jobs.S, system.Config.DataDir, params.Label)
		if err != nil {
			return failure(err)
		}
		if len(members) == 0 {
			return marshal(BulkPage{Jobs: []BulkRow{}})
		}
	}
	preview := params.DryRun || params.Op == BulkCancel
	limit := job.EffectiveListLimit(params.Limit)
	matched, err := system.Jobs.RecoveryCandidates(ctx, filter)
	if err != nil {
		return failure(err)
	}
	page := BulkPage{Jobs: []BulkRow{}}
	claims := job.PaperClaims{}
	var approvable []job.RecoveryCandidate
	acted, skipped := 0, 0
	for _, row := range matched {
		if byLabel && !members[row.JobID] {
			continue
		}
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
		if preview {
			out.Outcome = "would_" + params.Op
		}
		switch err := oncePerPaper(ctx, system, claims, row, func() error { return op.run(ctx, system, row, preview) }); {
		case err == nil:
			acted++
			approvable = append(approvable, row)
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
	if params.Op == BulkCancel && len(approvable) > 0 {
		page.Approval = approvals.put(approvable)
	}
	if !preview {
		log.Printf("papio: bulk %s matched %d job(s), acted on %d, skipped %d", params.Op, len(matched), acted, skipped)
	}
	return marshal(page)
}

// oncePerPaper runs run for a job, unless it is stopped and an earlier row of
// this request already took its paper. A preview changes nothing, so this is
// also how it shows what the real run will do.
func oncePerPaper(ctx context.Context, system *bootstrap.System, claims job.PaperClaims, row job.RecoveryCandidate, run func() error) error {
	if row.State != job.StateUnavailable && row.State != job.StateFailed {
		return run()
	}
	stored, err := system.Jobs.Get(ctx, row.JobID)
	if err != nil {
		return err
	}
	if holder := claims.Holder(stored); holder != "" {
		return fmt.Errorf("%w: job %s is already getting this paper", job.ErrConflict, holder)
	}
	if err := run(); err != nil {
		return err
	}
	claims.Take(stored)
	return nil
}

// cancelApproved cancels the jobs one preview showed, each only while it is
// still as the preview showed it.
func cancelApproved(ctx context.Context, system *bootstrap.System, approved []job.RecoveryCandidate) ([]byte, *ipc.RPCError) {
	page := BulkPage{Jobs: []BulkRow{}}
	cancelled := 0
	for _, row := range approved {
		if err := ctx.Err(); err != nil {
			return failure(err)
		}
		out := BulkRow{JobID: row.JobID, State: row.State, Provider: row.Provider, Reason: row.Reason, Outcome: bulkOps[BulkCancel].done}
		err := system.App.CancelReviewedJob(ctx, row.JobID, row.State, row.UpdatedAt, "cancelled by user")
		if err == nil || errors.Is(err, app.ErrCompensationIncomplete) {
			releaseCaptureLeaseAfterCommit(ctx, system, row.JobID)
		}
		switch {
		case err == nil:
			cancelled++
		case job.IsConflict(err):
			out.Outcome, out.Detail = BulkSkipped, "the job changed since the preview"
		default:
			_, rpcErr := jobFailure(err, row.JobID)
			out.Outcome, out.Detail = BulkFailed, rpcErr.Message
		}
		page.Jobs = append(page.Jobs, out)
	}
	log.Printf("papio: bulk cancel of %d approved job(s) cancelled %d", len(approved), cancelled)
	return marshal(page)
}

func (f BulkFilter) resolve(name string, op bulkOp, byLabel bool) (job.RecoveryFilter, error) {
	out := job.RecoveryFilter{
		States: op.defaults, Reason: strings.TrimSpace(f.Reason),
		TerminalReason: strings.TrimSpace(f.TerminalReason), Consumer: strings.TrimSpace(f.Consumer),
	}
	var err error
	// Normalized first: a value that names nothing must not count as a filter.
	if out.Provider, err = job.ParseProviderFilter(f.Provider); err != nil {
		return out, err
	}
	state, since := strings.TrimSpace(f.State), strings.TrimSpace(f.Since)
	if !byLabel && state == "" && out.Reason == "" && out.TerminalReason == "" && out.Provider == "" && since == "" && out.Consumer == "" {
		return out, errors.New("at least one filter (state, reason, terminal_reason, provider, since, or consumer) is required")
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
	out.Since, err = ParseSince(since, time.Now().UTC())
	return out, err
}
