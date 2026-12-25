// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ReopenedUnavailable is what reopening an unavailable job cleared, so a
// recovery that comes to nothing can put the settled outcome back.
type ReopenedUnavailable struct {
	TerminalReason string
	// AdvisoryID is the open conservative-mode advisory the reopen cancelled,
	// or 0.
	AdvisoryID int64
}

// ReopenUnavailableTx parks an unavailable job at awaiting_human because a
// person brought the one thing it lacked: a PDF they have. Like Retry and the browser_rejected redrive it
// is a dedicated operator edge outside the allowed table, whose terminal
// states stay closed to every ordinary Transition. Any other state is
// ErrConflict.
func (js *Store) ReopenUnavailableTx(ctx context.Context, tx *sql.Tx, jobID, reason, now string) (ReopenedUnavailable, error) {
	var reopened ReopenedUnavailable
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(terminal_reason, '') FROM jobs WHERE id = ? AND state = ?`,
		jobID, StateUnavailable).Scan(&reopened.TerminalReason)
	if errors.Is(err, sql.ErrNoRows) {
		return reopened, fmt.Errorf("%w: job %s not in state %s", ErrConflict, jobID, StateUnavailable)
	}
	if err != nil {
		return reopened, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE jobs SET state = ?, updated_at = ?, retry_at = NULL, terminal_reason = NULL,
		       selected_candidate_id = NULL, artifact_sha256 = NULL,
		       lease_owner = NULL, lease_expires_at = NULL
		 WHERE id = ? AND state = ?`, StateAwaitingHuman, now, jobID, StateUnavailable)
	if err != nil {
		return reopened, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return reopened, fmt.Errorf("%w: job %s not in state %s", ErrConflict, jobID, StateUnavailable)
	}
	// The conservative-mode advisory is the one action that stays open on an
	// unavailable job, and no later transition closes it. See Retry.
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM human_actions WHERE job_id = ? AND kind = ? AND status = 'open' ORDER BY id LIMIT 1`,
		jobID, InformationalActionKind).Scan(&reopened.AdvisoryID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return reopened, err
	}
	if reopened.AdvisoryID != 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE human_actions SET status = 'cancelled', resolved_at = ? WHERE job_id = ? AND kind = ? AND status = 'open'`,
			now, jobID, InformationalActionKind); err != nil {
			return reopened, err
		}
	}
	detail, err := json.Marshal(map[string]any{"reason": reason, "from": StateUnavailable, "to": StateAwaitingHuman})
	if err != nil {
		return reopened, err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)`, jobID, now, string(detail))
	return reopened, err
}

// RestoreUnavailableTx puts a job ReopenUnavailableTx reopened back to
// unavailable from from, with the terminal reason and the advisory it had. The
// transition closes any other open action.
func (js *Store) RestoreUnavailableTx(ctx context.Context, tx *sql.Tx, jobID, from string, reopened ReopenedUnavailable, detail map[string]any, now string) error {
	payload := map[string]any{"from": from, "to": StateUnavailable}
	for key, value := range detail {
		payload[key] = value
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := js.TransitionTx(ctx, tx, jobID, from, StateUnavailable, string(raw), TransitionTxConfig{}, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET terminal_reason = ? WHERE id = ?`,
		nullable(reopened.TerminalReason), jobID); err != nil {
		return err
	}
	if reopened.AdvisoryID == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE human_actions SET status = 'open', resolved_at = NULL, revision = revision + 1 WHERE id = ? AND status = 'cancelled'`,
		reopened.AdvisoryID)
	return err
}
