// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// claimReleaseReasons lists the reasons of every released event on jobID.
func claimReleaseReasons(t *testing.T, js *Store, jobID string) []string {
	t.Helper()
	events, err := js.Events(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, event := range events {
		if event["kind"] != AuthenticationClaimReleasedEvent {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		reason, _ := detail["reason"].(string)
		reasons = append(reasons, reason)
	}
	return reasons
}

func reserveForTest(t *testing.T, js *Store, claimID, leaseID, ownerID string) {
	t.Helper()
	if _, err := js.ReserveAuthenticationEntryLease(context.Background(), AuthenticationEntryLeaseInput{
		AuthenticationClaimID: claimID, LeaseID: leaseID, OwnerID: ownerID,
		BrowserHolderGeneration: 5, LeaseUntil: time.Now().UTC().Add(30 * time.Minute),
	}); err != nil {
		t.Fatalf("reserve %s for %s: %v", claimID, ownerID, err)
	}
}

func leaseForTest(t *testing.T, js *Store, claimID string) *AuthenticationEntryLease {
	t.Helper()
	lease, found, err := js.GetAuthenticationEntryLease(context.Background(), claimID)
	if err != nil || !found {
		t.Fatalf("lease %s = %+v found=%v err=%v", claimID, lease, found, err)
	}
	return lease
}

// A job's exit releases only the sign-in that job holds and has not shared:
// another owner's reservation and an entitled sign-in other papers read
// behind are left alone, and the release names why on the owner.
func TestReleaseAuthenticationClaimsHeldByJobReleasesOnlyItsUnsharedSignIn(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	reserveForTest(t, js, "claim-held-a", "lease-held-a", "job-held-a")
	reserveForTest(t, js, "claim-held-b", "lease-held-b", "job-held-b")
	if _, err := js.S.DB().ExecContext(ctx, `
		INSERT INTO authentication_entry_leases
		  (authentication_claim_id, lease_id, owner_id, browser_holder_generation, state,
		   human_owner_id, entitled_at, created_at, updated_at)
		VALUES ('claim-held-entitled', 'lease-entitled', 'job-held-a', 5, 'human',
		        'job-held-a', '2026-12-10T08:00:00Z', '2026-12-10T08:00:00Z', '2026-12-10T08:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	released, err := js.ReleaseAuthenticationClaimsHeldByJob(ctx, "job-held-a", "no_entitlement")
	if err != nil || released != 1 {
		t.Fatalf("release held by job-held-a = %d, %v; want exactly its reservation", released, err)
	}
	if lease := leaseForTest(t, js, "claim-held-a"); lease.State != AuthenticationEntryLeaseExpired {
		t.Fatalf("job-held-a's reservation = %+v, want expired", lease)
	}
	if lease := leaseForTest(t, js, "claim-held-b"); lease.State != AuthenticationEntryLeaseReserved || lease.OwnerID != "job-held-b" {
		t.Fatalf("another owner's reservation = %+v, want untouched", lease)
	}
	if lease := leaseForTest(t, js, "claim-held-entitled"); lease.State != AuthenticationEntryLeaseHuman || lease.EntitledAt == "" {
		t.Fatalf("entitled sign-in = %+v, want it still shared", lease)
	}
	if reasons := claimReleaseReasons(t, js, "job-held-a"); !slices.Equal(reasons, []string{"no_entitlement"}) {
		t.Fatalf("released events on job-held-a = %v, want one naming no_entitlement", reasons)
	}

	// A repeated report finds nothing left to release and records nothing.
	if released, err := js.ReleaseAuthenticationClaimsHeldByJob(ctx, "job-held-a", "no_entitlement"); err != nil || released != 0 {
		t.Fatalf("repeated release = %d, %v; want 0", released, err)
	}
	if reasons := claimReleaseReasons(t, js, "job-held-a"); len(reasons) != 1 {
		t.Fatalf("released events after a repeat = %v, want still one", reasons)
	}
}

// A paper that left awaiting_human without finishing releases its unshared
// sign-in; a paper still awaiting a human, an entitled sign-in, and a surface
// with an institutional effect in flight keep theirs.
func TestRetireDepartedAuthenticationEntryLeases(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	newJob := func(name, state string) string {
		t.Helper()
		id, err := js.CreateRequest(ctx, name, testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
		if err != nil {
			t.Fatal(err)
		}
		if err := js.Transition(ctx, id, StateQueued, StateResolving, nil); err != nil {
			t.Fatal(err)
		}
		if state == StateAwaitingHuman {
			if err := js.Transition(ctx, id, StateResolving, StateAwaitingHuman, nil); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	waiting := newJob("wr_departed_waiting", StateAwaitingHuman)
	departed := newJob("wr_departed_gone", StateResolving)
	reserveForTest(t, js, "claim-departed-waiting", "lease-waiting", waiting)
	reserveForTest(t, js, "claim-departed-gone", "lease-gone", departed)

	if released, err := js.RetireDepartedAuthenticationEntryLeases(ctx, time.Now().UTC()); err != nil || released != 1 {
		t.Fatalf("departed sweep released %d, %v; want exactly the departed owner's", released, err)
	}
	if lease := leaseForTest(t, js, "claim-departed-waiting"); lease.State != AuthenticationEntryLeaseReserved {
		t.Fatalf("a paper still awaiting a human lost its sign-in: %+v", lease)
	}
	if lease := leaseForTest(t, js, "claim-departed-gone"); lease.State != AuthenticationEntryLeaseExpired {
		t.Fatalf("departed owner's sign-in = %+v, want expired", lease)
	}
	if reasons := claimReleaseReasons(t, js, departed); !slices.Equal(reasons, []string{ClaimReleaseLeftAwaitingHuman}) {
		t.Fatalf("released events on the departed owner = %v", reasons)
	}

	// An entitled sign-in stays shared even after its owner departs.
	entitledOwner := newJob("wr_departed_entitled", StateResolving)
	if _, err := js.S.DB().ExecContext(ctx, `
		INSERT INTO authentication_entry_leases
		  (authentication_claim_id, lease_id, owner_id, browser_holder_generation, state,
		   human_owner_id, entitled_at, created_at, updated_at)
		VALUES ('claim-departed-entitled', 'lease-entitled', ?, 5, 'human',
		        ?, '2026-12-10T08:00:00Z', '2026-12-10T08:00:00Z', '2026-12-10T08:00:00Z')`,
		entitledOwner, entitledOwner); err != nil {
		t.Fatal(err)
	}
	// A departed owner whose surface still holds an institutional effect
	// keeps the entry until the effect settles.
	effectOwner, candidateID := seedJobAndCandidate(t, js, "departed-effect")
	authorizeEffectPermitJob(t, js, effectOwner)
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 5, JobAttemptRevision: 1,
		InstitutionProfileRevision: 1, RouteRevision: 1, MaterializationKind: "browser_tab",
		LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	reserveForTest(t, js, "claim-departed-effect", "lease-effect", effectOwner)
	if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx, "claim-departed-effect", effectOwner, 5, claim.BindingID, 3); err != nil {
		t.Fatal(err)
	}
	insertHeldInstitutionalPermit(t, js, "departed-effect-permit", effectOwner, claim.ID, claim.BindingID)
	if err := js.Transition(ctx, effectOwner, StateAwaitingHuman, StateResolving, nil); err != nil {
		t.Fatal(err)
	}

	if released, err := js.RetireDepartedAuthenticationEntryLeases(ctx, time.Now().UTC()); err != nil || released != 0 {
		t.Fatalf("departed sweep released %d, %v; want nothing shared or in flight", released, err)
	}
	if _, err := js.S.DB().ExecContext(ctx, `UPDATE effect_permits SET status='settled' WHERE id='departed-effect-permit'`); err != nil {
		t.Fatal(err)
	}
	if released, err := js.RetireDepartedAuthenticationEntryLeases(ctx, time.Now().UTC()); err != nil || released != 1 {
		t.Fatalf("departed sweep after the effect settled released %d, %v; want 1", released, err)
	}
	if lease := leaseForTest(t, js, "claim-departed-entitled"); lease.State != AuthenticationEntryLeaseHuman {
		t.Fatalf("entitled sign-in after its owner departed = %+v, want it still shared", lease)
	}
}

func insertHeldInstitutionalPermit(t *testing.T, js *Store, id, jobID, claimID, bindingID string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := js.S.DB().ExecContext(context.Background(), `
		INSERT INTO effect_permits
		  (id, job_id, job_attempt_revision, browser_holder_generation, safety_domain_id, effect_kind,
		   claim_id, binding_id, effect_ordinal, institutional_request_id, status, lease_until, created_at, updated_at)
		VALUES (?, ?, 1, 5, 'domain', 'institutional', ?, ?, 1, ?, 'held', ?, ?, ?)`,
		id, jobID, claimID, bindingID, "institutional-request-"+id,
		now.Add(time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

// An exit that races an institutional effect on the owner's own surface ends
// the occupancy at once (and says so), but keeps the binding on the row, so
// no replacement takes the entry until the effect settles. The queue diagnosis
// reads the same rule.
func TestOutcomeReleaseWithEffectInFlightDefersTheNextOwner(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	ownerID, candidateID := seedJobAndCandidate(t, js, "release-effect")
	authorizeEffectPermitJob(t, js, ownerID)
	const claimID = "release-effect-profile-claim"
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 5, JobAttemptRevision: 1,
		InstitutionProfileRevision: 1, RouteRevision: 1, MaterializationKind: "browser_tab",
		LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	reserveForTest(t, js, claimID, "lease-release-effect", ownerID)
	if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx, claimID, ownerID, 5, claim.BindingID, 9); err != nil {
		t.Fatal(err)
	}
	insertHeldInstitutionalPermit(t, js, "release-effect-permit", ownerID, claim.ID, claim.BindingID)

	// A sibling eligible behind the same sign-in, for the queue diagnosis.
	sibling, err := js.CreateRequest(ctx, "wr_release_effect_sibling", testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	seedCandidate(t, js, sibling, "release-effect-profile", "release-effect-sibling-candidate")

	if err := js.RetireMaterializationBindingAfterOutcome(ctx, ownerID, claim.BindingID, "no_entitlement"); err != nil {
		t.Fatal(err)
	}
	lease := leaseForTest(t, js, claimID)
	if lease.State != AuthenticationEntryLeaseExpired || lease.OwnerBindingID != claim.BindingID {
		t.Fatalf("lease after the exit = %+v, want ended with the in-flight binding kept", lease)
	}
	events, err := js.Events(ctx, ownerID)
	if err != nil {
		t.Fatal(err)
	}
	var detail map[string]any
	for _, event := range events {
		if event["kind"] == AuthenticationClaimReleasedEvent {
			detail, _ = event["detail"].(map[string]any)
		}
	}
	if detail["reason"] != "no_entitlement" || detail["effect_in_flight"] != true || detail["bound"] != true ||
		detail["waiting"] != float64(1) {
		t.Fatalf("released event = %+v, want no_entitlement, bound, effect in flight, one paper waiting", detail)
	}
	blocker, err := js.HandoffQueueBlocker(ctx, sibling, true)
	if err != nil || blocker == nil || blocker.JobID != ownerID {
		t.Fatalf("queue blocker while the effect is in flight = %+v, %v; want the owner", blocker, err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: claimID, LeaseID: "lease-next", OwnerID: sibling,
		BrowserHolderGeneration: 5, LeaseUntil: time.Now().UTC().Add(30 * time.Minute),
	}); !errors.Is(err, ErrAuthenticationEntryLeaseBusy) {
		t.Fatalf("reserve while the retired surface's effect is in flight err=%v, want busy", err)
	}

	if _, err := js.S.DB().ExecContext(ctx, `UPDATE effect_permits SET status='settled' WHERE id='release-effect-permit'`); err != nil {
		t.Fatal(err)
	}
	if blocker, err := js.HandoffQueueBlocker(ctx, sibling, true); err != nil || blocker != nil {
		t.Fatalf("queue blocker after the effect settled = %+v, %v; want none", blocker, err)
	}
	next, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: claimID, LeaseID: "lease-next", OwnerID: sibling,
		BrowserHolderGeneration: 5, LeaseUntil: time.Now().UTC().Add(30 * time.Minute),
	})
	if err != nil || next.OwnerID != sibling || next.OwnerBindingID != "" {
		t.Fatalf("reserve after the effect settled = %+v, %v; want a fresh reservation for the sibling", next, err)
	}
	if reasons := claimReleaseReasons(t, js, ownerID); !slices.Equal(reasons, []string{"no_entitlement"}) {
		t.Fatalf("released events on the owner = %v, want the one exit only", reasons)
	}
}

// Every way a hold ends writes one released event naming it: here the
// reservation deadline, which the store used to apply without any record.
func TestLapsedReservationRecordsItsRelease(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	reserveForTest(t, js, "claim-lapsed", "lease-lapsed", "job-lapsed")
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE authentication_entry_leases SET lease_until=? WHERE authentication_claim_id='claim-lapsed'`,
		time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if lease := leaseForTest(t, js, "claim-lapsed"); lease.State != AuthenticationEntryLeaseExpired {
		t.Fatalf("lapsed reservation = %+v, want expired", lease)
	}
	if reasons := claimReleaseReasons(t, js, "job-lapsed"); !slices.Equal(reasons, []string{ClaimReleaseReservationDeadline}) {
		t.Fatalf("released events = %v, want the reservation deadline", reasons)
	}
	reserveForTest(t, js, "claim-lapsed", "lease-next", "job-next")
	if reasons := claimReleaseReasons(t, js, "job-lapsed"); len(reasons) != 1 {
		t.Fatalf("replacing an already-released entry recorded a second release: %v", reasons)
	}
}
