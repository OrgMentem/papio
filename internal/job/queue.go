// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"papio/internal/store"
)

// QueueClass is the closed, durable scheduling class of a job. The daemon
// assigns it from the path a submission arrived on; no caller supplies one. It
// decides only which eligible job a worker takes next. Source budgets, cost
// ceilings and institutional effect limits apply after the claim and never read
// it (ADR-0032).
type QueueClass string

const (
	// QueueInteractive is one work somebody asked for by itself.
	QueueInteractive QueueClass = "interactive"
	// QueueNormal is an ordinary batch, and any submission with no stated class.
	QueueNormal QueueClass = "normal"
	// QueueBackground is work nobody is waiting on: watches, campaign chunks and
	// unavailable rechecks.
	QueueBackground QueueClass = "background"
)

// queueClasses lists every class, first served first.
var queueClasses = [...]QueueClass{QueueInteractive, QueueNormal, QueueBackground}

// rank is the class's position in queueClasses, or -1 for an unknown class.
func (c QueueClass) rank() int {
	for i, known := range queueClasses {
		if c == known {
			return i
		}
	}
	return -1
}

// Fairness bounds. A class that waits is served after at most this many
// consecutive claims by the classes above it, so a stream of requests delays
// bulk work without starving it: background work gets at least one claim in
// every (maxInteractiveStreak+1)*(maxNormalStreak+1).
const (
	maxInteractiveStreak = 4
	maxNormalStreak      = 3
)

// queueFairness counts consecutive claims made while a lower class waited. It
// lives in memory: a restart only begins a fresh count, and the classes and
// enqueue times themselves are durable. Guarded by Store.heldMu.
type queueFairness struct {
	interactive int // interactive claims in a row while anything else waited
	normal      int // normal claims in a row while background work waited
}

// choose picks the class to serve from the classes that have a claimable job.
// agedTurn reports that a higher class waited and was passed over.
func (f queueFairness) choose(waiting map[QueueClass]bool) (class QueueClass, agedTurn bool) {
	lower := QueueNormal
	lowerAged := false
	if waiting[QueueBackground] && (!waiting[QueueNormal] || f.normal >= maxNormalStreak) {
		lower, lowerAged = QueueBackground, waiting[QueueNormal]
	}
	if !waiting[QueueInteractive] {
		return lower, lowerAged
	}
	if waiting[lower] && f.interactive >= maxInteractiveStreak {
		return lower, true
	}
	return QueueInteractive, false
}

// served records one successful claim of class.
func (f *queueFairness) served(class QueueClass, waiting map[QueueClass]bool) {
	switch class {
	case QueueInteractive:
		if waiting[QueueNormal] || waiting[QueueBackground] {
			f.interactive++
		} else {
			f.interactive = 0
		}
	case QueueNormal:
		f.interactive = 0
		if waiting[QueueBackground] {
			f.normal++
		} else {
			f.normal = 0
		}
	case QueueBackground:
		f.interactive, f.normal = 0, 0
	}
}

// runnablePredicate selects the jobs a worker may lease now. It takes the
// current time four times, and matches leaseRunnable's decisive re-check.
const runnablePredicate = `(
	        (state = 'queued' AND (lease_owner IS NULL OR lease_expires_at < ?))
	     OR (state = 'retry_wait' AND retry_at <= ? AND (lease_owner IS NULL OR lease_expires_at < ?))
	     OR (state IN ('resolving','fetching','validating') AND (lease_owner IS NULL OR lease_expires_at < ?))
	      )`

// queuedSince is the time a job joined the queue it waits in now. A retry joins
// when it falls due, so an old job does not lead its class at every retry.
// Migration 0070 restarts enqueued_at when a parked or finished job returns to
// work, on every path that changes the state.
const queuedSince = `CASE WHEN state = 'retry_wait' THEN COALESCE(retry_at, enqueued_at, created_at)
	ELSE COALESCE(enqueued_at, created_at) END`

// queueCandidate is the job one class offers for the next claim.
type queueCandidate struct {
	id    string
	class QueueClass
	since string
}

// queueSelection is one scheduler decision, kept for the selection event.
type queueSelection struct {
	queueCandidate
	aged    bool
	waiting map[QueueClass]int
	offered map[QueueClass]bool
}

// selectRunnable picks the next job to lease for owner, or nil when nothing is
// claimable. Within a class the longest wait goes first; work interrupted
// mid-flight keeps its age, so it needs no rank of its own. The caller holds
// heldMu.
func (js *Store) selectRunnable(ctx context.Context, owner string) (*queueSelection, error) {
	now := store.Now()
	// At most len(held) candidates can have a live local owner. Look one
	// further in every class, even after a clock jump expires every lease.
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT id, lease_owner, queue_class, since, waiting FROM (
			SELECT id, lease_owner, queue_class, `+queuedSince+` AS since,
			       COUNT(*) OVER (PARTITION BY queue_class) AS waiting,
			       ROW_NUMBER() OVER (
			         PARTITION BY queue_class
			         ORDER BY `+queuedSince+` ASC, rowid ASC) AS place
			  FROM jobs WHERE `+runnablePredicate+`)
		 WHERE place <= ?
		 ORDER BY queue_class, place`, now, now, now, now, len(js.held)+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	best := make(map[QueueClass]queueCandidate, len(queueClasses))
	selection := &queueSelection{waiting: make(map[QueueClass]int), offered: make(map[QueueClass]bool)}
	for rows.Next() {
		var candidate queueCandidate
		var leaseOwner sql.NullString
		var waiting int
		if err := rows.Scan(&candidate.id, &leaseOwner, &candidate.class, &candidate.since, &waiting); err != nil {
			return nil, err
		}
		if selection.offered[candidate.class] {
			continue
		}
		if holder, ok := js.held[candidate.id]; ok && holder != owner && leaseOwner.Valid && leaseOwner.String == holder {
			continue // live local holder; the durable text may lie after a wall-clock jump
		}
		best[candidate.class] = candidate
		selection.offered[candidate.class] = true
		selection.waiting[candidate.class] = waiting
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(best) == 0 {
		return nil, nil
	}
	class, aged := js.fairness.choose(selection.offered)
	selection.queueCandidate, selection.aged = best[class], aged
	return selection, nil
}

// EventSchedulerSelected records which job a worker took and what else waited,
// when more than one class competed for the claim. It exists to calibrate the
// fairness bounds, so the activity feed omits it.
const EventSchedulerSelected = store.EventKindSchedulerSelected

// recordSelection appends the calibration event for a claim that succeeded. A
// failed write costs one sample, never the claim.
func (js *Store) recordSelection(ctx context.Context, selection *queueSelection) {
	reason := "class_order"
	if selection.aged {
		reason = "aged_turn"
	}
	if err := js.RecordEvent(ctx, selection.id, EventSchedulerSelected, map[string]any{
		"queue_class":  selection.class,
		"reason":       reason,
		"wait_seconds": waitSeconds(selection.since, time.Now()),
		"waiting":      selection.waiting,
	}); err != nil {
		log.Printf("papio: record scheduler selection for job %s: %v", selection.id, err)
	}
}

// waitSeconds is the whole seconds from since to now, never negative.
func waitSeconds(since string, now time.Time) int64 {
	at, err := time.Parse(time.RFC3339Nano, since)
	if err != nil || now.Before(at) {
		return 0
	}
	return int64(now.Sub(at) / time.Second)
}

// raiseQueueClassTx moves a live job up to class when it sits in a lower one.
// It never lowers a job: a bulk run that meets a researcher's request must not
// push that request back. The job keeps its place in time.
func raiseQueueClassTx(ctx context.Context, tx *sql.Tx, jobID string, class QueueClass) error {
	var current QueueClass
	if err := tx.QueryRowContext(ctx, `SELECT queue_class FROM jobs WHERE id = ?`, jobID).Scan(&current); err != nil {
		return err
	}
	if class.rank() < 0 || class.rank() >= current.rank() {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET queue_class = ? WHERE id = ?`, class, jobID); err != nil {
		return err
	}
	detail, err := json.Marshal(map[string]any{"from": current, "to": class})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.queue_class_raised', ?)`,
		jobID, store.Now(), string(detail))
	return err
}

// RaiseQueueClass moves a live job up to class when somebody asks again for
// work that bulk or background work already queued. A job in the same or a
// higher class, and a finished job, are left alone.
func (js *Store) RaiseQueueClass(ctx context.Context, jobID string, class QueueClass) error {
	if class.rank() < 0 {
		return fmt.Errorf("unknown queue class %q", class)
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Reserve the writer before the reads: `papio mcp` writes this database
	// beside the daemon, and SQLite refuses a read transaction that upgrades
	// after another process committed, without waiting for busy_timeout.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET queue_class = queue_class WHERE id = ?`, jobID); err != nil {
		return err
	}
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM jobs WHERE id = ?`, jobID).Scan(&state); err != nil {
		return err
	}
	if Terminal(state) {
		return nil
	}
	if err := raiseQueueClassTx(ctx, tx, jobID, class); err != nil {
		return err
	}
	return tx.Commit()
}

// Queue phases of a job the scheduler owns.
const (
	QueuePhaseWaiting   = "waiting"   // claimable now
	QueuePhaseScheduled = "scheduled" // a retry that is not due yet
	QueuePhaseRunning   = "running"   // leased by a worker
)

// QueueStatus is one job's place in the scheduler's queue.
type QueueStatus struct {
	Class QueueClass `json:"class"`
	Phase string     `json:"phase"`
	// EnqueuedAt is when the wait began, or for a scheduled retry when it will.
	EnqueuedAt string `json:"enqueued_at"`
	// AgeSeconds is how long the job has waited; zero unless it is waiting.
	AgeSeconds int64 `json:"age_seconds"`
}

const queueStatusColumns = `queue_class, ` + queuedSince + `, state,
	COALESCE(retry_at, ''), lease_owner IS NOT NULL AND lease_expires_at >= ?`

func scanQueueStatus(scan func(...any) error, now time.Time) (*QueueStatus, error) {
	var status QueueStatus
	var state, retryAt string
	var leased bool
	if err := scan(&status.Class, &status.EnqueuedAt, &state, &retryAt, &leased); err != nil {
		return nil, err
	}
	switch {
	case leased:
		status.Phase = QueuePhaseRunning
	case state == StateRetryWait && (retryAt == "" || retryAt > store.FormatTime(now)):
		status.Phase = QueuePhaseScheduled
	default:
		status.Phase = QueuePhaseWaiting
		status.AgeSeconds = waitSeconds(status.EnqueuedAt, now)
	}
	return &status, nil
}

// schedulerStates are the states whose jobs a worker runs or will run.
const schedulerStates = `('queued','retry_wait','resolving','fetching','validating')`

// QueueStatus reports a job's place in the queue, or nil for a job the
// scheduler does not own: one that waits on a person, or has ended.
func (js *Store) QueueStatus(ctx context.Context, jobID string) (*QueueStatus, error) {
	now := time.Now()
	row := js.S.DB().QueryRowContext(ctx,
		`SELECT `+queueStatusColumns+` FROM jobs WHERE id = ? AND state IN `+schedulerStates,
		store.FormatTime(now), jobID)
	status, err := scanQueueStatus(row.Scan, now)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return status, err
}

// QueueClassSummary counts one class's jobs by queue phase.
type QueueClassSummary struct {
	Class     QueueClass `json:"class"`
	Waiting   int        `json:"waiting"`
	Scheduled int        `json:"scheduled"`
	Running   int        `json:"running"`
	// OldestWaitSeconds is the longest wait among the waiting jobs.
	OldestWaitSeconds int64 `json:"oldest_wait_seconds"`
}

// QueueSummary reports every class, first served first, empty ones included.
func (js *Store) QueueSummary(ctx context.Context) ([]QueueClassSummary, error) {
	now := time.Now()
	rows, err := js.S.DB().QueryContext(ctx,
		`SELECT `+queueStatusColumns+` FROM jobs WHERE state IN `+schedulerStates, store.FormatTime(now))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	summary := make([]QueueClassSummary, len(queueClasses))
	for i, class := range queueClasses {
		summary[i].Class = class
	}
	for rows.Next() {
		status, err := scanQueueStatus(rows.Scan, now)
		if err != nil {
			return nil, err
		}
		rank := status.Class.rank()
		if rank < 0 {
			return nil, fmt.Errorf("unknown queue class %q", status.Class)
		}
		entry := &summary[rank]
		switch status.Phase {
		case QueuePhaseRunning:
			entry.Running++
		case QueuePhaseScheduled:
			entry.Scheduled++
		default:
			entry.Waiting++
			entry.OldestWaitSeconds = max(entry.OldestWaitSeconds, status.AgeSeconds)
		}
	}
	return summary, rows.Err()
}

// StatesLimit is the most jobs one States call reads.
const StatesLimit = 500

// States returns the state of each named job, at most StatesLimit of them. A job
// that does not exist is absent from the result.
func (js *Store) States(ctx context.Context, jobIDs []string) (map[string]string, error) {
	if len(jobIDs) > StatesLimit {
		return nil, fmt.Errorf("at most %d jobs per state read", StatesLimit)
	}
	states := make(map[string]string, len(jobIDs))
	if len(jobIDs) == 0 {
		return states, nil
	}
	args := make([]any, len(jobIDs))
	for i, id := range jobIDs {
		args[i] = id
	}
	// #nosec G202 -- only generated "?" placeholders enter the query text.
	rows, err := js.S.DB().QueryContext(ctx,
		`SELECT id, state FROM jobs WHERE id IN (?`+strings.Repeat(",?", len(jobIDs)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}
