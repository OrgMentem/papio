// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"strings"
	"time"

	"papio/internal/store"
)

// SignInSharedEvent is written on a paper that bound its own surface behind a
// sign-in another paper completed. Its detail names the evidence that shared
// the sign-in, so papers per sign-in can be counted from the store.
const SignInSharedEvent = "browser.sign_in_shared"

// Evidence a SignInSharedEvent names.
const (
	SignInSharedByEntitledLanding  = "entitled_landing"
	SignInSharedBySessionConfirmed = "session_confirmed"
)

// ConfirmedSignInPredicate is the SQL condition under which a completed
// institutional sign-in is confirmed for one institution profile. It expects
// the entry lease as `l` and the profile as `p`; its single `?` is the oldest
// receipt time that still counts (ConfirmedSignInCutoff).
//
// An entitled_landing needs a page an adapter classifies as an article, so a
// route that stops at a resolver result or a database page never produces one,
// however good the sign-in was. This is the second way to share the sign-in.
// Neither half is enough alone:
//
//   - auth_returned (state 'human') proves an identity-provider round trip;
//   - a keep-alive probe proves that the library's own page reads signed in,
//     not that the publisher route passes without a sign-in page (ADR-0028,
//     amendment 2026-10-14 item 2).
//
// So the probe must be received AFTER the return that made this entry human,
// under the same browser holder generation, for exactly this profile and
// revision. And one wall withdraws it: once any paper of the claim meets a
// sign-in page after that return, or the profile reads signed out, nothing is
// shared until a later return and then a later probe.
//
// The wall test reads browser.auth_pending events because no other row records
// every wall: a dependent's wall_observed is refused, the login gate is already
// open from the dependent's own bind, and the `unknown` evidence row is written
// once per job. The reserved event that began this occupancy bounds the scan.
const ConfirmedSignInPredicate = `l.state='human' AND EXISTS (
	SELECT 1 FROM profile_evidence signin
	  JOIN profile_evidence probe
	    ON probe.institution_profile_id=p.id
	   AND probe.institution_profile_revision=p.revision
	   AND probe.browser_holder_generation=l.browser_holder_generation
	   AND probe.verdict='warm_verified' AND probe.source='probe'
	   AND probe.daemon_received_at > signin.daemon_received_at
	   AND probe.daemon_received_at > ?
	 WHERE signin.observation_id=l.evidence_observation_id
	   AND signin.verdict='auth_returned'
	   AND signin.browser_holder_generation=l.browser_holder_generation
	   AND NOT EXISTS (
	     SELECT 1 FROM institution_profiles op
	       JOIN profile_evidence gone ON gone.institution_profile_id=op.id
	      WHERE op.authentication_claim_id=l.authentication_claim_id
	        AND gone.verdict='signed_out'
	        AND gone.browser_holder_generation=l.browser_holder_generation
	        AND gone.daemon_received_at > signin.daemon_received_at
	   )
	   AND NOT EXISTS (
	     SELECT 1 FROM institution_profiles wp
	       JOIN browser_candidates wc ON wc.institution_profile_id=wp.id
	       JOIN events wall ON wall.job_id=wc.job_id
	      WHERE wp.authentication_claim_id=l.authentication_claim_id
	        AND wall.kind='browser.auth_pending'
	        AND wall.seq > COALESCE((SELECT MAX(began.seq) FROM events began
	              WHERE began.job_id=l.owner_id
	                AND began.kind='` + AuthenticationClaimReservedEvent + `'), 0)
	        AND wall.at > signin.daemon_received_at
	        AND NOT EXISTS (
	          SELECT 1 FROM institution_profiles rp
	            JOIN profile_evidence again ON again.institution_profile_id=rp.id
	           WHERE rp.authentication_claim_id=l.authentication_claim_id
	             AND again.verdict='auth_returned'
	             AND again.browser_holder_generation=l.browser_holder_generation
	             AND again.daemon_received_at > wall.at
	             AND again.daemon_received_at < probe.daemon_received_at
	        )
	   )
)`

// ConfirmedSignInCutoff is ConfirmedSignInPredicate's argument at now.
func ConfirmedSignInCutoff(now time.Time) string {
	return store.FormatTime(now.Add(-ProfileEvidenceTTL))
}

// SignInConfirmedForProfile reports whether the completed sign-in on an
// authentication claim is confirmed for one exact profile revision under the
// current browser holder generation, so that the profile's other papers may
// proceed on their own surfaces. It is read-only and never transfers evidence
// between profiles that share a claim.
func (js *Store) SignInConfirmedForProfile(ctx context.Context, authenticationClaimID, profileID string, profileRevision, holderGeneration int64) (bool, error) {
	if strings.TrimSpace(authenticationClaimID) == "" || strings.TrimSpace(profileID) == "" ||
		profileRevision < 1 || holderGeneration < 0 {
		return false, errors.New("confirmed sign-in requires an exact fence")
	}
	var confirmed bool
	err := js.S.DB().QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM authentication_entry_leases l
		  JOIN institution_profiles p ON p.authentication_claim_id=l.authentication_claim_id
		 WHERE l.authentication_claim_id=? AND l.browser_holder_generation=?
		   AND p.id=? AND p.revision=? AND (p.tombstoned_at IS NULL OR p.tombstoned_at='')
		   AND `+ConfirmedSignInPredicate+`)`,
		authenticationClaimID, holderGeneration, profileID, profileRevision,
		ConfirmedSignInCutoff(time.Now())).Scan(&confirmed)
	return confirmed, err
}
