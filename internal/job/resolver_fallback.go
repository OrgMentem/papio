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

// A returned sign-in can leave its action open through a local route
// change. A return before that action opened cannot finish it. A browser
// can also report a wall without an action; that wait lasts one attempt.
const resolverStepPending = `EXISTS (SELECT 1 FROM human_actions a
		WHERE a.job_id=j.id AND a.status='open' AND (
			a.kind='terms_acceptance_required' OR
			(a.kind='human_auth_required' AND COALESCE((SELECT e.kind FROM events e
				WHERE e.job_id=j.id AND e.at>=a.created_at AND (
					e.kind IN ('browser.auth_pending','browser.auth_returned') OR
					(e.kind='browser.provider_outcome' AND json_extract(e.detail_json,'$.outcome')='human_auth_required'))
				ORDER BY e.seq DESC LIMIT 1),'')<>'browser.auth_returned')))
	OR COALESCE((SELECT e.kind='browser.auth_pending' FROM events e WHERE e.job_id=j.id
		AND e.kind IN ('job.retry_requested','browser.auth_pending','browser.auth_returned')
		ORDER BY e.seq DESC LIMIT 1),0)`

// ResolverStepPending checks the user's step before the bridge retires a
// browser binding. AdvanceResolver checks it again under the write lock.
func (js *Store) ResolverStepPending(ctx context.Context, jobID string) (bool, error) {
	var pending bool
	err := js.S.DB().QueryRowContext(ctx, `SELECT `+resolverStepPending+` FROM jobs j WHERE j.id=?`, jobID).Scan(&pending)
	return pending, err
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
	defer func() { _ = tx.Rollback() }()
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
		// An outcome superseded before this attempt started belongs to
		// the previous route, even though both events follow the retry.
		var owned bool
		if err := tx.QueryRowContext(ctx, `WITH attempts AS (
			SELECT COALESCE(MAX(seq),0) AS seq, COUNT(*)+1 AS revision FROM events
			WHERE job_id=? AND kind='job.retry_requested')
			SELECT EXISTS (SELECT 1 FROM events e, attempts a WHERE e.job_id=? AND e.seq>a.seq
				AND (e.kind IN ('browser.job_accept','browser.provider_drive_epoch_started',
					'browser.auth_pending','browser.auth_returned','browser.download_started','browser.download_complete')
				OR (e.kind='browser.provider_outcome' AND NOT COALESCE((SELECT
					s.kind='browser.route_outcome_superseded' AND json_extract(s.detail_json,'$.outcome')=json_extract(e.detail_json,'$.outcome')
					FROM events s WHERE s.job_id=e.job_id AND s.seq>e.seq
						AND s.kind IN ('browser.provider_outcome','browser.route_outcome_superseded')
					ORDER BY s.seq LIMIT 1),0))))
			OR EXISTS (SELECT 1 FROM materialization_claims m JOIN browser_candidates c ON c.id=m.candidate_id
				JOIN attempts a ON a.revision=c.job_attempt_revision WHERE c.job_id=?)`,
			action.JobID, action.JobID, action.JobID).Scan(&owned); err != nil || owned {
			return false, err
		}
	}
	// Rediscovery marks the end of the whole institutional search, not
	// just the last attempt. A late browser must not reopen that search.
	//nolint:gosec // G202: both fragments are package constants.
	result, err = tx.ExecContext(ctx, `UPDATE jobs AS j SET policy_json=json_set(
			json_remove(policy_json,(SELECT fullkey FROM json_each(j.policy_json,'$.resolver_choices') WHERE value=?)),
			'$.resolver',?),updated_at=?
		WHERE j.id=? AND j.state=? AND json_extract(j.policy_json,'$.access_mode')='delegated'
			AND json_extract(j.policy_json,'$.resolver')=?
			AND NOT EXISTS (SELECT 1 FROM events e WHERE e.job_id=j.id AND e.kind='browser.no_entitlement_requeue')
			AND NOT (`+resolverStepPending+`)
			AND NOT EXISTS (SELECT 1 FROM human_actions a WHERE a.job_id=j.id AND a.status='open' AND a.kind<>'human_auth_required')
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
