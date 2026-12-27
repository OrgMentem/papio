// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"slices"
	"testing"

	"papio/internal/protocol"
)

// A native host older than the daemon ends the session on a frame it cannot
// decode, so a feature that sends one reaches only a session whose host declared
// it. Every other feature reaches both.
func TestHostRelayedFeatureReachesOnlyADeclaringHost(t *testing.T) {
	const feature = "host_relayed_test_v1"
	const newHost = "sess-new-host-000000000000000000000000"
	b, _, _, _ := newBridge(t)
	others := slices.Clone(b.Features)
	b.Features = append(b.Features, feature)
	b.hostRelayed = []string{feature}
	ackFeatures := func(msgs []*protocol.BrowserMessage) []string {
		t.Helper()
		ack := firstOfType(msgs, protocol.MsgHelloAck)
		if ack == nil {
			t.Fatalf("no hello_ack in %v", msgs)
		}
		return ack.Payload.(*protocol.HelloAckPayload).Features
	}

	old, _ := runSync(t, b, hello())
	if got := ackFeatures(old); !slices.Equal(got, others) {
		t.Fatalf("old host features = %v, want %v", got, others)
	}

	b.HostHello(newHost, []string{feature}, "", nil)
	pending, _ := runSyncAs(t, b, newHost, hello())
	if got := ackFeatures(pending); !slices.Equal(got, b.Features) {
		t.Fatalf("pending new host features = %v, want %v", got, b.Features)
	}
	// The holder leaves; the promoted session keeps what its own host declared.
	if _, err := b.Sync(t.Context(), testSessionID, true, nil); err != nil {
		t.Fatal(err)
	}
	promoted, _ := runSyncAs(t, b, newHost)
	if got := ackFeatures(promoted); !slices.Equal(got, b.Features) {
		t.Fatalf("promoted new host features = %v, want %v", got, b.Features)
	}
}

// The sign-out report is negotiated with the extension after the daemon's own
// list, and still needs a host that relays it.
func TestSignOutFeatureNeedsTheHostToo(t *testing.T) {
	b, _, _, _ := newBridge(t)
	b.hostRelayed = protocol.HostRelayedFeatures
	for _, host := range [][]string{nil, protocol.HostRelayedFeatures} {
		ack, err := b.helloAck(sessionRoleHolder, WideHelloAckMinExtensionVersion, []string{sessionSignOutFeature}, host...)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := protocol.DecodeBrowserMessage(ack)
		if err != nil {
			t.Fatal(err)
		}
		got := slices.Contains(msg.Payload.(*protocol.HelloAckPayload).Features, sessionSignOutFeature)
		if got != (host != nil) {
			t.Fatalf("host declared %v: advertised = %v", host, got)
		}
	}
}

// The recovery frames are new on the wire: a host that declared nothing gets
// neither the history list nor the inbox retry, and keeps everything else.
func TestAnOlderHostGetsNoRecoveryFeature(t *testing.T) {
	b, _, _, _ := newBridge(t)
	b.hostRelayed = protocol.HostRelayedFeatures
	msgs, _ := runSync(t, b, hello())
	got := firstOfType(msgs, protocol.MsgHelloAck).Payload.(*protocol.HelloAckPayload).Features
	for _, feature := range []string{protocol.AcquisitionPauseFeature, protocol.ReviewForgetFeature, protocol.TriageSnapshotSchema6Feature, protocol.TriageBatchRetryFeature} {
		if slices.Contains(got, feature) {
			t.Errorf("old host advertised %q", feature)
		}
	}
	if slices.Contains(got, protocol.WatchManageFeature) || slices.Contains(got, unavailableRecoveryFeature) || slices.Contains(got, triageRetryFeature) || !slices.Contains(got, statsFeature) {
		t.Fatalf("old host features = %v", got)
	}
}
