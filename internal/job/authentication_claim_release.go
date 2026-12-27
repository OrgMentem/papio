// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"papio/internal/store"
)

// AuthenticationClaimReservedEvent and AuthenticationClaimReleasedEvent
// bracket one occupancy of an institution's single sign-in entry. Both are
// written on the job that holds the entry, in the same transaction as the
// lease change, so the cost of a hold (how long, why it ended, how many
// papers waited behind it) can be counted from the store. Measured
// 2026-12-10: a 30-minute hold left no record of which caller ended it.
const (
	AuthenticationClaimReservedEvent = "browser.authentication_claim_reserved"
	AuthenticationClaimReleasedEvent = "browser.authentication_claim_released"
)

// Reasons an AuthenticationClaimReleasedEvent names. A provider outcome that
// ends the owner's drive (no_entitlement, ui_changed, rate_limited, cancelled,
// ...) is recorded under the outcome's own name.
const (
	ClaimReleaseOwnerClosed         = "owner_closed"
	ClaimReleaseJobTerminal         = "job_terminal"
	ClaimReleaseLeftAwaitingHuman   = "left_awaiting_human"
	ClaimReleaseReservationDeadline = "reservation_deadline"
	ClaimReleaseBindDeadline        = "bind_deadline"
	ClaimReleaseSurfaceStranded     = "surface_stranded"
	ClaimReleaseSurfaceRetired      = "surface_retired"
	ClaimReleaseSurfaceLost         = "surface_lost"
	ClaimReleaseClaimExpired        = "claim_expired"
	ClaimReleaseHolderFenced        = "holder_fenced"
	ClaimReleaseParkedForHuman      = "parked_for_human"
	ClaimReleaseHolderCannotBind    = "holder_cannot_bind"
	ClaimReleaseSignInRevoked       = "sign_in_revoked"
	ClaimReleaseOperatorOpen        = "operator_open"
)

// entryBindingRetention decides what a release does with the binding that
// occupied the entry.
type entryBindingRetention int

const (
	// clearBindingUnlessEffect drops the occupying binding, except while that
	// binding still holds an unresolved institutional effect permit. A kept
	// binding on an `expired` row is what makes
	// reserveAuthenticationEntryLeaseTx refuse every replacement until the
	// effect settles (claim-observation-protocol.md §4.5), so a release that
	// races an in-flight provider action defers the next owner instead of
	// handing the entry over, and frees it on its own once the permit settles.
	clearBindingUnlessEffect entryBindingRetention = iota
	// keepBinding leaves the binding and tab hint as they are. The reservation
	// deadline uses it: a lapsed reservation's surface may still be live.
	keepBinding
	// awaitSurfaceReconcile keeps the binding and gives the expired row a
	// deadline, FencedSurfaceReconcileBound from now. The holder fence uses it:
	// a holder session that was fenced or lost reported nothing, so its
	// sign-in tab may still be open, and replacing the entry at once can put a
	// second sign-in tab on the institution. Until the current holder
	// reconciles its surfaces (SettleFencedEntrySurfaces), the tab's own
	// owner_closed arrives, or the deadline passes, Reserve refuses every
	// replacement.
	awaitSurfaceReconcile
)

// FencedSurfaceReconcileBound bounds how long a holder-fenced entry waits for
// the current holder to reconcile its surfaces before it is free anyway, so a
// browser that never reconnects cannot hold the institution. The extension
// runs exactly one reconcile pass per handshake, right after hello_ack, so a
// browser that is connected answers within one poll; the bound is the same
// window AuthenticationEntryBindDeadline gives a grant -> open -> bind round
// trip, which a reconnect handshake fits with two orders of magnitude to
// spare.
const FencedSurfaceReconcileBound = AuthenticationEntryBindDeadline

// releaseEntryLeasesTx ends every live (reserved or human) entry occupancy the
// predicate selects, and writes one AuthenticationClaimReleasedEvent naming
// reason on the job that held each one. It returns how many it released.
//
// Every transition of an entry out of reserved or human goes through here, so
// no path can end a hold without recording it. Each row is updated under its
// own lease id and state, so a replacement that ran between the read and the
// write is never retired by a predicate written for its predecessor.
func releaseEntryLeasesTx(ctx context.Context, q dbtx, predicate string, args []any, retention entryBindingRetention, reason, nowText string) (int, error) {
	if strings.TrimSpace(reason) == "" {
		return 0, errors.New("authentication claim release requires a reason")
	}
	rows, err := q.QueryContext(ctx, authenticationEntryLeaseSelect+
		` WHERE state IN ('reserved','human') AND (`+predicate+`)`, args...)
	if err != nil {
		return 0, err
	}
	var leases []AuthenticationEntryLease
	for rows.Next() {
		l, err := scanAuthenticationEntryLease(rows.Scan)
		if err != nil {
			_ = rows.Close()
			return 0, err
		}
		leases = append(leases, l)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	released := 0
	for _, l := range leases {
		inFlight, err := institutionalEffectInFlightTx(ctx, q, l.OwnerBindingID)
		if err != nil {
			return released, err
		}
		update := `UPDATE authentication_entry_leases
			   SET state='expired', lease_until=NULL, entitled_at=NULL,
			       owner_binding_id=NULL, owner_tab_hint=NULL, updated_at=?
			 WHERE authentication_claim_id=? AND lease_id=? AND state=?`
		updateArgs := []any{nowText, l.AuthenticationClaimID, l.LeaseID, string(l.State)}
		switch {
		case retention == awaitSurfaceReconcile && l.OwnerBindingID != "":
			update = `UPDATE authentication_entry_leases
			   SET state='expired', lease_until=?, entitled_at=NULL, updated_at=?
			 WHERE authentication_claim_id=? AND lease_id=? AND state=?`
			updateArgs = append([]any{store.FormatTime(time.Now().UTC().Add(FencedSurfaceReconcileBound))}, updateArgs...)
		case retention == keepBinding || inFlight:
			update = `UPDATE authentication_entry_leases
			   SET state='expired', lease_until=NULL, entitled_at=NULL, updated_at=?
			 WHERE authentication_claim_id=? AND lease_id=? AND state=?`
		}
		res, err := q.ExecContext(ctx, update, updateArgs...)
		if err != nil {
			return released, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return released, err
		}
		if n == 0 {
			continue
		}
		if err := recordAuthenticationClaimReleasedTx(ctx, q, l, inFlight, reason, nowText); err != nil {
			return released, err
		}
		released++
	}
	return released, nil
}

// recordAuthenticationClaimReleasedTx writes the released event for one
// occupancy that has just ended. waiting counts the other papers whose
// eligible candidate shares this entry: the papers the hold was costing.
func recordAuthenticationClaimReleasedTx(ctx context.Context, q dbtx, l AuthenticationEntryLease, effectInFlight bool, reason, nowText string) error {
	owner := l.HumanOwnerID
	if owner == "" {
		owner = l.OwnerID
	}
	var waiting int64
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT bc.job_id) FROM browser_candidates bc
		JOIN institution_profiles p
		  ON p.id=bc.institution_profile_id AND p.revision=bc.institution_profile_revision
		WHERE p.authentication_claim_id=? AND bc.status='eligible' AND bc.job_id<>?
		  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.id=bc.job_id
		        AND j.state IN ('cancelled','failed','imported','ready','unavailable'))`,
		l.AuthenticationClaimID, owner).Scan(&waiting); err != nil {
		return err
	}
	return insertClaimEventTx(ctx, q, owner, AuthenticationClaimReleasedEvent, map[string]any{
		"claim_id":         l.AuthenticationClaimID,
		"reason":           reason,
		"state":            string(l.State),
		"bound":            l.OwnerBindingID != "",
		"effect_in_flight": effectInFlight,
		"waiting":          waiting,
	}, nowText)
}

func insertClaimEventTx(ctx context.Context, q dbtx, jobID, kind string, detail map[string]any, nowText string) error {
	encoded, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", kind, err)
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, ?, ?)`,
		jobID, nowText, kind, string(encoded)); err != nil {
		return fmt.Errorf("recording %s: %w", kind, err)
	}
	return nil
}

// releaseEntryLeasesForBindingsTx frees every institution slot whose
// occupying binding has just been retired, naming why. Binding ids are minted
// per claim and globally unique, so a binding alone is an exact fence.
//
// A retired claim's surface is gone by definition, and §4.5's unbounded
// human-paced window is earned by a BOUND surface - so without this, a claim
// that dies unobserved (its tab closed while the extension was reloading, a
// browser crash, a kill -9) leaves the entry `human` with a NULL deadline
// naming a dead tab: held forever, blocking every sibling, with nothing left
// alive to report the loss. Measured live 2026-08-20: the operator closed
// papio's tab group during an extension reload, no listener survived to report
// it, and the claim's own expiry left the library slot occupied.
//
// A binding that still holds an unresolved institutional effect keeps the
// entry occupied until the effect settles (clearBindingUnlessEffect).
func releaseEntryLeasesForBindingsTx(ctx context.Context, q dbtx, bindings []string, reason, nowText string) error {
	return releaseEntryLeasesForBindingsWithTx(ctx, q, bindings, clearBindingUnlessEffect, reason, nowText)
}

// releaseEntryLeasesForFencedBindingsTx is the holder fence's release: the
// fenced session reported nothing about its surfaces, so each entry waits for
// the current holder's reconcile (awaitSurfaceReconcile).
func releaseEntryLeasesForFencedBindingsTx(ctx context.Context, q dbtx, bindings []string, nowText string) error {
	return releaseEntryLeasesForBindingsWithTx(ctx, q, bindings, awaitSurfaceReconcile, ClaimReleaseHolderFenced, nowText)
}

func releaseEntryLeasesForBindingsWithTx(ctx context.Context, q dbtx, bindings []string, retention entryBindingRetention, reason, nowText string) error {
	for _, binding := range bindings {
		if strings.TrimSpace(binding) == "" {
			continue
		}
		if _, err := releaseEntryLeasesTx(ctx, q, `owner_binding_id=?`, []any{binding},
			retention, reason, nowText); err != nil {
			return err
		}
	}
	return nil
}

// fencedSurfacePendingPredicate selects an expired entry still waiting for its
// holder-fenced surface to be reconciled (awaitSurfaceReconcile).
const fencedSurfacePendingPredicate = `state='expired' AND lease_until IS NOT NULL
	AND owner_binding_id IS NOT NULL AND owner_binding_id<>''`

// SettleFencedEntrySurfaces applies the current holder's reconcile to entries
// a holder fence left waiting on their surface. reported is every binding the
// request listed. A listed binding is a tab that is still open: its entry
// stays held, for at most StrandedBoundEntryGrace, until its owner_closed
// arrives. An unlisted binding is a surface the browser no longer has, so its
// entry is freed at once - but only when omittedAreGone, that is when the
// request is the browser's complete list, because the extension pages a long
// list and a binding missing from one page may be on the next. It returns how
// many entries it freed.
func (js *Store) SettleFencedEntrySurfaces(ctx context.Context, reported []string, omittedAreGone bool, now time.Time) (int, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	nowText := store.FormatTime(now)
	held := store.FormatTime(now.Add(StrandedBoundEntryGrace))
	for _, binding := range reported {
		if strings.TrimSpace(binding) == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE authentication_entry_leases
			   SET lease_until=?, updated_at=?
			 WHERE `+fencedSurfacePendingPredicate+` AND owner_binding_id=? AND lease_until < ?`,
			held, nowText, binding, held); err != nil {
			return 0, err
		}
	}
	freed := 0
	if omittedAreGone {
		query := `UPDATE authentication_entry_leases
			   SET lease_until=NULL, owner_binding_id=NULL, owner_tab_hint=NULL, updated_at=?
			 WHERE ` + fencedSurfacePendingPredicate
		args := []any{nowText}
		for _, binding := range reported {
			query += ` AND owner_binding_id<>?`
			args = append(args, binding)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		freed = int(n)
	}
	return freed, tx.Commit()
}

// clearFencedEntrySurfaceTx frees an entry a holder fence left waiting on the
// surface an owner_closed observation now reports gone.
func clearFencedEntrySurfaceTx(ctx context.Context, q dbtx, bindingID, nowText string) error {
	_, err := q.ExecContext(ctx, `UPDATE authentication_entry_leases
		   SET lease_until=NULL, owner_binding_id=NULL, owner_tab_hint=NULL, updated_at=?
		 WHERE `+fencedSurfacePendingPredicate+` AND owner_binding_id=?`, nowText, bindingID)
	return err
}

// releaseAuthenticationEntryLeasesForBindingsTx is releaseEntryLeasesForBindingsTx
// for callers that retire a surface without a more specific reason.
func releaseAuthenticationEntryLeasesForBindingsTx(ctx context.Context, q dbtx, bindings []string, nowText string) error {
	return releaseEntryLeasesForBindingsTx(ctx, q, bindings, ClaimReleaseSurfaceRetired, nowText)
}

// heldByJobPredicate selects the sign-in a job holds and has not turned into a
// shared one: its own reservation, or its own returned sign-in that never
// reached an entitled landing. An entitled sign-in is excluded, because the
// papers admitted on it are reading behind it on their own bindings, and the
// owner's drive ending says nothing about the session they share.
const heldByJobPredicate = `(state='reserved' AND owner_id=?)
	OR (state='human' AND human_owner_id=? AND COALESCE(entitled_at,'')='')`

// ReleaseAuthenticationClaimsHeldByJob ends the sign-in jobID holds because the
// job's drive ended without an entitled landing (spec agent-actions-v2 §7
// item 3), and records reason on the job. It returns how many it released.
//
// The waiters are admissible on the next scheduling pass: the entry is left
// `expired`, which automatic admission replaces through a fresh reservation
// for exactly one of them. A stale or repeated report cannot release a newer
// holder, because the predicate names this job as the owner.
func (js *Store) ReleaseAuthenticationClaimsHeldByJob(ctx context.Context, jobID, reason string) (int, error) {
	if strings.TrimSpace(jobID) == "" {
		return 0, errors.New("job is required")
	}
	return js.releaseEntryLeases(ctx, heldByJobPredicate, []any{jobID, jobID}, reason, store.Now())
}

// RetireDepartedAuthenticationEntryLeases releases every sign-in whose owner
// job has left its handoff through an exit (requeued for rediscovery or
// parked to retry later) without an entitled landing. It returns how many it
// released.
//
// A browser sign-in serves a paper waiting on a human handoff. Once the paper
// waits on nothing in the browser, its reservation holds the institution for
// no one: the papers behind it stayed parked until the reservation lapsed.
// RetireTerminalAuthenticationEntryLeases covers terminal owners; this covers
// the rest. An entitled sign-in stays shared, and an unresolved institutional
// effect keeps its entry until it settles.
//
// Only resolving and retry_wait are exits. Every other state a paper reaches
// from awaiting_human can return to it with its sign-in tab still open:
// validating (a supplied or adopted PDF that fails validation re-parks),
// fetching, and needs_review (a rejected review re-parks). Those keep the
// entry until validated success (terminal), an explicit handoff exit, or a
// confirmed surface loss.
func (js *Store) RetireDepartedAuthenticationEntryLeases(ctx context.Context, now time.Time) (int, error) {
	return js.releaseEntryLeases(ctx, `COALESCE(entitled_at,'')=''
		AND EXISTS (
		  SELECT 1 FROM jobs j
		   WHERE j.id = COALESCE(NULLIF(authentication_entry_leases.human_owner_id,''), authentication_entry_leases.owner_id)
		     AND j.state IN ('resolving','retry_wait')
		)
		AND NOT EXISTS (
		  SELECT 1 FROM effect_permits p
		   WHERE p.binding_id = COALESCE(authentication_entry_leases.owner_binding_id,'')
		     AND p.effect_kind='institutional'
		     AND p.status IN ('held','unknown_completion')
		)`, nil, ClaimReleaseLeftAwaitingHuman, store.FormatTime(now))
}

// releaseEntryLeases is releaseEntryLeasesTx in its own transaction, so each
// release and the event that records it commit together.
func (js *Store) releaseEntryLeases(ctx context.Context, predicate string, args []any, reason, nowText string) (int, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	released, err := releaseEntryLeasesTx(ctx, tx, predicate, args, clearBindingUnlessEffect, reason, nowText)
	if err != nil {
		return 0, err
	}
	return released, tx.Commit()
}

// InstitutionalEffectInFlight reports whether a binding still holds an
// unresolved institutional effect permit. An `expired` entry whose binding
// does is still occupied: no replacement may take it until the effect settles.
func (js *Store) InstitutionalEffectInFlight(ctx context.Context, bindingID string) (bool, error) {
	return institutionalEffectInFlightTx(ctx, js.S.DB(), bindingID)
}

// renewMaterializationClaimForBindingTx extends the live claim of a surface
// whose owner is demonstrably still at a real sign-in page, so reconciliation
// does not abandon it and close the tab under the human. Fenced on the
// binding, the current holder generation and a lease that has not already
// lapsed; anything else is a silent no-op, because the entry renewal it rides
// with has already been decided.
func renewMaterializationClaimForBindingTx(ctx context.Context, q dbtx, bindingID string, holderGeneration int64, leaseUntil time.Time, nowText string) error {
	if strings.TrimSpace(bindingID) == "" || leaseUntil.IsZero() {
		return nil
	}
	_, err := q.ExecContext(ctx, `UPDATE materialization_claims SET lease_until=?, updated_at=?
		WHERE binding_id=? AND browser_holder_generation=?
		  AND phase IN ('claimed','bound','route_issued','navigated')
		  AND lease_until IS NOT NULL AND lease_until > ? AND lease_until < ?`,
		store.FormatTime(leaseUntil), nowText, bindingID, holderGeneration, nowText, store.FormatTime(leaseUntil))
	return err
}
