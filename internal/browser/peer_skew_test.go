// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"fmt"
	"slices"
	"testing"

	"papio/internal/protocol"
)

// Keep the daemon and backlog alive while replacing the worker and host.
// A prior holder's permissions must not survive a downgrade or a reconnect.
func TestPeerSkewHolderReplacement(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	b.hostRelayed = protocol.HostRelayedFeatures
	for i := range maxOutstandingOffers + 1 {
		park(t, jobs, fmt.Sprintf("skew-%d", i), handoffWork())
	}
	const receipt = "adapter_download_receipt_v1"
	const yield = "handoff_permission_yield_v1"
	both := []string{"effect_permit_v1", receipt, yield}
	var prior *protocol.BrowserMessage
	for i, tc := range []struct {
		version                string
		worker, host           []string
		wantReceipt, wantYield bool
	}{
		{"0.16.0", both, protocol.HostRelayedFeatures, true, true},
		{"0.16.0", both, nil, false, false},
		{"0.16.0", both, []string{receipt}, true, false},
		{"0.16.0", both, []string{yield}, false, true},
		{"0.14.0", both, protocol.HostRelayedFeatures, false, false},
		{"0.16.0", both[:1], protocol.HostRelayedFeatures, false, false},
		{"0.16.0", both, protocol.HostRelayedFeatures, true, true},
	} {
		session := fmt.Sprintf("sess-skew-%024d", i)
		if tc.host != nil {
			b.HostHello(session, tc.host, "", nil)
		}
		msgs, _ := runSyncAs(t, b, session, helloWithFeatures(t, tc.version, tc.worker...))
		ack := firstOfType(msgs, protocol.MsgHelloAck)
		if ack == nil || countType(msgs, protocol.MsgJobOffer) != maxOutstandingOffers {
			t.Fatalf("session %d: expected hello and a full offer window, got %v", i, msgs)
		}
		features := ack.Payload.(*protocol.HelloAckPayload).Features
		if slices.Contains(features, receipt) != tc.wantReceipt || slices.Contains(features, yield) != tc.wantYield {
			t.Fatalf("session %d: unexpected capabilities %v", i, features)
		}
		current := firstOfType(msgs, protocol.MsgJobOffer)
		if prior != nil {
			out, _ := runSyncAs(t, b, session, permissionYield(t, prior))
			if countType(out, protocol.MsgJobOffer) != 0 {
				t.Fatalf("session %d: stale reply released a slot", i)
			}
		}
		out, _ := runSyncAs(t, b, session, permissionYield(t, current))
		if (countType(out, protocol.MsgJobOffer) == 1) != tc.wantYield {
			t.Fatalf("session %d: permission yield produced %d offers", i, countType(out, protocol.MsgJobOffer))
		}
		prior = current
		if _, err := b.Sync(t.Context(), session, true, nil); err != nil {
			t.Fatal(err)
		}
	}
}
