// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"papio/internal/store"
)

func TestUnboundEntryRetryKeepsTheOriginalDeadline(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	in := AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "retry-entry", OwnerID: "retry-owner", LeaseID: "first-grant",
		BrowserHolderGeneration: 1, LeaseUntil: time.Now().Add(time.Minute),
	}
	first, err := js.ReserveAuthenticationEntryLease(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	in.BrowserHolderGeneration++
	in.LeaseID = "reconnected-grant"
	in.LeaseUntil = time.Now().Add(time.Hour)
	replay, err := js.ReserveAuthenticationEntryLease(ctx, in)
	if err != nil || replay.LeaseUntil != first.LeaseUntil || replay.BrowserHolderGeneration != in.BrowserHolderGeneration {
		t.Fatalf("unbound reconnect = %+v, %v; want generation %d, original deadline %s", replay, err, in.BrowserHolderGeneration, first.LeaseUntil)
	}
}

func TestUnboundEntryYieldsToCurrentWaiterOnInlineRetry(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	profile := institutionalProfile(t, js, "turn-profile", "turn-digest", "turn-claim")
	waiter := schedulerJob(t, js, "turn-waiter")
	if err := js.Transition(ctx, waiter, StateQueued, StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := js.Transition(ctx, waiter, StateResolving, StateAwaitingHuman, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := js.OpenHumanAction(ctx, waiter, "openurl_handoff", "handoff", Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	institutionalCandidate(t, js, profile, "turn-candidate", waiter)
	owner := schedulerJob(t, js, "turn-owner")
	in := AuthenticationEntryLeaseInput{
		AuthenticationClaimID: profile.AuthenticationClaimID, OwnerID: owner, LeaseID: "turn-grant",
		BrowserHolderGeneration: 1, LeaseUntil: time.Now().Add(-time.Minute),
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, in); err != nil {
		t.Fatal(err)
	}
	// No poll or getter first. A replay of an explicit consult can be the
	// operation that observes expiry. Even a restart must not erase the turn.
	in.Supersede = true
	in.LeaseUntil = time.Now().Add(time.Hour)
	for range 2 {
		in.BrowserHolderGeneration++
		if _, err := js.ReserveAuthenticationEntryLease(ctx, in); !errors.Is(err, ErrAuthenticationEntryLeaseBusy) {
			t.Fatalf("old owner reclaimed ahead of the waiter: %v", err)
		}
	}
	if got := claimReleaseReasons(t, js, owner); !slices.Equal(got, []string{ClaimReleaseReservationDeadline}) {
		t.Fatalf("release events = %v, want one committed deadline", got)
	}
	// A pacer retry is not a new operator decision. A later CLI open is.
	if err := js.RecordEvent(ctx, owner, "handoff.opened", map[string]any{"principal": PacerPrincipal}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, in); !errors.Is(err, ErrAuthenticationEntryLeaseBusy) {
		t.Fatalf("pacer reclaimed the expired entry: %v", err)
	}
	if err := js.RecordEvent(ctx, owner, "handoff.opened", map[string]any{"principal": "cli"}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, in); err != nil {
		t.Fatalf("new operator open could not reenter: %v", err)
	}
	if err := js.ExpireAuthenticationEntryLease(ctx, profile.AuthenticationClaimID, in.BrowserHolderGeneration, in.LeaseID, ClaimReleaseBindDeadline); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, in); !errors.Is(err, ErrAuthenticationEntryLeaseBusy) {
		t.Fatalf("one operator open authorized two turns: %v", err)
	}
	// The waiting count at release is not a perpetual veto. The old
	// candidate stops competing as soon as its job starts another attempt.
	if err := js.RecordEvent(ctx, waiter, "job.retry_requested", map[string]any{"reason": "operator_redrive"}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, in); err != nil {
		t.Fatalf("no current waiter remains: %v", err)
	}
}

func TestUnboundEntryWithoutCompetitionReentersImmediately(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	reserveForTest(t, js, "solo-claim", "solo-grant", "solo-owner")
	if _, err := js.S.DB().ExecContext(ctx, `UPDATE authentication_entry_leases SET lease_until=? WHERE authentication_claim_id=?`,
		store.FormatTime(time.Now().Add(-time.Minute)), "solo-claim"); err != nil {
		t.Fatal(err)
	}
	if released, err := js.ExpireUnboundAuthenticationEntryLeases(ctx, time.Now()); err != nil || released != 1 {
		t.Fatalf("sweep after the deadline = %d, %v", released, err)
	}
	reserveForTest(t, js, "solo-claim", "solo-again", "solo-owner")
}
