// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Review round of the claim-release slice (spec agent-actions-v2 §7).

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
)

func reconcileFrame(t *testing.T, name string, bindings map[string]int64) json.RawMessage {
	t.Helper()
	listed := []protocol.InstitutionalReconcileBinding{}
	for binding, tab := range bindings {
		listed = append(listed, protocol.InstitutionalReconcileBinding{BindingID: binding, TabID: tab})
	}
	return inFrame(t, protocol.MsgInstitutionalReconcileRequest, "",
		protocol.InstitutionalReconcileRequestPayload{RequestID: "reconcile-" + name, Bindings: listed})
}

// restartAfterSignIn restarts the daemon while the owner's sign-in tab is
// bound. The new holder generation fences the owner's claim, and the fenced
// session never reported its tab gone.
func restartAfterSignIn(t *testing.T, prefix string) *claimReleaseFixture {
	t.Helper()
	f := newClaimReleaseFixture(t, prefix)
	f.b = NewBridge(f.b.jobs, f.b.svc, f.b.triage, f.b.watchRunner, f.b.preview, f.b.captureStore,
		f.b.holdings, f.b.zotio, f.cfg, f.b.Version)
	msgs := mustSync(t, f.b, authClaimHello(t))
	if offered := f.siblingOffers(append(msgs, mustSync(t, f.b)...)); len(offered) != 0 {
		t.Fatalf("siblings %v were offered while the fenced owner's sign-in tab may still be open", offered)
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseExpired ||
		lease.OwnerBindingID != f.ownerBinding || lease.LeaseUntil == "" {
		t.Fatalf("lease after the holder fence = %+v; want ended, waiting on %s", lease, f.ownerBinding)
	}
	if reasons := releaseReasons(t, f.jobs, f.owner); !slices.Contains(reasons, job.ClaimReleaseHolderFenced) {
		t.Fatalf("owner's released events = %v, want %q", reasons, job.ClaimReleaseHolderFenced)
	}
	return f
}

// Review P1: a holder fence (daemon restart) must not hand the entry to a
// sibling while the fenced session's sign-in tab may still be open. The entry
// frees when the current holder's reconcile shows the tab gone, when the
// tab's owner_closed arrives, or after the bounded fallback.
func TestClaimHolderFencedEntryWaitsForTheSurfaceReconcile(t *testing.T) {
	t.Run("reconcile omits the tab", func(t *testing.T) {
		f := restartAfterSignIn(t, "fence-omitted")
		msgs := mustSync(t, f.b, reconcileFrame(t, "omitted", nil))
		if offered := f.siblingOffers(append(msgs, mustSync(t, f.b)...)); len(offered) == 0 {
			t.Fatal("no sibling was offered after the reconcile showed the fenced tab gone")
		}
	})
	t.Run("reconcile lists the tab until it closes", func(t *testing.T) {
		f := restartAfterSignIn(t, "fence-listed")
		msgs := mustSync(t, f.b, reconcileFrame(t, "listed", map[string]int64{f.ownerBinding: 41}))
		if offered := f.siblingOffers(append(msgs, mustSync(t, f.b)...)); len(offered) != 0 {
			t.Fatalf("siblings %v were offered while the fenced sign-in tab is still open", offered)
		}
		// An explicit ask for the entry is refused too: Reserve vetoes the
		// replacement while the fenced tab may be open.
		park := authClaimResponse(t, mustSync(t, f.b, inFrame(t, protocol.MsgAuthenticationClaimRequest, f.siblings[0],
			protocol.AuthenticationClaimRequestPayload{
				RequestID: "fence-listed-consult", CandidateID: f.siblingCandidates[0],
				MaterializationKind: "browser_tab", Trigger: "automatic",
			})))
		if park.Outcome != "park" {
			t.Fatalf("sibling consult while the fenced tab is open = %+v, want park", park)
		}
		if ack := f.observe(t, f.owner, f.ownerBinding, "fence-closed", 0, "owner_closed"); ack.Outcome != "applied" {
			t.Fatalf("owner_closed = %+v, want applied", ack)
		}
		if offered := f.siblingOffers(mustSync(t, f.b)); len(offered) == 0 {
			t.Fatal("no sibling was offered after the fenced tab closed")
		}
	})
	t.Run("a browser that never reconciles", func(t *testing.T) {
		f := restartAfterSignIn(t, "fence-silent")
		if _, err := f.jobs.S.DB().Exec(`UPDATE authentication_entry_leases SET lease_until=? WHERE authentication_claim_id=?`,
			time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano), f.claimID); err != nil {
			t.Fatal(err)
		}
		if offered := f.siblingOffers(mustSync(t, f.b)); len(offered) == 0 {
			t.Fatal("no sibling was offered after the bounded fallback passed")
		}
	})
}

// Review P1: a job whose PDF moves to validating has not left its sign-in:
// validation can fail and re-park the job on the same tab. Only an exit
// releases the entry.
func TestClaimNotReleasedWhileTheOwnerValidates(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixture(t, "release-validating")
	if err := f.jobs.Transition(ctx, f.owner, job.StateAwaitingHuman, job.StateValidating,
		map[string]any{"reason": "test_supplied_pdf"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if offered := f.siblingOffers(mustSync(t, f.b)); len(offered) != 0 {
			t.Fatalf("siblings %v were offered while the owner validated a PDF", offered)
		}
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerID != f.owner {
		t.Fatalf("lease while the owner validates = %+v, want the owner's", lease)
	}
	if err := f.jobs.Transition(ctx, f.owner, job.StateValidating, job.StateAwaitingHuman,
		map[string]any{"reason": "test_validation_failed"}); err != nil {
		t.Fatal(err)
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerID != f.owner {
		t.Fatalf("lease after validation re-parked the owner = %+v, want the owner's", lease)
	}
}

// Review P1: a repeated refusal for the previous route must not release the
// reservation the same job took for its fallback attempt. The route fence
// (RouteFallbackAwaitingBrowser) answers it before the release call.
func TestRepeatedRefusalKeepsTheFallbackReservation(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	id := parkRouteMemoryJob(t, jobs, "fallback-reservation", "10.1176/appi.ajp.2026.9", false)
	runSync(t, b, authClaimHello(t))
	claimID := settleInstitutionProfiles(t, b, jobs)
	refusal := map[string]any{"outcome": "no_entitlement", "adapter_id": "psychiatryonline", "adapter_version": "0.1.1"}
	runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, refusal))
	if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
		t.Fatalf("attempt after the publisher refusal = %d, %v; want the library fallback", attempt, err)
	}
	candidate := explicitMaterializationCandidate(t, jobs, id, "fallback-reservation-library")
	grant := authClaimResponse(t, mustSync(t, b, inFrame(t, protocol.MsgAuthenticationClaimRequest, id,
		protocol.AuthenticationClaimRequestPayload{
			RequestID: "fallback-reservation-consult", CandidateID: candidate,
			MaterializationKind: "browser_tab", Trigger: "automatic",
		})))
	if grant.Outcome != "open_new" {
		t.Fatalf("fallback grant = %+v, want open_new", grant)
	}

	runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, refusal))
	if n := eventCount(t, jobs, id, "browser.route_outcome_superseded"); n != 1 {
		t.Fatalf("superseded outcomes = %d, want the repeat recorded as superseded", n)
	}
	lease, found, err := jobs.GetAuthenticationEntryLease(ctx, claimID)
	if err != nil || !found || lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerID != id {
		t.Fatalf("lease after the repeated refusal = %+v found=%v err=%v; want the fallback's reservation", lease, found, err)
	}
	if n := eventCount(t, jobs, id, job.AuthenticationClaimReleasedEvent); n != 0 {
		t.Fatalf("released events = %d, want none", n)
	}
}

// Review P1: a document-delivery retrieval opens the institution's
// request-management portal, which needs the institution's sign-in. It is
// arbitrated like any sign-in, and its offer says so.
func TestDocumentDeliveryRetrievalOfferRequiresTheSignIn(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixture(t, "release-retrieval")
	retrieval := park(t, f.jobs, "wr_release_retrieval", releaseWork("release-retrieval", 7))
	if _, err := f.jobs.S.DB().ExecContext(ctx, `UPDATE human_actions SET detail=? WHERE job_id=? AND kind=?`,
		app.DocumentDeliveryRetrievalHandoffDetail+"\nhttps://illiad.example.edu/illiad/illiad.dll", retrieval, handoffActionKind); err != nil {
		t.Fatal(err)
	}
	candidate := explicitMaterializationCandidate(t, f.jobs, retrieval, "release-retrieval-portal")
	f.b.mu.Lock()
	delete(f.b.offered, retrieval)
	f.b.mu.Unlock()
	for range 2 {
		msgs := mustSync(t, f.b)
		for _, m := range msgs {
			if (m.Type == protocol.MsgInstitutionalCandidateOffer || m.Type == protocol.MsgJobOffer) && m.JobID == retrieval {
				t.Fatalf("the retrieval was offered while another paper holds the institution's sign-in: %v", m.Type)
			}
		}
	}
	// The owner exits: fresh arbitration picks one waiter. The retrieval takes
	// part like any sign-in - offered with requires_auth true when it wins,
	// never offered around the winner.
	msgs, raw := runSync(t, f.b, inFrame(t, protocol.MsgProviderOutcome, f.owner, map[string]any{"outcome": "no_entitlement"}))
	more, moreRaw := runSync(t, f.b)
	msgs, raw = append(msgs, more...), append(raw, moreRaw...)
	winner := f.lease(t).OwnerID
	for i, m := range msgs {
		if m.Type != protocol.MsgInstitutionalCandidateOffer || m.JobID != retrieval ||
			m.Payload.(*protocol.InstitutionalCandidateOfferPayload).CandidateID != candidate {
			continue
		}
		if winner != retrieval {
			t.Fatalf("the retrieval was offered around the new owner %s", winner)
		}
		var frame struct {
			Payload map[string]json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(raw[i], &frame); err != nil {
			t.Fatal(err)
		}
		if got := string(frame.Payload["requires_auth"]); got != "true" {
			t.Fatalf("retrieval offer requires_auth = %q, want true: %s", got, raw[i])
		}
	}
}

// The legacy URL offer of a retrieval says the same.
func TestDocumentDeliveryRetrievalLegacyOfferRequiresTheSignIn(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	retrieval := park(t, jobs, "wr_release_retrieval_legacy", releaseWork("release-retrieval-legacy", 1))
	if _, err := jobs.S.DB().Exec(`UPDATE human_actions SET detail=? WHERE job_id=? AND kind=?`,
		app.DocumentDeliveryRetrievalHandoffDetail+"\nhttps://illiad.example.edu/illiad/illiad.dll", retrieval, handoffActionKind); err != nil {
		t.Fatal(err)
	}
	msgs, raw := runSync(t, b, hello())
	more, moreRaw := runSync(t, b)
	msgs, raw = append(msgs, more...), append(raw, moreRaw...)
	for i, m := range msgs {
		if m.Type != protocol.MsgJobOffer || m.JobID != retrieval {
			continue
		}
		var frame struct {
			Payload map[string]json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(raw[i], &frame); err != nil {
			t.Fatal(err)
		}
		if got := string(frame.Payload["requires_auth"]); got != "true" {
			t.Fatalf("retrieval legacy offer requires_auth = %q, want true: %s", got, raw[i])
		}
		return
	}
	t.Fatalf("retrieval %s received no legacy offer: %v", retrieval, msgs)
}

// Review P2: the extension renews a sign-in the person stays on by repeating
// wall_observed with a higher event_ordinal; each one renews the entry and the
// tab's claim by one action expiry.
func TestClaimWallReportWithAHigherOrdinalRenews(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixture(t, "release-renew")
	start := f.b.now()
	claimLease := func() string {
		claim, err := f.jobs.MaterializationClaimByBindingID(ctx, f.ownerBinding)
		if err != nil || claim == nil {
			t.Fatalf("owner claim = %+v, %v", claim, err)
		}
		return claim.LeaseUntil
	}
	var entries, claims []string
	for i, at := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
		f.b.now = func() time.Time { return start.Add(at) }
		if ack := f.observe(t, f.owner, f.ownerBinding, fmt.Sprintf("renew-%d", i), int64(i), "wall_observed"); ack.Outcome != "applied" {
			t.Fatalf("wall report %d = %+v, want applied", i, ack)
		}
		entries, claims = append(entries, f.lease(t).LeaseUntil), append(claims, claimLease())
	}
	if !(entries[1] > entries[0]) || !(claims[1] > claims[0]) {
		t.Fatalf("second wall report did not renew: entry %v, claim %v", entries, claims)
	}
}

// Review P2: priority for an explicit open lasts only a bounded window. A
// focus that never turned into a reservation stops parking the institution's
// automatic waiters.
func TestUndeliveredFocusStopsBlockingTheInstitution(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixture(t, "release-focus")
	if _, live, err := f.b.FocusHandoffs(ctx, []string{f.siblings[0]}); err != nil || !live {
		t.Fatalf("focus: live=%v err=%v", live, err)
	}
	mustSync(t, f.b, inFrame(t, protocol.MsgProviderOutcome, f.owner, map[string]any{"outcome": "no_entitlement"}))
	mustSync(t, f.b)
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseExpired {
		t.Fatalf("lease while the opened paper has priority = %+v, want it left free for that paper", lease)
	}
	// The opened paper never asks for the entry.
	later := f.b.now().Add(job.AuthenticationEntryBindDeadline + time.Second)
	f.b.now = func() time.Time { return later }
	mustSync(t, f.b)
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerID != f.siblings[1] {
		t.Fatalf("lease after the focus window = %+v, want the automatic waiter %s reserved", lease, f.siblings[1])
	}
}
