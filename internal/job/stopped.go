// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"papio/internal/store"
	"papio/internal/work"
)

// This file holds the rules every way out of a stopped job shares: who already
// holds its paper, and what a job papio reopened for a supplied PDF goes back
// to.

// workClaims names one job's paper. A job holds the paper under every key in
// held; another job wants the same paper when one of its sought keys is among
// them. The canonical identifier decides, so two chapters that share a book's
// ISBN stay distinct: an ISBN counts only for a work that has nothing stronger.
// A PMCID counts only for a work that has nothing else, because one given beside
// another identifier may be unconfirmed (IdentifierNamesWork).
func workClaims(requestID string, w work.Work) (sought, held []string) {
	request := "request:" + requestID
	sought, held = []string{request}, []string{request}
	identified := w
	identified.Title = ""
	if w.DOI+w.ArXiv+w.PMID+w.OpenAlex+w.ISBN != "" {
		identified.PMCID = ""
	}
	canonical := identified.Describe()
	if identified.HasIdentifier() {
		sought = append(sought, canonical)
	}
	for kind, value := range map[string]string{"doi": w.DOI, "arxiv": w.ArXiv, "pmid": w.PMID, "pmcid": identified.PMCID, "openalex": w.OpenAlex, "isbn": w.ISBN} {
		if key := kind + ":" + value; value != "" && (kind != "isbn" || key == canonical) {
			held = append(held, key)
		}
	}
	return sought, held
}

// PaperClaims records which papers a run of jobs has already taken, by the
// rule WorkHolder applies to the stored jobs.
type PaperClaims map[string]string

// Holder names the job that already took row's paper, or "".
func (claims PaperClaims) Holder(row *Row) string {
	sought, _ := workClaims(row.WorkRequestID, row.Work)
	for _, key := range sought {
		if id, ok := claims[key]; ok {
			return id
		}
	}
	return ""
}

// Take records that row has taken its paper.
func (claims PaperClaims) Take(row *Row) {
	_, held := workClaims(row.WorkRequestID, row.Work)
	for _, key := range held {
		claims[key] = row.ID
	}
}

// PaperHeldError names the other job that has, or is getting, a job's paper.
type PaperHeldError struct {
	JobID string
	State string
}

func (e *PaperHeldError) Error() string {
	if e.Delivered() {
		return fmt.Sprintf("job %s already has this paper (%s)", e.JobID, e.State)
	}
	return fmt.Sprintf("job %s is already getting this paper (%s)", e.JobID, e.State)
}

// Unwrap makes a held paper a state conflict.
func (e *PaperHeldError) Unwrap() error { return ErrConflict }

// Delivered reports that the holder has the paper, not only a claim on it.
func (e *PaperHeldError) Delivered() bool {
	return e.State == StateReady || e.State == StateImported
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// WorkHolder returns the other job that has or is getting jobID's paper, a
// delivered one first, or nil. A stopped job (unavailable, failed, cancelled)
// holds nothing.
func (js *Store) WorkHolder(ctx context.Context, jobID string) (*PaperHeldError, error) {
	return workHolder(ctx, js.S.DB(), jobID)
}

func workHolder(ctx context.Context, q rowQueryer, jobID string) (*PaperHeldError, error) {
	var holder PaperHeldError
	err := q.QueryRowContext(ctx, `
		WITH me AS (SELECT id, work_request_id FROM jobs WHERE id = ?),
		mine AS (
			SELECT i.kind, i.value FROM identifiers i JOIN me ON me.work_request_id = i.work_request_id
			WHERE `+IdentifierNamesWork+`
			ORDER BY CASE i.kind WHEN 'doi' THEN 1 WHEN 'arxiv' THEN 2 WHEN 'pmid' THEN 3 WHEN 'pmcid' THEN 4 WHEN 'openalex' THEN 5 ELSE 6 END
			LIMIT 1)
		SELECT j.id, j.state FROM jobs j, me
		WHERE j.id <> me.id AND j.state NOT IN (?, ?, ?)
		  AND (j.work_request_id = me.work_request_id OR j.work_request_id IN (
			SELECT i.work_request_id FROM mine JOIN identifiers i ON i.kind = mine.kind AND i.value = mine.value
			WHERE `+IdentifierNamesWork+` AND (i.kind <> 'isbn' OR NOT EXISTS (
				SELECT 1 FROM identifiers s WHERE s.work_request_id = i.work_request_id AND s.kind <> 'isbn'))))
		ORDER BY j.state IN (?, ?) DESC, j.created_at DESC
		LIMIT 1`,
		jobID, StateUnavailable, StateFailed, StateCancelled, StateReady, StateImported).Scan(&holder.JobID, &holder.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &holder, nil
}

// liveJobSharingRequest returns a conflict when another live job holds jobID's
// request id: jobs_active_per_request lets no second one become live.
func liveJobSharingRequest(ctx context.Context, q rowQueryer, jobID string) error {
	var holder PaperHeldError
	err := q.QueryRowContext(ctx, `
		SELECT o.id, o.state FROM jobs j
		JOIN jobs o ON o.work_request_id = j.work_request_id AND o.id <> j.id
		WHERE j.id = ? AND o.state NOT IN (?, ?, ?, ?, ?) LIMIT 1`,
		jobID, StateReady, StateImported, StateUnavailable, StateFailed, StateCancelled).Scan(&holder.JobID, &holder.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &holder
}

// unavailableReopenedEvent records, in the transaction that reopens an
// unavailable job, the outcome the job goes back to if the attempt fails. It
// outlives the process, so a later attempt, a review rejection and daemon
// startup can all restore it.
const unavailableReopenedEvent = "job.unavailable_reopened"

type unavailableReopening struct {
	TerminalReason string `json:"terminal_reason"`
	// AdvisoryID is the open conservative-mode advisory the reopen cancelled,
	// or 0.
	AdvisoryID int64 `json:"advisory_id"`
	// SettledAt is the job's updated_at before the reopen. Restoring it keeps
	// the date of the automatic re-check.
	SettledAt string `json:"settled_at"`
}

// ReopenUnavailableTx parks an unavailable job at awaiting_human, claimed by
// owner, because a person brought the one thing it lacked: a PDF they have.
// Like Retry and the browser_rejected redrive it is a dedicated operator edge
// outside the allowed table, whose terminal states stay closed to every
// ordinary Transition. A job whose paper another job already delivered is a
// PaperHeldError; any other state is ErrConflict.
func (js *Store) ReopenUnavailableTx(ctx context.Context, tx *sql.Tx, jobID, reason, owner string, lease time.Duration, now string) error {
	var reopening unavailableReopening
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(terminal_reason, ''), updated_at FROM jobs WHERE id = ? AND state = ?`,
		jobID, StateUnavailable).Scan(&reopening.TerminalReason, &reopening.SettledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: job %s not in state %s", ErrConflict, jobID, StateUnavailable)
	}
	if err != nil {
		return err
	}
	holder, err := workHolder(ctx, tx, jobID)
	if err != nil {
		return err
	}
	if holder != nil && holder.Delivered() {
		return holder
	}
	if err := liveJobSharingRequest(ctx, tx, jobID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE jobs SET state = ?, updated_at = ?, retry_at = NULL, terminal_reason = NULL,
		       selected_candidate_id = NULL, artifact_sha256 = NULL,
		       lease_owner = ?, lease_expires_at = ?
		 WHERE id = ? AND state = ?`,
		StateAwaitingHuman, now, owner, store.FormatTime(time.Now().Add(lease)), jobID, StateUnavailable)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("%w: job %s not in state %s", ErrConflict, jobID, StateUnavailable)
	}
	// The conservative-mode advisory is the one action that stays open on an
	// unavailable job, and no later transition closes it. See Retry.
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM human_actions WHERE job_id = ? AND kind = ? AND status = 'open' ORDER BY id LIMIT 1`,
		jobID, InformationalActionKind).Scan(&reopening.AdvisoryID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if reopening.AdvisoryID != 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE human_actions SET status = 'cancelled', resolved_at = ? WHERE job_id = ? AND kind = ? AND status = 'open'`,
			now, jobID, InformationalActionKind); err != nil {
			return err
		}
	}
	for kind, detail := range map[string]any{
		unavailableReopenedEvent: reopening,
		"job.transition":         map[string]any{"reason": reason, "from": StateUnavailable, "to": StateAwaitingHuman},
	} {
		raw, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, ?, ?)`, jobID, now, kind, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

// openReopeningTx returns what jobID's reopening must restore while the
// attempt has produced nothing that lasts, or nil. A later terminal state, an
// accepted review, or an explicit retry or redrive ends it.
func openReopeningTx(ctx context.Context, tx *sql.Tx, jobID string) (*unavailableReopening, error) {
	var seq int64
	var raw string
	err := tx.QueryRowContext(ctx,
		`SELECT seq, detail_json FROM events WHERE job_id = ? AND kind = ? ORDER BY seq DESC LIMIT 1`,
		jobID, unavailableReopenedEvent).Scan(&seq, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ended bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE job_id = ? AND seq > ? AND (
		kind = 'job.retry_requested' OR (kind = 'job.transition' AND (
			json_extract(detail_json, '$.to') IN (?, ?, ?, ?, ?)
			OR json_extract(detail_json, '$.reason') IN ('review_accepted', 'operator_redrive')))))`,
		jobID, seq, StateReady, StateImported, StateUnavailable, StateFailed, StateCancelled).Scan(&ended); err != nil || ended {
		return nil, err
	}
	reopening := &unavailableReopening{}
	if err := json.Unmarshal([]byte(raw), reopening); err != nil {
		return nil, fmt.Errorf("decoding the reopening of job %s: %w", jobID, err)
	}
	return reopening, nil
}

// settleReopenedTx returns a reopened job in state from to unavailable, as the
// reopen found it: its reason, its settle time and its advisory. Every other
// open action closes.
func settleReopenedTx(ctx context.Context, tx *sql.Tx, jobID, from string, reopening *unavailableReopening, detail map[string]any, now string) error {
	payload := map[string]any{"from": from, "to": StateUnavailable}
	for key, value := range detail {
		payload[key] = value
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE jobs SET state = ?, updated_at = ?, retry_at = NULL, terminal_reason = ?,
		       selected_candidate_id = NULL, artifact_sha256 = NULL,
		       lease_owner = NULL, lease_expires_at = NULL
		 WHERE id = ? AND state = ?`,
		StateUnavailable, reopening.SettledAt, nullable(reopening.TerminalReason), jobID, from)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("%w: job %s not in state %s", ErrConflict, jobID, from)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)`, jobID, now, string(raw)); err != nil {
		return err
	}
	if err := closeTerminalHumanActions(ctx, tx, jobID, StateUnavailable, now); err != nil {
		return err
	}
	return reopenAdvisoryTx(ctx, tx, reopening)
}

func reopenAdvisoryTx(ctx context.Context, tx *sql.Tx, reopening *unavailableReopening) error {
	if reopening.AdvisoryID == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE human_actions SET status = 'open', resolved_at = NULL, revision = revision + 1 WHERE id = ? AND status = 'cancelled'`,
		reopening.AdvisoryID)
	return err
}

// RestoreReopenedUnavailable puts a job ReopenUnavailableTx reopened back to
// unavailable after an attempt that came to nothing, and reports whether it
// did. It leaves alone a job that waits on a review, one with a journaled
// publication, and one another attempt holds. owner is this attempt's claim;
// "" means no claim can be live, as at daemon startup.
func (js *Store) RestoreReopenedUnavailable(ctx context.Context, jobID, owner string, detail map[string]any) (bool, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	var state string
	err = tx.QueryRowContext(ctx, `
		SELECT state FROM jobs j
		WHERE id = ? AND state IN (?, ?, ?, ?, ?)
		  AND (? = '' OR lease_owner IS NULL OR lease_owner = ? OR lease_expires_at < ?)
		  AND NOT EXISTS (SELECT 1 FROM artifact_publications p WHERE p.job_id = j.id)`,
		jobID, StateAwaitingHuman, StateResolving, StateFetching, StateValidating, StateRetryWait,
		owner, owner, now).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	reopening, err := openReopeningTx(ctx, tx, jobID)
	if err != nil || reopening == nil {
		return false, err
	}
	if err := settleReopenedTx(ctx, tx, jobID, state, reopening, detail, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// RestoreInterruptedSupplies restores every reopened job a stopped daemon left
// mid-attempt. Run it before anything can start a new attempt.
func (js *Store) RestoreInterruptedSupplies(ctx context.Context) error {
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT DISTINCT j.id FROM events e JOIN jobs j ON j.id = e.job_id
		WHERE e.kind = ? AND j.state IN (?, ?, ?, ?, ?)`,
		unavailableReopenedEvent, StateAwaitingHuman, StateResolving, StateFetching, StateValidating, StateRetryWait)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := js.RestoreReopenedUnavailable(ctx, id, "", map[string]any{"reason": "operator_supplied_pdf_interrupted"}); err != nil {
			return fmt.Errorf("restoring job %s: %w", id, err)
		}
	}
	return nil
}
