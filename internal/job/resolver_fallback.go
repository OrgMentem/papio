// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"strings"

	"papio/internal/store"
)

const resolverFallbackReason = "resolver_fallback"

const ResolverDisconnected = "resolver_disconnected"

// resolverFallbackGate is publisherRetryGate, except that only this job's own
// unsettled effect holds it back. Every effect in the browser shares one lane,
// so another paper's download would otherwise end this paper's search with
// institutions untried. The switch starts no effect: the next institution
// still waits for the lane.
var resolverFallbackGate = strings.Replace(publisherRetryGate,
	"FROM effect_permits p WHERE p.status", "FROM effect_permits p WHERE p.job_id=j.id AND p.status", 1)

func resolverRouteEnded(outcome string) bool {
	switch outcome {
	case "no_entitlement", "document_delivery_available", "wrong_work", "ui_changed", ResolverDisconnected:
		return true
	default:
		return false
	}
}

// AdvanceResolver consumes the ended profile, never the next one. The action
// revision fences concurrent outcomes. The shrinking list survives restarts and
// cannot grow when a profile is added to the daemon configuration.
func (js *Store) AdvanceResolver(ctx context.Context, action HumanAction, current, next, detail, outcome string) (bool, error) {
	if current == next || next == "" || !resolverRouteEnded(outcome) {
		return false, nil
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := store.Now()
	result, err := tx.ExecContext(ctx, `UPDATE human_actions SET status='resolved',resolved_at=?
		WHERE id=? AND revision=? AND job_id=? AND kind='openurl_handoff' AND status='open' AND detail=?`, now, action.ID, action.Revision, action.JobID, action.Detail)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if outcome == ResolverDisconnected {
		// Even after restart, never move an accepted attempt or a claimed
		// surface. An earlier refusal does not own the replacement action.
		var owned bool
		if err := tx.QueryRowContext(ctx, `WITH attempts AS (
			SELECT COALESCE(MAX(seq),0) AS seq, COUNT(*)+1 AS revision FROM events
			WHERE job_id=? AND kind='job.retry_requested')
			SELECT EXISTS (SELECT 1 FROM events e, attempts a WHERE e.job_id=? AND e.seq>a.seq
				AND e.kind IN ('browser.job_accept','browser.provider_drive_epoch_started','browser.provider_outcome'))
			OR EXISTS (SELECT 1 FROM materialization_claims m JOIN browser_candidates c ON c.id=m.candidate_id
				JOIN attempts a ON a.revision=c.job_attempt_revision WHERE c.job_id=?)`,
			action.JobID, action.JobID, action.JobID).Scan(&owned); err != nil || owned {
			return false, err
		}
	}
	// A terms page is the user's own decision. While it is open, the job
	// stays with the institution that asked.
	result, err = tx.ExecContext(ctx, `UPDATE jobs AS j SET policy_json=json_set(
			json_remove(policy_json,(SELECT fullkey FROM json_each(j.policy_json,'$.resolver_choices') WHERE value=?)),
			'$.resolver',?),updated_at=?
		WHERE j.id=? AND j.state=? AND json_extract(j.policy_json,'$.access_mode')='delegated'
			AND json_extract(j.policy_json,'$.resolver')=?
			AND NOT EXISTS (SELECT 1 FROM human_actions a WHERE a.job_id=j.id AND a.status='open' AND a.kind='terms_acceptance_required')
			AND EXISTS (SELECT 1 FROM json_each(j.policy_json,'$.resolver_choices') WHERE value=?)
			AND EXISTS (SELECT 1 FROM json_each(j.policy_json,'$.resolver_choices') WHERE value=?)`+resolverFallbackGate,
		publisherRetryGateArgs(now, current, next, now, action.JobID, StateAwaitingHuman, current, current, next)...)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM route_memory_witnesses WHERE job_id=?`, action.JobID); err != nil {
		return false, err
	}
	// A sign-in at the ended institution is no longer the user's to do.
	// Left open, it would also stop the next institution's own fallback.
	if _, err = tx.ExecContext(ctx, `UPDATE human_actions SET status='resolved',resolved_at=?
		WHERE job_id=? AND status='open' AND kind='human_auth_required'`, now, action.JobID); err != nil {
		return false, err
	}
	if _, err = js.OpenHumanActionTx(ctx, tx, action.JobID, "openurl_handoff", detail, now, HandoffAccess(detail)); err != nil {
		return false, err
	}
	if err = insertEventTx(ctx, tx, action.JobID, now, "job.retry_requested", map[string]any{"reason": resolverFallbackReason, "failure": outcome}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
