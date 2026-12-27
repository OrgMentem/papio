// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"time"

	"papio/internal/job"
	"papio/internal/store"
)

type focusPriority struct {
	claimID string
	until   time.Time
}

func (b *Bridge) expiredEntryOccupied(ctx context.Context, lease *job.AuthenticationEntryLease) bool {
	if lease.OwnerBindingID == "" {
		return false
	}
	if lease.LeaseUntil != "" && lease.LeaseUntil > store.Now() {
		return true
	}
	inFlight, err := b.jobs.InstitutionalEffectInFlight(ctx, lease.OwnerBindingID)
	return err == nil && inFlight
}

// A scheduler page has at most one paper per domain. Keep a pending focus
// across pages, but start its bounded priority only when it can actually take
// the entry. Time behind another sign-in is not time spent ignoring an offer.
func (b *Bridge) focusedAuthenticationClaims(ctx context.Context, scheduled []job.BrowserCandidateDescriptor, handoff map[string]job.HumanAction) map[string]bool {
	for _, c := range scheduled {
		if !b.focusPending[c.JobID] || !handoffNeedsSignIn(handoff[c.JobID]) {
			continue
		}
		profile, err := b.jobs.GetInstitutionProfile(ctx, c.InstitutionProfileID)
		if err != nil || profile == nil || profile.TombstonedAt != "" || profile.Revision != c.InstitutionProfileRevision || profile.AuthenticationClaimID == "" {
			continue
		}
		if b.focusPriorityFrom[c.JobID].claimID != profile.AuthenticationClaimID {
			b.focusPriorityFrom[c.JobID] = focusPriority{claimID: profile.AuthenticationClaimID}
		}
	}
	now := b.now()
	focused := map[string]bool{}
	for id, priority := range b.focusPriorityFrom {
		if !b.focusPending[id] || !handoffNeedsSignIn(handoff[id]) {
			delete(b.focusPriorityFrom, id)
			continue
		}
		if !priority.until.IsZero() && !now.Before(priority.until) {
			continue
		}
		lease, found, err := b.jobs.GetAuthenticationEntryLease(ctx, priority.claimID)
		if err != nil {
			continue
		}
		if found && (lease.State != job.AuthenticationEntryLeaseExpired || lease.OwnerYielding) && lease.OwnerID == id {
			// This request already had its turn. A new open resets priority.
			priority.until = now
			b.focusPriorityFrom[id] = priority
			continue
		}
		if found && (lease.State != job.AuthenticationEntryLeaseExpired || b.expiredEntryOccupied(ctx, lease)) {
			continue
		}
		if priority.until.IsZero() {
			priority.until = now.Add(job.AuthenticationEntryBindDeadline)
			b.focusPriorityFrom[id] = priority
		}
		focused[priority.claimID] = true
	}
	return focused
}
