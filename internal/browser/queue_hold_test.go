// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
)

var queueHoldFeatures = []string{protocol.HandoffPermissionYieldFeature, protocol.MsgQueueHoldV1}

func queueHoldFrame(t *testing.T, offer *protocol.BrowserMessage, reason string) json.RawMessage {
	t.Helper()
	return inFrame(t, protocol.MsgQueueHoldV1, offer.JobID, protocol.QueueHoldV1Payload{OfferID: offer.MsgID, Reason: reason})
}

func queuedAccept(t *testing.T, jobID string) json.RawMessage {
	t.Helper()
	return inFrame(t, protocol.MsgJobAccept, jobID, protocol.JobAcceptPayload{Disposition: protocol.JobAcceptDispositionQueued})
}

// wantQueueHolds compares the durable reasons and pins the event's only field.
func wantQueueHolds(t *testing.T, jobs *job.Store, id, step string, want ...string) {
	t.Helper()
	events, err := jobs.Events(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, event := range events {
		if event["kind"] != "browser.queue_hold" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		reason, _ := detail["reason"].(string)
		if len(detail) != 1 || reason == "" {
			t.Fatalf("%s: detail = %v, want only a reason", step, detail)
		}
		got = append(got, reason)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: holds = %v, want %v", step, got, want)
	}
}

// connectQueued parks one paper, connects a capable browser and queues the offer.
func connectQueued(t *testing.T) (*Bridge, *job.Store, *protocol.BrowserMessage) {
	t.Helper()
	b, jobs, _, _ := newBridge(t)
	b.hostRelayed = protocol.HostRelayedFeatures
	b.HostHello(testSessionID, protocol.HostRelayedFeatures, "", nil)
	park(t, jobs, "queue-hold", handoffWork())
	msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", queueHoldFeatures...))
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	if offer == nil {
		t.Fatal("no offer")
	}
	runSync(t, b, queuedAccept(t, offer.JobID))
	return b, jobs, offer
}

func TestQueueHoldNegotiation(t *testing.T) {
	yield, hold := protocol.HandoffPermissionYieldFeature, protocol.MsgQueueHoldV1
	for _, tc := range []struct {
		name, version string
		worker, host  []string
		want          bool
	}{
		{"capable", "1.2.3", queueHoldFeatures, queueHoldFeatures, true},
		{"legacy hello", "0.14.0", queueHoldFeatures, queueHoldFeatures, false},
		{"worker did not opt in", "1.2.3", []string{yield}, queueHoldFeatures, false},
		{"worker without offer identity", "1.2.3", []string{hold}, queueHoldFeatures, false},
		{"silent host", "1.2.3", queueHoldFeatures, nil, false},
		{"host without the notice", "1.2.3", queueHoldFeatures, []string{yield}, false},
		{"host without offer identity", "1.2.3", queueHoldFeatures, []string{hold}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			b.hostRelayed = protocol.HostRelayedFeatures
			if tc.host != nil {
				b.HostHello(testSessionID, tc.host, "", nil)
			}
			park(t, jobs, "queue-hold", handoffWork())
			msgs, _ := runSync(t, b, helloWithFeatures(t, tc.version, tc.worker...))
			features := firstOfType(msgs, protocol.MsgHelloAck).Payload.(*protocol.HelloAckPayload).Features
			if slices.Contains(features, hold) != tc.want {
				t.Fatalf("advertised = %v, want %v", !tc.want, tc.want)
			}
			offer := firstOfType(msgs, protocol.MsgJobOffer)
			runSync(t, b, queuedAccept(t, offer.JobID), queueHoldFrame(t, offer, "drive_slot"))
			if tc.want {
				wantQueueHolds(t, jobs, offer.JobID, "negotiated", "drive_slot")
			} else {
				wantQueueHolds(t, jobs, offer.JobID, "not negotiated")
			}
		})
	}
}

func TestQueueHoldRecordsReasonChangesOfTheCurrentWait(t *testing.T) {
	b, jobs, offer := connectQueued(t)
	id := offer.JobID
	before := b.permissionOffers[id]

	first := queueHoldFrame(t, offer, "drive_slot")
	delayed := queueHoldFrame(t, offer, "presence")
	runSync(t, b, first)
	runSync(t, b, first, queueHoldFrame(t, offer, "drive_slot"))
	wantQueueHolds(t, jobs, id, "replay and repeat", "drive_slot")
	runSync(t, b, delayed)
	wantQueueHolds(t, jobs, id, "out of order", "drive_slot")
	runSync(t, b, queueHoldFrame(t, offer, "provider_lease"))
	wantQueueHolds(t, jobs, id, "change", "drive_slot", "provider_lease")
	wrong := *offer
	wrong.MsgID = "other_offer"
	runSync(t, b, queueHoldFrame(t, &wrong, "pause"))
	wantQueueHolds(t, jobs, id, "other offer", "drive_slot", "provider_lease")

	after := b.permissionOffers[id]
	after.hold = before.hold
	if !b.offered[id] || !b.queuedOffers[id] || after != before ||
		countEvents(t, jobs, id, "browser.job_accept") != 1 {
		t.Fatal("a queue notice changed the offer or counted as an accept")
	}

	beforeDrive := queueHoldFrame(t, offer, "pause")
	runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}),
		queueHoldFrame(t, offer, "pause"))
	wantQueueHolds(t, jobs, id, "driving", "drive_slot", "provider_lease")
	runSync(t, b, queuedAccept(t, id), beforeDrive)
	wantQueueHolds(t, jobs, id, "sent before the drive", "drive_slot", "provider_lease")
	runSync(t, b, queueHoldFrame(t, offer, "provider_lease"))
	wantQueueHolds(t, jobs, id, "same reason after a drive", "drive_slot", "provider_lease", "provider_lease")

	runSync(t, b, permissionYield(t, offer), queueHoldFrame(t, offer, "permission"))
	wantQueueHolds(t, jobs, id, "permission park", "drive_slot", "provider_lease", "provider_lease", "permission")
	if !b.permissionOffers[id].yielded {
		t.Fatal("a queue notice revoked the permission park")
	}
}

func TestQueueHoldBoundsAlternatingReasons(t *testing.T) {
	b, jobs, offer := connectQueued(t)
	frames := make([]json.RawMessage, 0, maxQueueHoldEvents+8)
	for i := range maxQueueHoldEvents + 8 {
		frames = append(frames, queueHoldFrame(t, offer, []string{"drive_slot", "effect_lane"}[i%2]))
	}
	for chunk := range slices.Chunk(frames, 8) {
		runSync(t, b, chunk...)
	}
	if got := countEvents(t, jobs, offer.JobID, "browser.queue_hold"); got != maxQueueHoldEvents {
		t.Fatalf("recorded %d holds, want %d", got, maxQueueHoldEvents)
	}
}

func TestQueueHoldRetriesAfterFailedWrite(t *testing.T) {
	b, jobs, offer := connectQueued(t)
	if _, err := jobs.S.DB().ExecContext(t.Context(), `CREATE TRIGGER refuse_queue_hold BEFORE INSERT ON events
		WHEN NEW.kind = 'browser.queue_hold' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	frame := queueHoldFrame(t, offer, "drive_slot")
	runSync(t, b, frame) // a lost diagnostic must not fail the session
	if _, err := jobs.S.DB().ExecContext(t.Context(), `DROP TRIGGER refuse_queue_hold`); err != nil {
		t.Fatal(err)
	}
	runSync(t, b, frame)
	wantQueueHolds(t, jobs, offer.JobID, "resent after a failed write", "drive_slot")
}

func TestQueueHoldRejectsRetiredOffers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retire func(*testing.T, *Bridge, *job.Store, *protocol.BrowserMessage)
	}{
		{"new attempt", func(t *testing.T, _ *Bridge, jobs *job.Store, offer *protocol.BrowserMessage) {
			if err := jobs.RecordEvent(t.Context(), offer.JobID, "job.retry_requested", nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"cancelled", func(t *testing.T, _ *Bridge, jobs *job.Store, offer *protocol.BrowserMessage) {
			if err := jobs.Cancel(t.Context(), offer.JobID, "user request"); err != nil {
				t.Fatal(err)
			}
		}},
		{"download started", func(t *testing.T, b *Bridge, _ *job.Store, offer *protocol.BrowserMessage) {
			runSync(t, b, inFrame(t, protocol.MsgDownloadStarted, offer.JobID,
				map[string]any{"download_id": 9, "filename": "paper.pdf"}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, offer := connectQueued(t)
			tc.retire(t, b, jobs, offer)
			runSync(t, b, queueHoldFrame(t, offer, "drive_slot"))
			wantQueueHolds(t, jobs, offer.JobID, tc.name)
		})
	}
}

func TestQueueHoldRequiresTheCurrentHolder(t *testing.T) {
	b, jobs, old := connectQueued(t)
	runSync(t, b, queueHoldFrame(t, old, "drive_slot"))
	const next = "sess-second-0000000000000000000000000"
	connect := func(session string) []*protocol.BrowserMessage {
		t.Helper()
		b.HostHello(session, protocol.HostRelayedFeatures, "", nil)
		msgs, _ := runSyncAs(t, b, session, helloWithFeatures(t, "1.2.3", queueHoldFeatures...))
		return msgs
	}
	// A second browser waits as pending. It names the live offer correctly, but
	// it does not hold that offer.
	if msgs := connect(next); countType(msgs, protocol.MsgJobOffer) != 0 {
		t.Fatal("the pending browser received an offer")
	}
	runSyncAs(t, b, next, queueHoldFrame(t, old, "pause"))
	wantQueueHolds(t, jobs, old.JobID, "pending browser", "drive_slot")

	for _, session := range []string{next, testSessionID} {
		if _, err := b.Sync(t.Context(), session, true, nil); err != nil {
			t.Fatal(err)
		}
	}
	fresh := firstOfType(connect(next), protocol.MsgJobOffer)
	if fresh == nil || fresh.MsgID == old.MsgID {
		t.Fatal("the new holder did not get its own offer")
	}
	runSyncAs(t, b, next, queuedAccept(t, fresh.JobID), queueHoldFrame(t, old, "pause"))
	wantQueueHolds(t, jobs, old.JobID, "offer of the earlier holder", "drive_slot")
	runSyncAs(t, b, next, queueHoldFrame(t, fresh, "drive_slot"))
	wantQueueHolds(t, jobs, old.JobID, "new holder", "drive_slot", "drive_slot")
}

// A notice about a queued paper must not free or take a place in the offer
// window: the papers behind it keep their order and count.
func TestQueueHoldLeavesTheOfferWindowAlone(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	for i := range maxOutstandingOffers + 2 {
		park(t, jobs, fmt.Sprintf("queue-hold-%d", i), handoffWork())
	}
	msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", queueHoldFeatures...))
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	msgs, _ = runSync(t, b, queueHoldFrame(t, offer, "drive_slot"))
	if countType(msgs, protocol.MsgJobOffer) != 0 {
		t.Fatal("a notice for an unqueued offer released its slot")
	}
	wantQueueHolds(t, jobs, offer.JobID, "not queued")
	msgs, _ = runSync(t, b, queuedAccept(t, offer.JobID))
	if countType(msgs, protocol.MsgJobOffer) != 1 {
		t.Fatal("the queued accept did not release one slot")
	}
	msgs, _ = runSync(t, b, queueHoldFrame(t, offer, "drive_slot"))
	if countType(msgs, protocol.MsgJobOffer) != 0 {
		t.Fatal("a queue notice released a second slot")
	}
	wantQueueHolds(t, jobs, offer.JobID, "queued", "drive_slot")
}
