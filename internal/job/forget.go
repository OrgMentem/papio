// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"papio/internal/store"
)

type ForgetOptions struct {
	OnlyUnfinished bool
	Before         time.Time
}

type ForgetResult struct {
	JobID           string   `json:"job_id"`
	PreviousState   string   `json:"previous_state"`
	Changed         bool     `json:"changed"`
	RemainingCopies []string `json:"remaining_copies"`
}

// ForgetJob scrubs acquisition history without unlinking any published file.
func (js *Store) ForgetJob(ctx context.Context, jobID string, opts ForgetOptions) (ForgetResult, error) {
	result := ForgetResult{JobID: jobID, RemainingCopies: []string{}}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	// Reserve the writer before reading what the job holds.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET updated_at = updated_at WHERE id = ?`, jobID); err != nil {
		return result, err
	}
	var forgottenAt sql.NullString
	var requestID string
	if err := tx.QueryRowContext(ctx,
		`SELECT state, work_request_id, forgotten_at FROM jobs WHERE id = ?`, jobID).
		Scan(&result.PreviousState, &requestID, &forgottenAt); err != nil {
		return result, err
	}
	if !Terminal(result.PreviousState) {
		return result, fmt.Errorf("%w: job %s is %s; cancel it before forgetting it", ErrConflict, jobID, result.PreviousState)
	}
	result.Changed = !forgottenAt.Valid
	if opts.OnlyUnfinished && (result.PreviousState == StateReady || result.PreviousState == StateImported) {
		return result, fmt.Errorf("%w: job %s has acquired its paper", ErrConflict, jobID)
	}
	if err := refuseBusyFilingTx(ctx, tx, jobID); err != nil {
		return result, err
	}
	reason := "forget"
	if !opts.Before.IsZero() {
		reason = "retention"
		var eligible bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j WHERE j.id = ? AND `+expiredHistorySQL+`)`, jobID, store.FormatTime(opts.Before)).Scan(&eligible); err != nil {
			return result, err
		}
		if !eligible {
			return result, ErrConflict
		}
	}
	var busy bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_publications WHERE job_id=?1) OR EXISTS(SELECT 1 FROM publication_watches WHERE job_id=?1 AND enabled=1)`, jobID).Scan(&busy); err != nil {
		return result, err
	}
	if busy {
		return result, fmt.Errorf("%w: job %s has a pending publication or active publication watch", ErrConflict, jobID)
	}
	if result.RemainingCopies, err = deliveredCopiesTx(ctx, tx, jobID); err != nil {
		return result, err
	}
	now := store.Now()
	if _, err := tx.ExecContext(ctx, `
		UPDATE jobs SET state = ?, terminal_reason = ?, artifact_sha256 = NULL, selected_candidate_id = NULL,
		       retry_at = NULL, lease_owner = NULL, lease_expires_at = NULL,
		       forgotten_at = COALESCE(forgotten_at, ?), updated_at = CASE WHEN forgotten_at IS NULL THEN ? ELSE updated_at END
		 WHERE id = ?`, StateCancelled, string(TerminalReasonForgotten), now, now, jobID); err != nil {
		return result, err
	}
	if err := scrubJobTx(ctx, tx, jobID, requestID); err != nil {
		return result, err
	}
	// The trace names no work and no digest: a digest identifies a published
	// PDF as surely as its DOI does.
	if err := insertEventTx(ctx, tx, jobID, now, "job.forgotten", map[string]any{"reason": reason}); err != nil {
		return result, err
	}
	return result, tx.Commit()
}

// scrubJobTx deletes every row that says what the job acquired or how.
//
// Batch membership and watch entries stay: they are the caller's own list of
// works, and replaying the list converges through them. Effect permits and
// credit shares stay too; they name no work, and other jobs are gated on them.
func scrubJobTx(ctx context.Context, tx *sql.Tx, jobID, requestID string) error {
	for _, statement := range []string{
		`UPDATE job_artifacts SET candidate_id = NULL WHERE job_id = ?`,
		`DELETE FROM exports WHERE job_id = ?`,
		`DELETE FROM route_memory_witnesses WHERE job_id = ?`,
		`DELETE FROM artifact_winners WHERE job_id = ?`,
		`DELETE FROM validation_reports WHERE job_id = ?`,
		`DELETE FROM attempts WHERE job_id = ?`,
		`DELETE FROM human_actions WHERE job_id = ?`,
		`DELETE FROM notification_intents WHERE job_id = ?`,
		`DELETE FROM events WHERE job_id = ?`,
		// A cache hit makes another job's artifact cite this job's candidate:
		// that row is the other job's licence and provenance (ADR-0007).
		`DELETE FROM candidates WHERE job_id = ?1
		   AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.selected_candidate_id = candidates.id AND j.id <> ?1)
		   AND NOT EXISTS (SELECT 1 FROM job_artifacts ja WHERE ja.candidate_id = candidates.id)`,
		// The idempotency key stays, so an already lodged request is never
		// repeated; a request that may still be live keeps its identity.
		`UPDATE delivery_requests SET work_identity = '' WHERE job_id = ?
		   AND state IN ('offered', 'fulfilled', 'declined', 'cancelled')`,
		`DELETE FROM pdf_grab_eligibility_snapshots WHERE grab_id IN (SELECT id FROM pdf_grabs WHERE job_id = ?)`,
		`UPDATE pdf_grabs SET title = '', detail = '' WHERE job_id = ?
		   AND state IN ('job_created', 'failed_validation', 'abandoned')`,
	} {
		if _, err := tx.ExecContext(ctx, statement, jobID); err != nil {
			return fmt.Errorf("scrubbing job %s: %w", jobID, err)
		}
	}
	return scrubRequestTx(ctx, tx, jobID, requestID)
}

// scrubRequestTx removes the work from the job's request row. A request id can
// serve several jobs, because a resubmission after a terminal result opens a
// new one; when a live or remembered job still uses the row, the forgotten job
// moves to a blank row instead.
func scrubRequestTx(ctx context.Context, tx *sql.Tx, jobID, requestID string) error {
	var shared bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM jobs WHERE work_request_id = ? AND id <> ? AND forgotten_at IS NULL)`,
		requestID, jobID).Scan(&shared); err != nil {
		return err
	}
	if shared {
		return moveToBlankRequestTx(ctx, tx, jobID)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM work_request_venues WHERE work_request_id = ?`, requestID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM identifiers WHERE work_request_id = ?`, requestID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE work_requests SET zotio_item_key = NULL, collection_key = NULL, title = NULL,
		       authors_json = NULL, year = NULL, submitted_fields = NULL WHERE id = ?`, requestID)
	return err
}

func moveToBlankRequestTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	blank := NewID("wr")
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO work_requests (id, created_at, requester) SELECT ?, w.created_at, w.requester
		   FROM jobs j JOIN work_requests w ON w.id = j.work_request_id WHERE j.id = ?`, blank, jobID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET work_request_id = ? WHERE id = ?`, blank, jobID)
	return err
}

// detachForgottenRequestTx frees requestID for a new submission. A forgotten
// job keeps its request id until someone deliberately submits it again; the
// new job then needs the row, and the tombstone must not regain an identity
// through it.
func detachForgottenRequestTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	ids, err := queryStrings(ctx, tx,
		`SELECT id FROM jobs WHERE work_request_id = ? AND forgotten_at IS NOT NULL`, requestID)
	if err != nil || len(ids) == 0 {
		return err
	}
	for _, id := range ids {
		if err := moveToBlankRequestTx(ctx, tx, id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `
		DELETE FROM work_requests WHERE id = ?1
		   AND NOT EXISTS (SELECT 1 FROM jobs WHERE work_request_id = ?1)`, requestID)
	return err
}

func refuseBusyFilingTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	var hook, apply bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM events reserved
			WHERE reserved.job_id = ?1 AND reserved.kind = 'hook.filing_reserved'
			AND NOT EXISTS (
				SELECT 1 FROM events released
				WHERE released.job_id = reserved.job_id
				AND released.kind = 'hook.filing_released'
				AND json_extract(released.detail_json, '$.reservation_id') =
					json_extract(reserved.detail_json, '$.reservation_id')
			)
		), EXISTS(
			SELECT 1 FROM exports WHERE job_id = ?1 AND kind = 'zotio_apply'
			AND json_extract(result_json, '$.status') IN ('in_progress','ambiguous')
		)`, jobID).Scan(&hook, &apply); err != nil {
		return err
	}
	if hook {
		return fmt.Errorf("%w: a filing hook is running for %s; wait for it to finish", ErrConflict, jobID)
	}
	if apply {
		return fmt.Errorf("%w: a Zotero import is running for %s; wait for it to finish", ErrConflict, jobID)
	}
	return nil
}

// RecentlyForgotten lists the tombstones made since the given time.
func (js *Store) RecentlyForgotten(ctx context.Context, since time.Time) ([]string, error) {
	return queryStrings(ctx, js.S.DB(),
		`SELECT id FROM jobs WHERE forgotten_at IS NOT NULL AND forgotten_at >= ? ORDER BY id`, store.FormatTime(since))
}

// RescrubForgotten deletes rows that a worker or browser session wrote for a
// tombstone after it was forgotten: a processor stopped by the cancellation
// can still record the end of its attempt. It keeps a kept artifact, and it
// writes only when there is something to delete.
func (js *Store) RescrubForgotten(ctx context.Context, jobID string) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var forgotten, dirty bool
	var requestID string
	if err := tx.QueryRowContext(ctx, `SELECT forgotten_at IS NOT NULL, work_request_id,
		EXISTS(SELECT 1 FROM events WHERE job_id = ?1 AND kind NOT IN ('job.forgotten'))
		OR EXISTS(SELECT 1 FROM attempts WHERE job_id = ?1)
		OR EXISTS(SELECT 1 FROM validation_reports WHERE job_id = ?1)
		OR EXISTS(SELECT 1 FROM human_actions WHERE job_id = ?1)
		OR EXISTS(SELECT 1 FROM notification_intents WHERE job_id = ?1)
		OR EXISTS(SELECT 1 FROM artifact_publications WHERE job_id = ?1)
		OR EXISTS(SELECT 1 FROM identifiers i JOIN jobs j ON j.work_request_id = i.work_request_id WHERE j.id = ?1)
		FROM jobs WHERE id = ?1`, jobID).Scan(&forgotten, &requestID, &dirty); err != nil {
		return err
	}
	if !forgotten || !dirty {
		return nil
	}
	traces, err := tx.QueryContext(ctx, `SELECT at, kind, detail_json FROM events
		WHERE job_id = ? AND kind IN ('job.forgotten') ORDER BY seq`, jobID)
	if err != nil {
		return err
	}
	type trace struct{ at, kind, detail string }
	var kept []trace
	for traces.Next() {
		var t trace
		if err := traces.Scan(&t.at, &t.kind, &t.detail); err != nil {
			_ = traces.Close()
			return err
		}
		kept = append(kept, t)
	}
	if err := errors.Join(traces.Err(), traces.Close()); err != nil {
		return err
	}
	if err := scrubJobTx(ctx, tx, jobID, requestID); err != nil {
		return err
	}
	for _, t := range kept {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, ?, ?)`, jobID, t.at, t.kind, t.detail); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const expiredHistorySQL = `j.forgotten_at IS NULL AND j.updated_at < ?
 AND j.state IN ('imported','unavailable','failed','cancelled')
		   AND NOT EXISTS (SELECT 1 FROM artifact_publications p WHERE p.job_id = j.id)
		   AND NOT EXISTS (SELECT 1 FROM human_actions h WHERE h.job_id = j.id AND h.status = 'open')
		   AND NOT EXISTS (SELECT 1 FROM publication_watches w WHERE w.job_id = j.id AND w.enabled = 1)
		   AND NOT EXISTS (SELECT 1 FROM exports e WHERE e.job_id = j.id AND e.kind = 'zotio_apply'
		                    AND json_extract(e.result_json, '$.status') IN ('in_progress', 'ambiguous'))
		   AND NOT EXISTS (SELECT 1 FROM delivery_requests d WHERE d.job_id = j.id
		                    AND d.state IN ('submitted', 'pending', 'unknown_outcome'))
`

func (js *Store) ExpiredHistory(ctx context.Context, before time.Time, limit int) ([]string, error) {
	return queryStrings(ctx, js.S.DB(), `
		SELECT j.id FROM jobs j
 WHERE `+expiredHistorySQL+`
		 ORDER BY j.updated_at LIMIT ?`, store.FormatTime(before), limit)
}

// deliveredCopiesTx lists files papio wrote outside its data directory.
func deliveredCopiesTx(ctx context.Context, tx *sql.Tx, jobID string) ([]string, error) {
	paths, err := queryStrings(ctx, tx, `
		SELECT receipt_path FROM managed_filings WHERE job_id = ?1 AND state = 'filed' AND receipt_path <> ''
		UNION SELECT path FROM exports WHERE job_id = ?1 AND kind = 'bundle' AND COALESCE(path, '') <> '' ORDER BY 1`, jobID)
	if paths == nil {
		paths = []string{}
	}
	return paths, err
}

func queryStrings(ctx context.Context, q dbtx, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, strings.TrimSpace(value))
	}
	return out, rows.Err()
}
