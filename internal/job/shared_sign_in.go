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

// sharedSignInByEntitledLanding and sharedSignInBySessionConfirmed are the two
// ways one institution profile `p` shares a completed sign-in with all its
// papers. The first is a landing an adapter classified as entitled content.
//
// That needs an article page, which a route that stops at a resolver result or a
// database page never produces. So the second is a paper's own return from the
// identity provider (auth_returned, never the uncorrelated timing frame),
// followed by a keep-alive probe of this exact profile revision that was
// OBSERVED after the daemon received that return. A probe alone proves that the
// library's page reads signed in, not that a sign-in happened (ADR-0028,
// amendment 2026-10-14 item 2). It holds as long as fresh probes keep
// confirming it, whether or not the paper that signed in still has a tab.
const (
	sharedSignInByEntitledLanding = `EXISTS (
	SELECT 1 FROM authentication_entry_leases l
	 WHERE l.authentication_claim_id=p.authentication_claim_id
	   AND l.state='human' AND COALESCE(l.entitled_at,'')<>''
	   ` + sharedSignInSignedOutSince + `l.browser_holder_generation
	         AND gone.producer_observed_at > l.entitled_at)
	   ` + sharedSignInWallSince + `l.entitled_at
	     AND NOT EXISTS (SELECT 1 FROM events back WHERE back.job_id=wall.job_id
	           AND back.seq > wall.seq AND back.kind='browser.auth_returned'))
)`
	sharedSignInBySessionConfirmed = `EXISTS (
	SELECT 1 FROM institution_profiles sp
	  JOIN profile_evidence signin
	    ON signin.institution_profile_id=sp.id
	   AND signin.verdict='auth_returned' AND signin.source='auth_return'
	   AND signin.browser_holder_generation=` + currentHolderGeneration + `
	  JOIN profile_evidence probe
	    ON probe.institution_profile_id=p.id
	   AND probe.institution_profile_revision=p.revision
	   AND probe.browser_holder_generation=signin.browser_holder_generation
	   AND probe.verdict='warm_verified' AND probe.source='probe'
	   AND probe.producer_observed_at > signin.daemon_received_at
	   AND probe.daemon_received_at > ?
	 WHERE sp.authentication_claim_id=p.authentication_claim_id
	   ` + sharedSignInSignedOutSince + `signin.browser_holder_generation
	         AND gone.producer_observed_at > signin.daemon_received_at)
	   ` + sharedSignInWallSince + `signin.daemon_received_at
	     AND NOT EXISTS (SELECT 1 FROM events back WHERE back.job_id=wall.job_id
	           AND back.seq > wall.seq AND back.kind='browser.auth_returned'
	           AND back.at < probe.producer_observed_at))
)`

	currentHolderGeneration = `(SELECT holder_generation FROM daemon_authority_key WHERE singleton=1)`

	// The library's own page reading signed out ends what was shared before it.
	// The caller appends the holder generation and the time bound.
	sharedSignInSignedOutSince = `AND NOT EXISTS (
	     SELECT 1 FROM institution_profiles op
	       JOIN profile_evidence gone ON gone.institution_profile_id=op.id
	      WHERE op.authentication_claim_id=p.authentication_claim_id
	        AND gone.verdict='signed_out'
	        AND gone.browser_holder_generation=`

	// A sign-in page that a paper of the claim met on the surface it still has
	// ends what was shared before it, until that paper returns (the caller
	// appends that condition) or its surface goes: closing the tab abandons the
	// claim, so a dismissed paper holds nobody back. The one `?` is now.
	sharedSignInWallSince = `AND NOT EXISTS (
	     SELECT 1 FROM institution_profiles wp
	       JOIN browser_candidates wc ON wc.institution_profile_id=wp.id
	       JOIN materialization_claims wm ON wm.candidate_id=wc.id
	        AND wm.phase IN ('claimed','bound','route_issued','navigated')
	        AND (wm.lease_until IS NULL OR wm.lease_until > ?)
	       JOIN events wall ON wall.job_id=wc.job_id
	        AND wall.kind='browser.auth_pending' AND wall.at >= wm.created_at
	      WHERE wp.authentication_claim_id=p.authentication_claim_id
	        AND wall.at > `
)

// SharedSignInPredicate is the SQL condition under which every paper of an
// institution profile may ride a completed sign-in on its own surface. It
// expects the profile as `p`; its arguments are SharedSignInArgs. Admission,
// the held-elsewhere gate, the bind, the scheduler, the queue diagnosis and
// doctor all ask this one question.
const SharedSignInPredicate = `(` + sharedSignInByEntitledLanding + ` OR ` + sharedSignInBySessionConfirmed + `)`

// SharedSignInArgs are SharedSignInPredicate's arguments at now.
func SharedSignInArgs(now time.Time) []any {
	nowText := store.FormatTime(now)
	return []any{nowText, store.FormatTime(now.Add(-ProfileEvidenceTTL)), nowText}
}

// SharedSignIn names the evidence that shares a completed sign-in with every
// paper of one exact profile revision under the current browser holder
// generation, or "" while it is not shared. It is read-only and never transfers
// evidence between profiles that only share an authentication claim.
func (js *Store) SharedSignIn(ctx context.Context, profileID string, profileRevision int64) (string, error) {
	if strings.TrimSpace(profileID) == "" || profileRevision < 1 {
		return "", errors.New("shared sign-in requires an exact profile")
	}
	args := SharedSignInArgs(time.Now())
	args = append(args, profileID, profileRevision)
	var evidence string
	err := js.S.DB().QueryRowContext(ctx, `SELECT CASE
		WHEN `+sharedSignInByEntitledLanding+` THEN '`+SignInSharedByEntitledLanding+`'
		WHEN `+sharedSignInBySessionConfirmed+` THEN '`+SignInSharedBySessionConfirmed+`'
		ELSE '' END
		FROM institution_profiles p
		WHERE p.id=? AND p.revision=? AND (p.tombstoned_at IS NULL OR p.tombstoned_at='')`,
		args...).Scan(&evidence)
	return evidence, err
}
