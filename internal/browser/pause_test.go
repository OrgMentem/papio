// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"

	"papio/internal/protocol"
	"papio/internal/syspause"
)

func TestPausedBridgeOffersNothingUntilResume(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	gate := syspause.New(jobs)
	b.SetPauseGate(gate)
	if _, err := gate.Pause(ctx, ""); err != nil {
		t.Fatal(err)
	}
	id := park(t, jobs, "wr_pause_offer", handoffWork())
	msgs, _ := runSync(t, b, hello())
	if firstOfType(msgs, protocol.MsgHelloAck) == nil {
		t.Fatal("a paused daemon did not answer hello")
	}
	if got := countJobOffersFor(msgs, id); got != 0 {
		t.Fatalf("paused bridge sent %d offers", got)
	}
	if _, err := gate.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	msgs, _ = runSync(t, b)
	if got := countJobOffersFor(msgs, id); got != 1 {
		t.Fatalf("offers after resume = %d, want 1", got)
	}
}

func TestPausedBridgeStillServesAnExplicitOpen(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	gate := syspause.New(jobs)
	b.SetPauseGate(gate)
	if _, err := gate.Pause(ctx, ""); err != nil {
		t.Fatal(err)
	}
	id := parkManualDownload(t, jobs, "wr_pause_open", handoffWork())
	runSync(t, b, helloAs(HandoffFocusMinExtensionVersion))
	if queued, live, err := b.FocusHandoffs(ctx, []string{id}); err != nil || !live || queued != 1 {
		t.Fatalf("explicit open = queued %d live %v err %v", queued, live, err)
	}
	msgs, _ := runSync(t, b)
	if countJobOffersFor(msgs, id) != 1 || countType(msgs, protocol.MsgHandoffFocus) != 1 {
		t.Fatalf("an explicit open was not served while paused: %v", msgs)
	}
}

func TestPopupReadsThePauseFromAnySession(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	gate := syspause.New(jobs)
	b.SetPauseGate(gate)
	runSync(t, b, hello())
	ask := func(session string) *protocol.SystemPauseStatusResponsePayload {
		t.Helper()
		msgs, _ := runSyncAs(t, b, session, inFrame(t, protocol.MsgSystemPauseStatusRequest, "",
			protocol.SystemPauseStatusRequestPayload{RequestID: "pause-status-0001"}))
		response := firstOfType(msgs, protocol.MsgSystemPauseStatusResponse)
		if response == nil {
			t.Fatalf("no pause status in %v", msgs)
		}
		return response.Payload.(*protocol.SystemPauseStatusResponsePayload)
	}
	if got := ask(testSessionID); got.Paused {
		t.Fatalf("status while running = %+v", got)
	}
	state, err := gate.Pause(ctx, "travel")
	if err != nil {
		t.Fatal(err)
	}
	const second = "sess-second-0000000000000000000000000"
	runSyncAs(t, b, second, hello())
	for _, session := range []string{testSessionID, second} {
		if got := ask(session); !got.Paused || got.Reason != "travel" || got.PausedAt != state.PausedAt {
			t.Fatalf("status for %s = %+v, want %+v", session, got, state)
		}
	}
}

func TestPausedBridgeAdmitsNoAutomaticCandidateUntilResume(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	gate := syspause.New(jobs)
	b.SetPauseGate(gate)
	jobID := parkInstitutional(t, jobs, "wr_pause_candidate", handoffWork(), "")
	if _, err := gate.Pause(ctx, ""); err != nil {
		t.Fatal(err)
	}
	runSync(t, b, authClaimHello(t))
	seedAuthenticationClaimProfile(t, jobs, "auth-claim-pause")
	explicitMaterializationCandidate(t, jobs, jobID, "domain-pause")
	for range 2 {
		msgs, _ := runSync(t, b)
		if countType(msgs, protocol.MsgInstitutionalCandidateOffer) != 0 || countJobOffersFor(msgs, jobID) != 0 {
			t.Fatalf("paused bridge offered a candidate: %v", msgs)
		}
	}
	if _, err := gate.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	msgs, _ := runSync(t, b)
	if countType(msgs, protocol.MsgInstitutionalCandidateOffer) != 1 {
		t.Fatalf("no candidate offer after resume: %v", msgs)
	}
}
