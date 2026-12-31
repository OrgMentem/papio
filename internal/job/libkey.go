// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"

	"papio/internal/store"
)

// Persist only the route class. Third Iron article identifiers are ephemeral.
const (
	LibKeyHandoffDetail   = "Open the library's LibKey full text with 'papio actions open'."
	LibKeyLandingDetail   = "Open the library's LibKey article page with 'papio actions open'."
	LibKeyResolverDetail  = "Open the library's LibKey resolver with 'papio actions open'."
	OpenURLFallbackDetail = "LibKey did not deliver the paper. Open the library resolver with 'papio actions open'."
	LibKeyFallbackReason  = "libkey_fallback"
	OAFallbackReason      = "oa_handoff_fallback"
	// OAAlternativeReason starts the attempt of an open-access handoff that
	// follows an ended browser route on the same job.
	OAAlternativeReason = "oa_alternative"
)

// An ended open-access browser route is recorded under one of these events:
// the first when the library route follows it, the second when none can. The
// detail names the route by OARouteKey, never by its URL.
const (
	OAHandoffFallbackEvent = "browser.oa_handoff_fallback"
	OARouteSpentEvent      = "browser.oa_route_spent"
)

// OARouteKey names an open-access browser route by the address it opens. Two
// sources that list one address share one route, unlike resolver.Candidate.Key.
func OARouteKey(target string) string {
	sum := sha256.Sum256([]byte(target))
	return hex.EncodeToString(sum[:16])
}

// ParkOpenAccessHandoff parks a job on an open-access browser handoff. When a
// browser route already ended in the current attempt, the handoff starts a new
// attempt in the same transaction. Without one it would inherit the ended
// route's drive epoch, safety latch and candidate, and never be offered.
func (js *Store) ParkOpenAccessHandoff(ctx context.Context, jobID, from, actionDetail string, detail map[string]any) error {
	return js.parkWithHumanAction(ctx, jobID, from, StateAwaitingHuman, "openurl_handoff", actionDetail, detail, Access(false, "anti_bot"),
		func(tx *sql.Tx, now string) error {
			var ended bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events
				WHERE job_id=? AND kind IN (?,?,?) AND seq > (SELECT COALESCE(MAX(seq),0) FROM events
					WHERE job_id=? AND kind='job.retry_requested'))`,
				jobID, noEntitlementRequeueEventKind, OAHandoffFallbackEvent, OARouteSpentEvent, jobID).Scan(&ended); err != nil || !ended {
				return err
			}
			return insertEventTx(ctx, tx, jobID, now, "job.retry_requested", map[string]any{"reason": OAAlternativeReason})
		})
}

func IsLibKeyHandoff(detail string) bool {
	return detail == LibKeyHandoffDetail || detail == LibKeyLandingDetail || detail == LibKeyResolverDetail
}

// HandoffAccess leaves the blocker empty for unknown authentication.
func HandoffAccess(detail string) AccessClassification {
	if IsLibKeyHandoff(detail) {
		return Access(false, "")
	}
	return Access(true, "paywall")
}

// BindLibraryRoute records what this attempt will open, not what an earlier
// lookup suggested. A refresh can outlive the action that requested it.
func (js *Store) BindLibraryRoute(ctx context.Context, action *HumanAction, detail string) error {
	return bindLibraryRoute(ctx, js.S.DB(), action, detail)
}

// SelectLibraryRoute stages the classification for admission without writing it.
func (action *HumanAction) SelectLibraryRoute(detail string) {
	access := HandoffAccess(detail)
	action.Detail, action.RequiresAuth, action.BlockedBy = detail, access.requiresAuth, access.blockedBy
}

func bindLibraryRoute(ctx context.Context, db dbtx, action *HumanAction, detail string) error {
	if action.Detail == detail {
		var current bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM human_actions
			WHERE id=? AND revision=? AND job_id=? AND kind='openurl_handoff' AND status='open')`,
			action.ID, action.Revision, action.JobID).Scan(&current)
		if err != nil {
			return err
		}
		if !current {
			return ErrConflict
		}
		return nil
	}
	next := *action
	next.SelectLibraryRoute(detail)
	result, err := db.ExecContext(ctx, `UPDATE human_actions
		SET detail=?, requires_auth=?, blocked_by=?, revision=revision+1
		WHERE id=? AND revision=? AND job_id=? AND kind='openurl_handoff' AND status='open' AND detail=?`,
		detail, next.RequiresAuth, next.BlockedBy, action.ID, action.Revision, action.JobID, action.Detail)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrConflict
	}
	*action = next
	action.Revision++
	return nil
}

// AdvanceLibKey switches the action and the materialization attempt together.
// A late outcome cannot replace a newer action or reopen a resolved job.
func (js *Store) AdvanceLibKey(ctx context.Context, action HumanAction, next, failure string) (bool, error) {
	return js.advanceLibraryAction(ctx, action, next, failure, LibKeyFallbackReason, "", false)
}

// AdvanceBlockedHandoff retires the exact surface and replaces its action in
// one transaction. A failed admission leaves the manual route intact. Like a
// switch of institution, it starts no effect, so another job's effect does not
// hold it back (resolverFallbackGate).
func (js *Store) AdvanceBlockedHandoff(ctx context.Context, action HumanAction, next, failure, binding string) (bool, error) {
	reason := OAFallbackReason
	if IsLibKeyHandoff(action.Detail) {
		reason = LibKeyFallbackReason
	}
	return js.advanceLibraryAction(ctx, action, next, failure, reason, binding, true)
}

func (js *Store) advanceLibraryAction(ctx context.Context, action HumanAction, next, failure, reason, binding string, blocked bool) (bool, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	result, err := tx.ExecContext(ctx, `UPDATE human_actions SET status='resolved', resolved_at=? WHERE id=? AND revision=? AND job_id=? AND kind='openurl_handoff' AND status='open' AND detail=?`, now, action.ID, action.Revision, action.JobID, action.Detail)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if blocked {
		if binding != "" {
			if changed, err := abandonMaterializationClaimByBindingTx(ctx, tx, binding, now); err != nil || !changed {
				return false, err
			}
			if err := releaseEntryLeasesForBindingsTx(ctx, tx, []string{binding}, failure, now); err != nil {
				return false, err
			}
		}
		var eligible bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs j
			WHERE j.id=? AND j.state='awaiting_human' AND json_extract(j.policy_json,'$.access_mode')='delegated'
			AND NOT EXISTS (SELECT 1 FROM events e WHERE e.job_id=j.id AND
				(e.kind='browser.no_entitlement_requeue' OR
				(e.kind='job.retry_requested' AND json_extract(e.detail_json,'$.reason')=?)))
			`+resolverFallbackGate+`)`, publisherRetryGateArgs(now, action.JobID, reason)...).Scan(&eligible)
		if err != nil || !eligible {
			return false, err
		}
		if _, err := releaseEntryLeasesTx(ctx, tx, heldByJobPredicate, []any{action.JobID, action.JobID},
			clearBindingUnlessEffect, failure, now); err != nil {
			return false, err
		}
		if reason == OAFallbackReason {
			// An open-access handoff keeps its address on the second line.
			_, target, _ := strings.Cut(action.Detail, "\n")
			if err := insertEventTx(ctx, tx, action.JobID, now, OAHandoffFallbackEvent,
				map[string]any{"reason": failure, "route_key": OARouteKey(target)}); err != nil {
				return false, err
			}
		}
	}
	if _, err := js.OpenHumanActionTx(ctx, tx, action.JobID, "openurl_handoff", next, now, HandoffAccess(next)); err != nil {
		return false, err
	}
	if err := insertEventTx(ctx, tx, action.JobID, now, "job.retry_requested", map[string]any{"reason": reason, "failure": failure}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
