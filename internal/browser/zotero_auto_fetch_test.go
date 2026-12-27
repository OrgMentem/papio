// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"slices"
	"testing"

	"papio/internal/protocol"
	"papio/internal/watch"
	"papio/internal/zotio"
)

func TestZoteroAutoFetchSwitchesExistingBackfillWatches(t *testing.T) {
	ctx := context.Background()
	b, _, _, _ := newBridgeWithHoldingsAndZotio(t, nil, &zotio.Service{})
	runSync(t, b, helloAs("1.2.3"))
	ask := func(enabled *bool) protocol.ZoteroAutoFetchResultPayload {
		t.Helper()
		msgs, _ := runSync(t, b, inFrame(t, protocol.MsgZoteroAutoFetchRequest, "", protocol.ZoteroAutoFetchRequestPayload{
			RequestID: "zotero-0001", Enabled: enabled,
		}))
		result := firstOfType(msgs, protocol.MsgZoteroAutoFetchResult)
		if result == nil {
			t.Fatalf("no result in %v", msgs)
		}
		return *result.Payload.(*protocol.ZoteroAutoFetchResultPayload)
	}
	on, off := true, false
	want := func(step string, got protocol.ZoteroAutoFetchResultPayload, available, enabled bool) {
		t.Helper()
		if got.RequestID != "zotero-0001" || got.Available != available || got.Enabled != enabled {
			t.Fatalf("%s = %+v, want available=%v enabled=%v", step, got, available, enabled)
		}
	}

	// A discovery watch is not a Zotero backfill, and the switch creates none.
	watches := b.watchRunner.Store
	if _, err := watches.Create(ctx, watch.CreateInput{Query: "open access", CadenceHours: 24, PerRunCap: 5}); err != nil {
		t.Fatal(err)
	}
	want("on without a backfill watch", ask(&on), false, false)
	if list, err := watches.List(ctx); err != nil || len(list) != 1 {
		t.Fatalf("watches = %+v, %v; want only the discovery watch", list, err)
	}

	created, err := watches.Create(ctx, watch.CreateInput{Kind: watch.KindBackfill, CadenceHours: 24, PerRunCap: 5})
	if err != nil {
		t.Fatal(err)
	}
	want("read", ask(nil), true, false)
	want("on", ask(&on), true, true)
	want("on again", ask(&on), true, true)
	triggers, err := watches.ChangeTriggers(ctx)
	if err != nil || len(triggers) != 1 || triggers[0].WatchID != created.ID {
		t.Fatalf("change triggers = %+v, %v; want only watch %d", triggers, err, created.ID)
	}
	want("off", ask(&off), true, false)
}

// An older native host ends the session on the switch's frame, so only a
// session whose host declared the feature is offered it.
func TestZoteroAutoFetchIsOfferedOnlyThroughADeclaringHost(t *testing.T) {
	offered := func(declare bool) bool {
		t.Helper()
		b, _, _, _ := newBridge(t)
		b.hostRelayed = protocol.HostRelayedFeatures
		if declare {
			b.HostHello(testSessionID, protocol.HostRelayedFeatures, "", nil)
		}
		msgs, _ := runSync(t, b, helloAs("1.2.3"))
		ack := firstOfType(msgs, protocol.MsgHelloAck)
		if ack == nil {
			t.Fatalf("no hello_ack in %v", msgs)
		}
		return slices.Contains(ack.Payload.(*protocol.HelloAckPayload).Features, protocol.ZoteroAutoFetchFeature)
	}
	if offered(false) || !offered(true) {
		t.Fatalf("offered to an old host = %v, to a new host = %v; want false, true", offered(false), offered(true))
	}
}

func TestZoteroAutoFetchIsUnavailableWithoutZotio(t *testing.T) {
	b, _, _, _ := newBridge(t)
	if _, err := b.watchRunner.Store.Create(context.Background(), watch.CreateInput{Kind: watch.KindBackfill, CadenceHours: 24, PerRunCap: 5}); err != nil {
		t.Fatal(err)
	}
	runSync(t, b, helloAs("1.2.3"))
	on := true
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgZoteroAutoFetchRequest, "", protocol.ZoteroAutoFetchRequestPayload{RequestID: "zotero-0001", Enabled: &on}))
	result := firstOfType(msgs, protocol.MsgZoteroAutoFetchResult)
	if result == nil || result.Payload.(*protocol.ZoteroAutoFetchResultPayload).Available {
		t.Fatalf("result = %+v, want unavailable", msgs)
	}
	if triggers, err := b.watchRunner.Store.ChangeTriggers(context.Background()); err != nil || len(triggers) != 0 {
		t.Fatalf("change triggers = %+v, %v; want none", triggers, err)
	}
}
