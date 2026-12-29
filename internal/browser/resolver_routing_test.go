// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

func connectResolverBrowsers(t *testing.T, b *Bridge) {
	t.Helper()
	b.cfg.Browser.Resolvers = map[string]config.Institution{
		"east": {OpenURLBase: "https://east.example.edu/openurl"},
		"west": {OpenURLBase: "https://west.example.edu/openurl"},
	}
	b.cfg.Browser.ProfileResolvers = map[string]string{"p-17": "east"}
	runSyncAs(t, b, sessA, hello())
	id := "p-17"
	b.HostHello(sessB, protocol.HostRelayedFeatures, "", &id)
	runSyncAs(t, b, sessB, hello())
}

func TestResolverRoutesPastOutdatedHolderWithSameMapping(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	connectResolverBrowsers(t, b)
	holder := b.arbitration.holderSession()
	holder.affinity = b.arbitration.pending[sessB].affinity
	holder.Outdated = true

	id := parkInstitutional(t, jobs, "wr_route_same_mapping", handoffWork(), "east")
	msgs, _ := runSyncAs(t, b, sessB)
	if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != id || !b.arbitration.isHolder(sessB) {
		t.Fatalf("compatible browser did not receive the east handoff: %+v", msgs)
	}
}

func TestResolverRoutesNewWorkToPendingBrowser(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	connectResolverBrowsers(t, b)
	ctx := context.Background()
	before := b.arbitration.generation()
	runSyncAs(t, b, sessB)
	if b.arbitration.generation() != before {
		t.Fatal("idle launcher took over without work")
	}
	id := parkInstitutional(t, jobs, "wr_route_pending", handoffWork(), "east")
	if msgs, _ := runSyncAs(t, b, sessA); firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatal("shared holder received the dedicated browser's paper")
	}
	msgs, _ := runSyncAs(t, b, sessB)
	ack := firstOfType(msgs, protocol.MsgHelloAck)
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	if ack == nil || ack.Payload.(*protocol.HelloAckPayload).Role != sessionRoleHolder || msgs[0] != ack ||
		offer == nil || offer.JobID != id || !offer.Payload.(*protocol.JobOfferPayload).RequiresAuth || b.arbitration.generation() == before {
		t.Fatalf("expected a new generation, holder ack, then sign-in-gated offer: %+v", msgs)
	}
	profile, err := jobs.InstitutionProfileByConfiguredName(ctx, "east")
	if err != nil || profile == nil {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
	if _, found, err := jobs.CurrentProfileEvidence(ctx, profile.ID, profile.Revision, b.arbitration.generation()); err != nil || found {
		t.Fatalf("a profile mapping must not establish authentication: evidence=%t, %v", found, err)
	}
	runSyncAs(t, b, sessB, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
	events, err := jobs.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		detail, _ := event["detail"].(map[string]any)
		if event["kind"] == "browser.job_accept" && detail["browser_session"] == shortSession(sessB) && detail["browser_route"] == "resolver" {
			return
		}
	}
	t.Fatal("job acceptance did not identify the serving browser")
}

func TestResolverRoutesFocusAndPreservesBusyBrowser(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		b, jobs, _, _ := newBridge(t)
		connectResolverBrowsers(t, b)
		id := parkInstitutional(t, jobs, "wr_route_idle_focus", handoffWork(), "east")
		queued, live, err := b.FocusHandoffs(context.Background(), []string{id})
		if err != nil || queued != 1 || !live || !b.arbitration.isHolder(sessB) {
			t.Fatalf("idle focus did not select the launcher: queued=%d live=%t err=%v", queued, live, err)
		}
		msgs, _ := runSyncAs(t, b, sessB)
		if focus := firstOfType(msgs, protocol.MsgHandoffFocus); focus == nil || focus.JobID != id {
			t.Fatal("the promoted browser did not receive the explicit focus")
		}
	})
	b, jobs, _, _ := newBridge(t)
	connectResolverBrowsers(t, b)
	other := parkInstitutional(t, jobs, "wr_route_shared", handoffWork(), "west")
	msgs, _ := runSyncAs(t, b, sessA)
	if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != other {
		t.Fatal("missing west browser did not fall back to shared holder")
	}
	id := parkInstitutional(t, jobs, "wr_route_focus", handoffWork(), "east")
	if queued, live, err := b.FocusHandoffs(context.Background(), []string{id}); err != nil || !live || queued != 1 {
		t.Fatalf("focus = %d, %t, %v", queued, live, err)
	}
	if msgs, _ := runSyncAs(t, b, sessB); len(msgs) != 0 || !b.arbitration.isHolder(sessA) {
		t.Fatal("focus interrupted another browser's outstanding work")
	}
	msgs, _ = runSyncAs(t, b, sessA, inFrame(t, protocol.MsgJobAccept, other, protocol.JobAcceptPayload{Disposition: job.JobAcceptDispositionQueued}))
	if firstOfType(msgs, protocol.MsgHandoffFocus) != nil || firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatal("focus leaked to the draining holder")
	}
	msgs, _ = runSyncAs(t, b, sessB)
	focus, offer := firstOfType(msgs, protocol.MsgHandoffFocus), firstOfType(msgs, protocol.MsgJobOffer)
	if focus == nil || focus.JobID != id || offer == nil || offer.JobID != id || countType(msgs, protocol.MsgJobOffer) != 1 {
		t.Fatalf("dedicated browser did not receive only its own focused paper: %+v", msgs)
	}
	runSyncAs(t, b, sessB, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{Disposition: job.JobAcceptDispositionQueued}))
	for range 3 {
		runSyncAs(t, b, sessA)
		runSyncAs(t, b, sessB)
	}
	if _, _, takeovers := b.Sessions(); takeovers != 1 {
		t.Fatalf("queued papers caused %d takeovers, want one", takeovers)
	}
}

func TestResolverRoutingRespectsManualAndStaleSessions(t *testing.T) {
	t.Run("only another dedicated browser", func(t *testing.T) {
		b, jobs, _, _ := newBridge(t)
		connectResolverBrowsers(t, b)
		if _, err := b.Sync(context.Background(), sessA, true, nil); err != nil {
			t.Fatal(err)
		}
		id := parkInstitutional(t, jobs, "wr_route_without_shared", handoffWork(), "west")
		msgs, _ := runSyncAs(t, b, sessB)
		if firstOfType(msgs, protocol.MsgJobOffer) != nil {
			t.Fatal("east browser received a west handoff")
		}
		if _, err := b.Claim(sessB); err != nil {
			t.Fatal(err)
		}
		msgs, _ = runSyncAs(t, b, sessB)
		if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != id {
			t.Fatal("manual selection did not override automatic affinity")
		}
	})
	for _, tc := range []string{"manual", "stale", "unknown"} {
		t.Run(tc, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			advance := settableClock(b)
			runSyncAs(t, b, sessA, hello())
			b.cfg.Browser.ProfileResolvers = map[string]string{"p-42": "default"}
			profileID := "p-42"
			if tc == "unknown" {
				profileID = "default"
			}
			b.HostHello(sessB, nil, "", &profileID)
			runSyncAs(t, b, sessB, hello())
			switch tc {
			case "manual":
				if _, err := b.Claim(sessA); err != nil {
					t.Fatal(err)
				}
				runSyncAs(t, b, sessA, hello())
			case "stale":
				advance(sessionStaleAfter + time.Second)
			}
			id := parkInstitutional(t, jobs, "wr_route_"+tc, handoffWork(), "")
			if tc != "stale" {
				runSyncAs(t, b, sessB)
			}
			msgs, _ := runSyncAs(t, b, sessA)
			if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != id {
				t.Fatalf("shared browser lost the default job: %+v", msgs)
			}
		})
	}
}

func TestUnmappedBrowserProfileRequiresManualSelection(t *testing.T) {
	for _, profileID := range []string{"default", " p-42", "P-42", ""} {
		t.Run("declared_"+profileID, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			b.cfg.Browser.ProfileResolvers = map[string]string{"p-42": "default"}
			b.HostHello(sessA, nil, "", &profileID)
			runSyncAs(t, b, sessA, hello())
			id := parkInstitutional(t, jobs, "wr_route_unmapped", handoffWork(), "")
			if queued, live, err := b.FocusHandoffs(t.Context(), []string{id}); err != nil || live || queued != 0 {
				t.Fatalf("unmapped browser accepted focus: %d, %t, %v", queued, live, err)
			}
			msgs, _ := runSyncAs(t, b, sessA)
			if firstOfType(msgs, protocol.MsgJobOffer) != nil || firstOfType(msgs, protocol.MsgHandoffFocus) != nil {
				t.Fatal("unmapped browser received institutional work")
			}
			if _, err := b.Claim(sessA); err != nil {
				t.Fatal(err)
			}
			msgs, _ = runSyncAs(t, b, sessA)
			if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != id {
				t.Fatal("manual selection did not release the handoff")
			}
		})
	}
}

func TestUnmappedHolderYieldsToSharedBrowser(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	profileID := "unknown"
	b.HostHello(sessA, nil, "", &profileID)
	runSyncAs(t, b, sessA, materializationHello(t))
	b.HostHello(sessB, protocol.HostRelayedFeatures, "", nil)
	runSyncAs(t, b, sessB, materializationHello(t))
	id := parkInstitutional(t, jobs, "wr_unmapped_holder", handoffWork(), "")
	explicitMaterializationCandidate(t, jobs, id, "unmapped-holder")
	msgs, _ := runSyncAs(t, b, sessA)
	if firstOfType(msgs, protocol.MsgInstitutionalCandidateOffer) != nil || firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatal("unmapped holder received an automatic offer")
	}
	msgs, _ = runSyncAs(t, b, sessB)
	if offer := firstOfType(msgs, protocol.MsgInstitutionalCandidateOffer); offer == nil || offer.JobID != id {
		t.Fatal("shared browser did not take the candidate from the unmapped holder")
	}
}

func TestResolverRoutesAutomaticCandidateWithoutExplicitFocus(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSyncAs(t, b, sessA, materializationHello(t))
	b.cfg.Browser.ProfileResolvers = map[string]string{"p-42": "default"}
	profileID := "p-42"
	b.HostHello(sessB, protocol.HostRelayedFeatures, "", &profileID)
	runSyncAs(t, b, sessB, materializationHello(t))
	id := parkInstitutional(t, jobs, "wr_route_candidate", handoffWork(), "")
	explicitMaterializationCandidate(t, jobs, id, "route-default")
	msgs, _ := runSyncAs(t, b, sessA)
	if firstOfType(msgs, protocol.MsgJobOffer) != nil || firstOfType(msgs, protocol.MsgInstitutionalCandidateOffer) != nil {
		t.Fatal("shared holder received a candidate or a legacy fallback")
	}
	msgs, _ = runSyncAs(t, b, sessB)
	if offer := firstOfType(msgs, protocol.MsgInstitutionalCandidateOffer); offer == nil || offer.JobID != id ||
		firstOfType(msgs, protocol.MsgHandoffFocus) != nil || firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatalf("wanted an automatic candidate only, got %+v", msgs)
	}
}

func TestConfirmedSignInReleasesRequeuedLegacyHandoffOnce(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	connectResolverBrowsers(t, b)
	owner := parkInstitutional(t, jobs, "wr_route_signin", handoffWork(), "east")
	waiting := parkInstitutional(t, jobs, "wr_route_sibling", handoffWork(), "east")
	runSyncAs(t, b, sessB)
	queued := func() {
		runSyncAs(t, b, sessB, inFrame(t, protocol.MsgJobAccept, waiting, protocol.JobAcceptPayload{Disposition: job.JobAcceptDispositionQueued}))
	}
	queued()
	before := time.Now()
	msgs, _ := runSyncAs(t, b, sessB, inFrame(t, protocol.MsgAuthReturned, owner, map[string]any{"elapsed_ms": 100}))
	if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != waiting {
		t.Fatalf("return did not release the tabless sibling: %+v", msgs)
	}
	queued()
	evidence := func(kind string, at time.Time) []*protocol.BrowserMessage {
		msgs, _ := runSyncAs(t, b, sessB, inFrame(t, protocol.MsgSessionEvidence, "", map[string]any{
			"evidence": kind, "at": at.UTC().Format(time.RFC3339Nano), "origin_hint": "https://east.example.edu",
		}))
		return msgs
	}
	evidence("auth_returned", time.Now())
	if msgs := evidence("warm_verified", before); firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatal("a delayed probe resumed a requeued paper")
	}
	msgs = evidence("warm_verified", time.Now())
	if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != waiting || countType(msgs, protocol.MsgJobOffer) != 1 {
		t.Fatalf("confirmation did not resume only the requeued sibling: %+v", msgs)
	}
	queued()
	if msgs := evidence("warm_verified", time.Now()); firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatal("duplicate confirmation retried the same offer")
	}

	// A redirect loop reports another return before every fresh probe.
	// The probe still counts for readiness, but the queue has not changed.
	returned := func(ms int) {
		msgs, _ := runSyncAs(t, b, sessB, inFrame(t, protocol.MsgAuthReturned, owner, map[string]any{"elapsed_ms": ms}))
		if firstOfType(msgs, protocol.MsgJobOffer) != nil {
			t.Fatal("replayed return retried the same offer")
		}
	}
	for ms := 101; ms <= 103; ms++ {
		returned(ms)
		if msgs := evidence("warm_verified", time.Now()); firstOfType(msgs, protocol.MsgJobOffer) != nil {
			t.Fatal("return and confirmation loop retried the same queued paper")
		}
	}
	if msgs := evidence("signed_out", time.Now()); firstOfType(msgs, protocol.MsgJobOffer) != nil {
		t.Fatal("sign-out released a paper")
	}
	returned(104)
	msgs = evidence("warm_verified", time.Now())
	if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.JobID != waiting || countType(msgs, protocol.MsgJobOffer) != 1 {
		t.Fatalf("fresh sign-in did not resume the queued paper: %+v", msgs)
	}
}
