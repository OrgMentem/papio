// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"log"

	"papio/internal/job"
)

// sharedSignInEvidence names the evidence that lets every paper of one
// institution profile ride a completed sign-in on its own surface, or "" while
// the sign-in is not shared. Admission, the held-elsewhere gate and the bind
// all ask this one question, because a paper that one of them admits and
// another refuses builds a tab only to tear it down.
//
// A read failure answers "not shared": the paper stays parked, as it was.
func (b *Bridge) sharedSignInEvidence(ctx context.Context, lease *job.AuthenticationEntryLease, profile *job.InstitutionProfile) string {
	if lease == nil || profile == nil || lease.State != job.AuthenticationEntryLeaseHuman {
		return ""
	}
	if lease.EntitledAt != "" {
		return job.SignInSharedByEntitledLanding
	}
	confirmed, err := b.jobs.SignInConfirmedForProfile(ctx, lease.AuthenticationClaimID,
		profile.ID, profile.Revision, b.arbitration.generation())
	if err != nil {
		log.Printf("papio: reading whether the institution's sign-in is confirmed: %v", err)
		return ""
	}
	if !confirmed {
		return ""
	}
	return job.SignInSharedBySessionConfirmed
}
