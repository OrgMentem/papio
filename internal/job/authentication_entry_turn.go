// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"time"

	"papio/internal/store"
)

// An unused grant gives the next turn to another paper, not to the first
// descriptor on the next scheduler page. The expired row and its release
// survive a restart. A new occupancy replaces that row, so the old owner can
// compete again after one turn. Bound the wait even if the sibling never asks.
func unboundEntryYieldsTx(ctx context.Context, q dbtx, l AuthenticationEntryLease, now time.Time) (bool, error) {
	if l.OwnerBindingID != "" || l.UpdatedAt <= store.FormatTime(now.Add(-AuthenticationEntryBindDeadline)) {
		return false, nil
	}
	// Do not trust the old waiting count: a sibling may have left, or reached
	// the claim step after the release. A wire retry (even an explicit one)
	// is not a new request from the operator. Compare event sequence, not time.
	var yield bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM events r
		WHERE r.job_id=? AND r.at=? AND r.kind=?
		  AND json_extract(r.detail_json,'$.claim_id')=?
		  AND json_extract(r.detail_json,'$.reason') IN (?,?)
		  AND json_extract(r.detail_json,'$.bound')=0
		  AND NOT EXISTS (
			SELECT 1 FROM events e WHERE e.job_id=r.job_id AND e.seq>r.seq
			 AND (e.kind='job.retry_requested' OR
			      (e.kind='handoff.opened' AND json_extract(e.detail_json,'$.principal')='cli'))
		  )
		  AND EXISTS (
			SELECT 1 FROM browser_candidates c
			JOIN institution_profiles p ON p.id=c.institution_profile_id AND p.revision=c.institution_profile_revision
			JOIN jobs j ON j.id=c.job_id AND j.state='awaiting_human'
			JOIN human_actions a ON a.job_id=j.id AND a.kind='openurl_handoff' AND a.status='open'
			WHERE p.authentication_claim_id=? AND p.tombstoned_at IS NULL AND c.job_id<>r.job_id
			  AND a.requires_auth=1 AND c.status IN ('eligible','claimed')
			  AND c.job_attempt_revision=1+(SELECT COUNT(*) FROM events e
			        WHERE e.job_id=c.job_id AND e.kind='job.retry_requested')
			  AND `+candidateRouteUnsuppressed+`
		  )
	)`, l.OwnerID, l.UpdatedAt, AuthenticationClaimReleasedEvent, l.AuthenticationClaimID,
		ClaimReleaseBindDeadline, ClaimReleaseReservationDeadline, l.AuthenticationClaimID).Scan(&yield)
	return yield, err
}
