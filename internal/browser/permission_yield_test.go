// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"papio/internal/app"
	"papio/internal/drive"
	"papio/internal/protocol"
)

func permissionYield(t *testing.T, offer *protocol.BrowserMessage) json.RawMessage {
	t.Helper()
	return inFrame(t, protocol.MsgJobAccept, offer.JobID, protocol.JobAcceptPayload{
		Disposition: protocol.JobAcceptDispositionQueued, YieldOfferID: offer.MsgID,
	})
}

func TestPacedFocusSkipsOwnedSurfacesDuringSessionRelease(t *testing.T) {
	for _, authFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("return-first=%t", authFirst), func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			cfg.Drive.Enabled = true
			pacer := drive.Pacer{Jobs: jobs, Browser: b, Config: cfg}
			for i := range 32 {
				parkInstitutional(t, jobs, fmt.Sprintf("mixed-%d", i), handoffWork(), "")
			}
			msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.HandoffPermissionYieldFeature))
			var offers []*protocol.BrowserMessage
			for _, msg := range msgs {
				if msg.Type == protocol.MsgJobOffer {
					offers = append(offers, msg)
				}
			}
			if len(offers) != 4 {
				t.Fatalf("initial offers = %d", len(offers))
			}
			owner, driving, parked := offers[0], offers[1], offers[2]
			queue := func(id string) json.RawMessage {
				return inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{Disposition: "queued"})
			}
			frames := []json.RawMessage{queue(driving.JobID), queue(parked.JobID)}
			auth := func() {
				frames = append(frames, inFrame(t, protocol.MsgAuthReturned, owner.JobID, map[string]any{"elapsed_ms": 100}))
			}
			if authFirst {
				auth()
			}
			frames = append(frames, inFrame(t, protocol.MsgJobAccept, driving.JobID, protocol.JobAcceptPayload{}),
				permissionYield(t, parked), queue(offers[3].JobID))
			if !authFirst {
				auth()
			}
			seen := map[string]bool{}
			for _, offer := range offers {
				seen[offer.JobID] = true
			}
			for range 40 {
				msgs, _ = runSync(t, b, frames...)
				frames = nil
				for _, msg := range msgs {
					if msg.Type != protocol.MsgJobOffer {
						continue
					}
					if msg.JobID == owner.JobID || msg.JobID == driving.JobID || msg.JobID == parked.JobID {
						t.Fatalf("replaced active or permission-held offer %s", msg.JobID)
					}
					seen[msg.JobID] = true
					frames = append(frames, queue(msg.JobID))
				}
				if len(frames) > 2 {
					t.Fatal("two active surfaces lost their slots")
				}
				if len(frames) == 0 {
					break
				}
			}
			if len(seen) != 32 || len(frames) != 0 {
				t.Fatalf("drained %d jobs, %d replies left", len(seen), len(frames))
			}
			if err := pacer.RunDue(t.Context()); err != nil {
				t.Fatal(err)
			}
			msgs, _ = runSync(t, b)
			focus := firstOfType(msgs, protocol.MsgHandoffFocus)
			if focus == nil || focus.JobID != offers[3].JobID || countType(msgs, protocol.MsgJobOffer) != 0 {
				t.Fatalf("want focus only for oldest tabless sibling, got %v", msgs)
			}
		})
	}
}

func TestPermissionYieldDrainsThirtyWithoutAuthReoffer(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	for i := range 30 {
		parkInstitutional(t, jobs, fmt.Sprintf("yield-%d", i), handoffWork(), "")
	}
	msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.HandoffPermissionYieldFeature))
	seen := map[string]bool{}
	for round := 0; ; round++ {
		var replies []json.RawMessage
		for _, offer := range msgs {
			if offer.Type != protocol.MsgJobOffer {
				continue
			}
			id := offer.JobID
			if seen[id] {
				t.Fatalf("permission park reoffered: %s", id)
			}
			seen[id] = true
			replies = append(replies, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
			if len(seen)%3 == 0 {
				replies = append(replies, inFrame(t, protocol.MsgAuthReturned, id, map[string]any{"elapsed_ms": 100}))
			}
			// The worker yields synchronously, then reports the missing grant.
			replies = append(replies, permissionYield(t, offer), inFrame(t, protocol.MsgError, id, map[string]any{
				"code": "provider_permission_missing", "message": "blocked",
			}))
		}
		if len(replies) == 0 {
			break
		}
		if countType(msgs, protocol.MsgJobOffer) > maxOutstandingOffers {
			t.Fatalf("round %d exceeded the offer budget", round)
		}
		msgs, _ = runSync(t, b, replies...)
	}
	if len(seen) != 30 {
		t.Fatalf("only %d papers reached the worker", len(seen))
	}
	for range 3 {
		if msgs, _ := runSync(t, b); countType(msgs, protocol.MsgJobOffer) != 0 {
			t.Fatal("idle poll revived a permission park")
		}
	}
}

func TestPermissionYieldNegotiationAndResume(t *testing.T) {
	for _, tc := range []struct {
		name    string
		feature string
		host    []string
	}{
		{"old worker", "handoff_queue_yield_v1", protocol.HostRelayedFeatures},
		{"old host", protocol.HandoffPermissionYieldFeature, nil},
		{"supported", protocol.HandoffPermissionYieldFeature, protocol.HostRelayedFeatures},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			b.hostRelayed = protocol.HostRelayedFeatures
			b.HostHello(testSessionID, tc.host, "", nil)
			for i := range maxOutstandingOffers + 3 {
				park(t, jobs, fmt.Sprintf("control-%d", i), handoffWork())
			}
			msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", tc.feature))
			ack := firstOfType(msgs, protocol.MsgHelloAck).Payload.(*protocol.HelloAckPayload)
			negotiated := tc.feature == protocol.HandoffPermissionYieldFeature && tc.host != nil
			if slices.Contains(ack.Features, protocol.HandoffPermissionYieldFeature) != negotiated || countType(msgs, protocol.MsgJobOffer) != maxOutstandingOffers {
				t.Fatalf("unexpected hello: %v", msgs)
			}
			check := func(want int, frames ...json.RawMessage) *protocol.BrowserMessage {
				t.Helper()
				out, _ := runSync(t, b, frames...)
				if got := countType(out, protocol.MsgJobOffer); got != want {
					t.Fatalf("got %d offers, want %d", got, want)
				}
				return firstOfType(out, protocol.MsgJobOffer)
			}
			offer := firstOfType(msgs, protocol.MsgJobOffer)
			check(0, inFrame(t, protocol.MsgError, offer.JobID, map[string]any{"code": "provider_permission_missing", "message": "blocked"}))
			wrong := *offer
			wrong.MsgID = "other_offer"
			check(0, permissionYield(t, &wrong))
			oldQueue := inFrame(t, protocol.MsgJobAccept, offer.JobID, protocol.JobAcceptPayload{Disposition: "queued"})
			yield := permissionYield(t, offer)
			if !negotiated {
				check(0, yield)
				return
			}
			next := check(1, yield)
			check(0, yield)
			check(0, inFrame(t, protocol.MsgJobAccept, offer.JobID, protocol.JobAcceptPayload{Disposition: "driving"}))
			check(0, oldQueue, yield, permissionYield(t, next))
			check(1, permissionYield(t, offer))
		})
	}
}

func TestPermissionYieldRespectsIndependentOwners(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	id := park(t, jobs, "yield-owners", handoffWork())
	msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.HandoffPermissionYieldFeature))
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	checkBusy := func() {
		t.Helper()
		msg, err := protocol.DecodeBrowserMessage(permissionYield(t, offer))
		if err != nil {
			t.Fatal(err)
		}
		if b.yieldPermissionOffer(t.Context(), msg, offer.MsgID) {
			t.Fatal("yield credited an occupied slot")
		}
	}
	b.materializationOffered[id] = materializationOffer{CandidateID: "reserved"}
	checkBusy()
	delete(b.materializationOffered, id)
	key := browserDownloadKey{JobID: id, DownloadID: 11}
	b.pendingDownloads[key] = pendingBrowserDownload{Adopting: true}
	checkBusy()
	delete(b.pendingDownloads, key)
	r := &nativeDownloadReservation{}
	b.nativeDownloads = map[string]*nativeDownloadReservation{id: r}
	r.record.ExpiresAtMS = b.now().UnixMilli() + 60_000
	checkBusy()
	r.busy = true
	r.record.ExpiresAtMS = b.now().UnixMilli() - 1
	checkBusy()
	r.busy = false
	r.observation, r.outcome = "observed", "deferred"
	checkBusy()
	r.outcome = "refused"
	runSync(t, b, permissionYield(t, offer))
	if !b.permissionOffers[id].yielded || b.nativeDownloads[id] != r {
		t.Fatal("a cached receipt blocked the yield or lost its replay state")
	}
	claim := seedSurfaceCloseClaim(t, b, jobs, "yield-owner", "bound")
	candidate, err := jobs.GetBrowserCandidate(t.Context(), claim.CandidateID)
	if err != nil {
		t.Fatal(err)
	}
	if busy, err := b.permissionOfferBusy(t.Context(), candidate.JobID); err != nil || !busy {
		t.Fatalf("live claim: busy=%v err=%v", busy, err)
	}
}

func TestPermissionYieldCannotReleaseStartedDownload(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	for i := range maxOutstandingOffers + 1 {
		park(t, jobs, fmt.Sprintf("download-%d", i), handoffWork())
	}
	msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.HandoffPermissionYieldFeature))
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	late := permissionYield(t, offer)
	msgs, _ = runSync(t, b, inFrame(t, protocol.MsgDownloadStarted, offer.JobID,
		map[string]any{"download_id": 9, "filename": "paper.pdf"}))
	if countType(msgs, protocol.MsgJobOffer) != 0 {
		t.Fatal("the download start released a slot")
	}
	msgs, _ = runSync(t, b, late, permissionYield(t, offer),
		inFrame(t, protocol.MsgJobAccept, offer.JobID, protocol.JobAcceptPayload{Disposition: "queued"}))
	if countType(msgs, protocol.MsgJobOffer) != 0 || countEvents(t, jobs, offer.JobID, "browser.job_accept") != 0 {
		t.Fatal("a queue reply released an active download")
	}
}

func TestPermissionYieldFencesFallbackRestartAndCancellation(t *testing.T) {
	b, jobs, cfg, _ := newBridge(t)
	id := park(t, jobs, "yield-fallback", handoffWork())
	if _, err := jobs.S.DB().ExecContext(t.Context(), `UPDATE human_actions SET detail = ?, requires_auth = 0 WHERE job_id = ?`,
		app.OABrowserHandoffActionDetail("https://oa.example.org/report.pdf"), id); err != nil {
		t.Fatal(err)
	}
	connect := func(b *Bridge) *protocol.BrowserMessage {
		t.Helper()
		b.HostHello(testSessionID, protocol.HostRelayedFeatures, "", nil)
		msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.HandoffPermissionYieldFeature))
		return firstOfType(msgs, protocol.MsgJobOffer)
	}
	original := connect(b)
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
	fallback := firstOfType(msgs, protocol.MsgJobOffer)
	if fallback == nil || !fallback.Payload.(*protocol.JobOfferPayload).RequiresAuth {
		t.Fatal("no institutional fallback")
	}
	runSync(t, b, permissionYield(t, original))
	if b.permissionOffers[id].yielded {
		t.Fatal("late OA reply released the fallback")
	}
	runSync(t, b, permissionYield(t, fallback))
	if !b.permissionOffers[id].yielded {
		t.Fatal("current fallback did not yield")
	}
	restarted := NewBridge(jobs, b.svc, b.triage, b.watchRunner, b.preview, b.captureStore, b.holdings, b.zotio, cfg, b.Version)
	fresh := connect(restarted)
	if fresh == nil || fresh.MsgID == fallback.MsgID {
		t.Fatal("restart did not issue a fresh offer")
	}
	runSync(t, restarted, permissionYield(t, fallback))
	if restarted.permissionOffers[id].yielded {
		t.Fatal("old holder released the fresh offer")
	}
	runSync(t, restarted, permissionYield(t, fresh))
	if err := jobs.Cancel(t.Context(), id, "user request"); err != nil {
		t.Fatal(err)
	}
	msgs, _ = runSync(t, restarted, permissionYield(t, fresh))
	if countType(msgs, protocol.MsgCancel) != 1 {
		t.Fatal("yield lost cancellation")
	}
	msgs, _ = runSync(t, restarted, permissionYield(t, fresh))
	if countType(msgs, protocol.MsgCancel)+countType(msgs, protocol.MsgJobOffer) != 0 {
		t.Fatal("late yield revived cancelled work")
	}
}
