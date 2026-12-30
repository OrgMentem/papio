// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"database/sql"
	"errors"

	"papio/internal/store"
)

// An authorization for either unique key must agree on the entire issue.
// A legacy event without a tab is not proof, even when the tab is zero.
const institutionalAuthorizationKey = `a.job_id=p.job_id AND (
	json_extract(a.detail_json,'$.permit_id')=p.id
	OR json_extract(a.detail_json,'$.institutional_request_id')=p.institutional_request_id
	OR (json_extract(a.detail_json,'$.claim_id')=p.claim_id
	 AND json_extract(a.detail_json,'$.binding_id')=p.binding_id
	 AND json_extract(a.detail_json,'$.effect_ordinal')=p.effect_ordinal))`

const institutionalAuthorizationMatches = `json_extract(a.detail_json,'$.permit_id') IS p.id
	AND json_extract(a.detail_json,'$.claim_id') IS p.claim_id
	AND json_extract(a.detail_json,'$.binding_id') IS p.binding_id
	AND json_extract(a.detail_json,'$.effect_ordinal') IS p.effect_ordinal
	AND json_extract(a.detail_json,'$.institutional_request_id') IS p.institutional_request_id
	AND json_type(a.detail_json,'$.handoff_id') IS 'integer'
	AND json_type(a.detail_json,'$.tab_id') IS 'integer'
	AND json_type(a.detail_json,'$.route_issuance_ordinal') IS 'integer'`

type institutionalRouteIssue struct {
	tabID, routeOrdinal, handoffID int64
}

func institutionalRouteIssueTx(ctx context.Context, tx *sql.Tx, permitID, kind string) (institutionalRouteIssue, error) {
	var issue institutionalRouteIssue
	err := tx.QueryRowContext(ctx, `SELECT min(json_extract(a.detail_json,'$.tab_id')),
		min(json_extract(a.detail_json,'$.route_issuance_ordinal')), min(json_extract(a.detail_json,'$.handoff_id'))
		FROM effect_permits p JOIN events a ON `+institutionalAuthorizationKey+`
		WHERE p.id=? AND a.kind=?
		HAVING count(*)=1 AND min(`+institutionalAuthorizationMatches+`)`, permitID, kind).
		Scan(&issue.tabID, &issue.routeOrdinal, &issue.handoffID)
	if errors.Is(err, sql.ErrNoRows) {
		return issue, ErrEffectPermitStale
	}
	return issue, err
}

// Both the request and the claim/binding/ordinal identify a unique permit.
// A result disagreeing on either key disputes a return. So does a positive
// browser observation, even if reconciliation left the permit held.
const institutionalPermitEvidence = `e.job_id=p.job_id AND (
	(e.kind IN ('browser.institutional_effect_observed','effect_permit.override')
	 AND json_extract(e.detail_json,'$.permit_id')=p.id)
	OR (e.kind='browser.institutional_effect_result' AND (
		json_extract(e.detail_json,'$.permit_id')=p.id
		OR json_extract(e.detail_json,'$.institutional_request_id')=p.institutional_request_id
		OR (json_extract(e.detail_json,'$.claim_id')=p.claim_id
		 AND json_extract(e.detail_json,'$.binding_id')=p.binding_id
		 AND json_extract(e.detail_json,'$.effect_ordinal')=p.effect_ordinal))))`

// Every permit needs an uncontested unused return. A historical return leaves
// the claim route_issued: expiry can retire it, but acquisition still requires
// bound. A replacement tab need not have the tab ID of an earlier return.
const noSpentInstitutionalPermit = `NOT EXISTS (
	SELECT 1 FROM effect_permits p WHERE p.claim_id=m.id
	AND (m.phase NOT IN ('bound','route_issued') OR p.binding_id<>m.binding_id
	 OR p.status<>'settled' OR NOT (
		SELECT count(*)=1 AND min(e.kind='browser.institutional_effect_result'
		 AND json_extract(e.detail_json,'$.outcome') IS 'unused'
		 AND json_extract(e.detail_json,'$.claim_id') IS p.claim_id
		 AND json_extract(e.detail_json,'$.binding_id') IS p.binding_id
		 AND json_extract(e.detail_json,'$.effect_ordinal') IS p.effect_ordinal
		 AND json_extract(e.detail_json,'$.institutional_request_id') IS p.institutional_request_id
		 AND (SELECT count(*)=1 AND min(` + institutionalAuthorizationMatches + `
			AND json_extract(a.detail_json,'$.tab_id') IS json_extract(e.detail_json,'$.tab_id')
			AND json_extract(a.detail_json,'$.route_issuance_ordinal') IS json_extract(e.detail_json,'$.route_issuance_ordinal'))
			FROM events a WHERE a.kind='browser.institutional_effect_authorized' AND ` + institutionalAuthorizationKey + `))
		FROM events e WHERE ` + institutionalPermitEvidence + `)))`

// A returned permit cannot be a download producer or a route replay.
func institutionalPermitReturned(ctx context.Context, tx *sql.Tx, permitID string) (bool, error) {
	var returned bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM effect_permits p JOIN events e ON `+institutionalPermitEvidence+`
		WHERE p.id=? AND e.kind='browser.institutional_effect_result'
		  AND json_extract(e.detail_json,'$.outcome')='unused')`, permitID).Scan(&returned)
	return returned, err
}

// ReturnUnusedInstitutionalRoute accepts the current holder's explicit proof
// that it never dispatched this route. Only a current claim can return to
// bound. After cancellation, reconnect or expiry, commit the exact result but report
// stale: neither the old request nor the binding gains authority.
func (js *Store) ReturnUnusedInstitutionalRoute(ctx context.Context, id EffectPermitIdentity, generation, routeOrdinal, tabID int64) error {
	if id.Kind != Institutional || id.validate() != nil || generation < 0 || routeOrdinal < 1 || tabID < 0 {
		return ErrEffectPermitStale
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	where, args := identityWhere(id)
	permit, err := scanPermit(tx.QueryRowContext(ctx, permitSelect+` WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEffectPermitStale
	}
	if err != nil {
		return err
	}
	issue, err := institutionalRouteIssueTx(ctx, tx, permit.ID, "browser.institutional_effect_authorized")
	if err != nil {
		return err
	}
	if issue.tabID != tabID || issue.routeOrdinal != routeOrdinal {
		return ErrEffectPermitStale
	}
	now := store.Now()
	phase := "route_issued"
	if permit.Status == Settled {
		phase = "bound"
	}
	// The bridge negotiates the reporting holder. Check it against both
	// durable markers too: a newer generation cannot merely be asserted.
	var closed, sameTab, leased bool
	err = tx.QueryRowContext(ctx, `SELECT h.status<>'open' OR j.state='cancelled',
		m.tab_id=?, m.lease_until IS NULL OR m.lease_until>?
		FROM materialization_claims m
		JOIN browser_candidates c ON c.id=m.candidate_id
		JOIN institution_profiles p ON p.id=c.institution_profile_id
		JOIN jobs j ON j.id=c.job_id
		JOIN human_actions h ON h.job_id=j.id AND h.kind='openurl_handoff' AND h.id=?
		LEFT JOIN daemon_authority_key d ON d.singleton=1
		WHERE m.id=? AND m.binding_id=? AND m.browser_holder_generation=?
		  AND ?=max(m.browser_holder_generation,COALESCE(d.holder_generation,0),
			COALESCE(d.fenced_through_generation+1,0))
		  AND m.materialization_kind='browser_tab' AND m.phase=?
		  AND m.effect_ordinal=? AND m.route_issuance_ordinal=?
		  AND c.job_id=? AND c.safety_domain_id=? AND c.job_attempt_revision=?
		  AND (j.state IN ('awaiting_human','cancelled') OR h.status<>'open')
		  AND `+institutionalRouteCandidate,
		tabID, now, issue.handoffID, id.ClaimID, id.BindingID, permit.BrowserHolderGeneration,
		generation, phase, id.EffectOrdinal, routeOrdinal, id.JobID, permit.SafetyDomainID,
		permit.JobAttemptRevision).Scan(&closed, &sameTab, &leased)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEffectPermitStale
	}
	if err != nil {
		return err
	}
	historical := closed || generation != permit.BrowserHolderGeneration
	if !historical {
		// Expiry removes authority, but does not excuse a changed tab.
		if permit.Status != Settled && !sameTab {
			return ErrEffectPermitStale
		}
		historical = !leased || (permit.LeaseUntil != nil && store.FormatTime(*permit.LeaseUntil) <= now)
	}
	if historical {
		// Empty reconciliation can race a saved receipt on reconnect. Only
		// the explicit receipt can settle it, never the empty observation.
		if permit.Status != Held && permit.Status != UnknownCompletion {
			return ErrEffectPermitStale
		}
	} else if permit.Status != Settled && permit.Status != Held {
		return ErrEffectPermitStale
	}
	result := EffectPermitEvent{Kind: "browser.institutional_effect_result", Detail: map[string]any{
		"claim_id": id.ClaimID, "binding_id": id.BindingID, "effect_ordinal": id.EffectOrdinal,
		"institutional_request_id": id.InstitutionalRequestID, "route_issuance_ordinal": routeOrdinal,
		"tab_id": tabID, "outcome": "unused",
	}}
	var count int
	var detail string
	err = tx.QueryRowContext(ctx, `SELECT count(*), COALESCE(min(e.detail_json),'')
		FROM effect_permits p JOIN events e ON `+institutionalPermitEvidence+` WHERE p.id=?`, permit.ID).Scan(&count, &detail)
	if err != nil {
		return err
	}
	if permit.Status == Settled {
		expected, err := eventJSON(result)
		if err != nil {
			return err
		}
		if count != 1 || detail != expected {
			return ErrEffectPermitStale
		}
		return tx.Commit()
	}
	if count != 0 {
		return ErrEffectPermitStale
	}
	res, err := tx.ExecContext(ctx, `UPDATE effect_permits SET status='settled',updated_at=?
		WHERE id=? AND status=? AND (? OR lease_until>?)`, now, permit.ID, permit.Status, historical, now)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrEffectPermitStale
	}
	if err := appendPermitEvent(ctx, tx, id.JobID, now, result); err != nil {
		return err
	}
	if historical {
		if err := tx.Commit(); err != nil {
			return err
		}
		return ErrEffectPermitStale
	}
	res, err = tx.ExecContext(ctx, `UPDATE materialization_claims SET phase='bound',updated_at=?
		WHERE id=? AND binding_id=? AND browser_holder_generation=? AND phase='route_issued'
		  AND tab_id=? AND route_issuance_ordinal=? AND effect_ordinal=?`,
		now, id.ClaimID, id.BindingID, generation, tabID, routeOrdinal, id.EffectOrdinal)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrEffectPermitStale
	}
	return tx.Commit()
}
