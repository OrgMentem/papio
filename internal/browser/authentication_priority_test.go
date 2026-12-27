// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"slices"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
)

// Force the expired owner to the front, independent of the cursor or the
// random candidate IDs. A single page need not include the focused waiter.
func signInPage(t *testing.T, f *claimReleaseFixture, candidates ...string) {
	t.Helper()
	page := job.CandidateSchedulePage{}
	for _, candidate := range candidates {
		page.Candidates = append(page.Candidates, schedulerDescriptor(t, f.jobs, candidate, "eligible"))
	}
	f.b.scheduleEligibleCandidates = func(context.Context, int, job.CandidateScheduleCursor) (job.CandidateSchedulePage, error) {
		return page, nil
	}
}

func lapseSignInGrant(t *testing.T, f *claimReleaseFixture) {
	t.Helper()
	if _, err := f.jobs.S.DB().Exec(`UPDATE authentication_entry_leases SET lease_until=? WHERE authentication_claim_id=?`,
		store.FormatTime(time.Now().Add(-time.Second)), f.claimID); err != nil {
		t.Fatal(err)
	}
}

func TestStalledAutomaticSignInYieldsWithinTheSamePoll(t *testing.T) {
	f := newClaimReleaseFixtureBound(t, "turn-automatic", false)
	signInPage(t, f, f.ownerCandidate, f.siblingCandidates[0], f.siblingCandidates[1])
	lapseSignInGrant(t, f)
	msgs := mustSync(t, f.b)
	if got := f.siblingOffers(msgs); !slices.Equal(got, []string{f.siblings[0]}) {
		t.Fatalf("offers after deadline = %v, want first waiting paper only", got)
	}
	if got := releaseReasons(t, f.jobs, f.owner); !slices.Equal(got, []string{job.ClaimReleaseBindDeadline}) {
		t.Fatalf("release reasons = %v, want one bind deadline", got)
	}
	for range 3 {
		if offersForJob(msgs, f.owner)+countJobOffersFor(msgs, f.owner) != 0 {
			t.Fatal("expired owner received another scaffold or a legacy offer")
		}
		msgs = mustSync(t, f.b)
	}
	if lease := f.lease(t); lease.OwnerID != f.siblings[0] || lease.State != job.AuthenticationEntryLeaseReserved {
		t.Fatalf("waiter lost the entry: %+v", lease)
	}
}

func TestStalledSignInYieldsToExplicitOpenAcrossPagesAndRetries(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixtureBound(t, "turn-explicit", false)
	// The old owner also has an outstanding focus. Neither that request nor
	// an explicit wire retry is a new operator open after the deadline.
	if queued, live, err := f.b.FocusHandoffs(ctx, []string{f.owner, f.siblings[0]}); err != nil || !live || queued != 2 {
		t.Fatalf("focus: queued=%d live=%v err=%v", queued, live, err)
	}
	now := f.b.now
	before := now().Add(-2 * job.AuthenticationEntryBindDeadline)
	f.b.now = func() time.Time { return before }
	signInPage(t, f, f.ownerCandidate, f.siblingCandidates[0], f.siblingCandidates[1])
	if got := f.siblingOffers(mustSync(t, f.b)); len(got) != 0 {
		t.Fatalf("offered during a live reservation: %v", got)
	}
	f.b.now = now
	signInPage(t, f, f.ownerCandidate, f.siblingCandidates[1])
	lapseSignInGrant(t, f)
	msgs := mustSync(t, f.b, inFrame(t, protocol.MsgAuthenticationClaimRequest, f.owner, protocol.AuthenticationClaimRequestPayload{
		RequestID: "turn-owner-retry", CandidateID: f.ownerCandidate, MaterializationKind: "browser_tab", Trigger: "explicit",
	}))
	if got := authClaimResponse(t, msgs); got.Outcome != "park" {
		t.Fatalf("replayed consult = %+v; want park", got)
	}
	if got := f.siblingOffers(msgs); len(got) != 0 || offersForJob(msgs, f.owner) != 0 {
		t.Fatalf("another paper took the off-page focus turn: %v", msgs)
	}
	signInPage(t, f, f.ownerCandidate, f.siblingCandidates[0], f.siblingCandidates[1])
	msgs = mustSync(t, f.b)
	if got := f.siblingOffers(msgs); !slices.Equal(got, []string{f.siblings[0]}) || offersForJob(msgs, f.owner) != 0 {
		t.Fatalf("expected only the explicit waiter: %v", msgs)
	}
	if focus := firstOfType(msgs, protocol.MsgHandoffFocus); focus == nil || focus.JobID != f.siblings[0] {
		t.Fatalf("wrong focus: %+v", focus)
	}
	grant := authClaimResponse(t, mustSync(t, f.b, inFrame(t, protocol.MsgAuthenticationClaimRequest, f.siblings[0], protocol.AuthenticationClaimRequestPayload{
		RequestID: "turn-waiter-consult", CandidateID: f.siblingCandidates[0], MaterializationKind: "browser_tab", Trigger: "explicit",
	})))
	if grant.Outcome != "open_new" {
		t.Fatalf("waiter could not open: %+v", grant)
	}
	binding := bindCandidate(t, f.b, f.siblings[0], f.siblingCandidates[0], "turn-waiter", 43)
	if got := f.lease(t); got.OwnerID != f.siblings[0] || got.OwnerBindingID != binding {
		t.Fatalf("waiter did not bind: %+v", got)
	}
}

func TestLatchedWrongWorkCannotReserveAheadOfWaiters(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixtureBound(t, "turn-latched", false)
	row, err := f.jobs.Get(ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	action, err := f.b.openHandoffForJob(ctx, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.jobs.RecordEvent(ctx, f.owner, providerLatchEventKind, map[string]any{
		"kind": "no_positive_effects", "safety_domain": actionSafetyDomain(f.cfg, *row, *action),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.jobs.ReleaseAuthenticationClaimsHeldByJob(ctx, f.owner, "wrong_work"); err != nil {
		t.Fatal(err)
	}
	signInPage(t, f, f.ownerCandidate, f.siblingCandidates[0], f.siblingCandidates[1])
	msgs := mustSync(t, f.b, inFrame(t, protocol.MsgAuthenticationClaimRequest, f.owner, protocol.AuthenticationClaimRequestPayload{
		RequestID: "turn-latched-retry", CandidateID: f.ownerCandidate, MaterializationKind: "browser_tab", Trigger: "explicit",
	}))
	if got := authClaimResponse(t, msgs); got.Outcome != "not_eligible" {
		t.Fatalf("delayed consult bypassed the latch: %+v", got)
	}
	if lease := f.lease(t); lease.OwnerID != f.siblings[0] || offersForJob(msgs, f.siblings[0]) != 1 {
		t.Fatalf("latched paper held the entry before its offer check: %+v, %v", lease, msgs)
	}
}
