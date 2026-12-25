// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"papio/internal/protocol"
)

// failOffers makes every generic offer fail with an ordinary application
// error, the way a full disk or a busy database does, until restored.
func failOffers(t *testing.T, b *Bridge) (restore func()) {
	t.Helper()
	exec := func(statement string) {
		t.Helper()
		if _, err := b.jobs.S.DB().ExecContext(context.Background(), statement); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER reject_offer_epoch BEFORE INSERT ON events
		WHEN NEW.kind = 'browser.provider_drive_epoch_offered'
		BEGIN SELECT RAISE(ABORT, 'offer event rejected'); END`)
	return func() { exec(`DROP TRIGGER reject_offer_epoch`) }
}

// syncTolerant is one native-host round trip: an application failure keeps the
// session and delivers nothing.
func syncTolerant(t *testing.T, b *Bridge, sessionID string, frames ...json.RawMessage) []*protocol.BrowserMessage {
	t.Helper()
	out, err := b.Sync(context.Background(), sessionID, false, frames)
	if err != nil {
		if errors.Is(err, ErrInvalidFrame) || errors.Is(err, ErrOutboundFrame) {
			t.Fatalf("sync failed the session: %v", err)
		}
		return nil
	}
	msgs := make([]*protocol.BrowserMessage, 0, len(out))
	for _, raw := range out {
		msg, err := protocol.DecodeBrowserMessage(raw)
		if err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

func permitHello(t *testing.T) json.RawMessage {
	return helloWithFeatures(t, "0.16.0", providerDriveEpochV1Feature, effectPermitFeature)
}

// A browser promoted by `papio browser use` drops every offer until the
// holder hello_ack arrives. That ack is sent once, so a poll that fails after
// consuming it must not take it along.
func TestPromotionAckSurvivesAFailedPoll(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSyncAs(t, b, sessA, permitHello(t))
	runSyncAs(t, b, sessB, permitHello(t))
	park(t, jobs, "wr_promotion_ack", handoffWork())
	restore := failOffers(t, b)
	if _, err := b.Claim(sessB); err != nil {
		t.Fatal(err)
	}
	msgs := syncTolerant(t, b, sessB)
	restore()
	msgs = append(msgs, syncTolerant(t, b, sessB)...)
	if countType(msgs, protocol.MsgHelloAck) != 1 {
		t.Fatalf("promoted session got %d hello_ack frames, want 1: %+v", countType(msgs, protocol.MsgHelloAck), msgs)
	}
	if countType(msgs, protocol.MsgJobOffer) != 1 {
		t.Fatalf("promoted session got no offer after the failure cleared: %+v", msgs)
	}
}

func TestHelloAckSurvivesAFailedPoll(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	park(t, jobs, "wr_hello_ack", handoffWork())
	restore := failOffers(t, b)
	msgs := syncTolerant(t, b, sessA, permitHello(t))
	restore()
	msgs = append(msgs, syncTolerant(t, b, sessA)...)
	if countType(msgs, protocol.MsgHelloAck) != 1 {
		t.Fatalf("hello went unanswered: %+v", msgs)
	}
}

// The same holds when the failing step is the inbound frame, not the poll.
func TestOneShotFramesSurviveAFailedInboundFrame(t *testing.T) {
	gate := func(t *testing.T, jobID string) json.RawMessage {
		return inFrame(t, protocol.MsgAgentGateV2, jobID, gateNotice("authority_lost"))
	}
	setup := func(t *testing.T) (*Bridge, string) {
		b, jobs, _, _ := newBridge(t)
		runSyncAs(t, b, sessA, helloWithFeatures(t, "0.16.0", protocol.AgentActionsV2Feature))
		runSyncAs(t, b, sessB, helloWithFeatures(t, "0.16.0", protocol.AgentActionsV2Feature))
		id := park(t, jobs, "wr_inbound_failure", handoffWork())
		if _, err := jobs.S.DB().ExecContext(context.Background(), `CREATE TRIGGER reject_gate BEFORE INSERT ON events
			WHEN NEW.kind = 'browser.agent_gate_refused'
			BEGIN SELECT RAISE(ABORT, 'gate event rejected'); END`); err != nil {
			t.Fatal(err)
		}
		return b, id
	}
	t.Run("holder ack", func(t *testing.T) {
		b, id := setup(t)
		if _, err := b.Claim(sessB); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Sync(context.Background(), sessB, false, []json.RawMessage{gate(t, id)}); err == nil {
			t.Fatal("the inbound failure must still reach the host")
		}
		if msgs := syncTolerant(t, b, sessB); countType(msgs, protocol.MsgHelloAck) != 1 {
			t.Fatalf("promoted session never got its hello_ack: %+v", msgs)
		}
	})
	t.Run("dev reload", func(t *testing.T) {
		b, id := setup(t)
		if _, _, err := b.RequestDevReload(""); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Sync(context.Background(), sessA, false, []json.RawMessage{gate(t, id)}); err == nil {
			t.Fatal("the inbound failure must still reach the host")
		}
		if b.arbitration.reloadReserved(b.now()) {
			t.Fatal("the slot is reserved for a reload that never left the daemon")
		}
		if msgs := syncTolerant(t, b, sessA); countType(msgs, protocol.MsgDevReload) != 1 {
			t.Fatalf("dev_reload was lost: %+v", msgs)
		}
	})
}
