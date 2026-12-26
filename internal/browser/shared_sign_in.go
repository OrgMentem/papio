// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"log"

	"papio/internal/job"
)

// sharedSignInEvidence names the evidence that lets every paper of one
// institution profile ride a completed sign-in on its own surface, or "" while
// the sign-in is not shared (job.SharedSignInPredicate). Admission, the
// held-elsewhere gate, the bind, the route and the claim request all ask this
// one question, because a paper that one of them admits and another refuses
// builds a tab only to tear it down.
//
// A read failure answers "not shared": the paper stays parked, as it was.
func (b *Bridge) sharedSignInEvidence(ctx context.Context, profile *job.InstitutionProfile) string {
	if profile == nil {
		return ""
	}
	evidence, err := b.jobs.SharedSignIn(ctx, profile.ID, profile.Revision)
	if err != nil {
		log.Printf("papio: reading whether the institution's sign-in is shared: %v", err)
		return ""
	}
	return evidence
}
