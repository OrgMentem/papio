// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
)

func TestResolverConnections(t *testing.T) {
	now := time.Unix(1000, 0)
	b := &Bridge{now: func() time.Time { return now }, arbitration: newSessionArbitration(nil)}
	holder := &browserSession{ID: "holder", LastSyncAt: now}
	pending := &browserSession{ID: "pending", LastSyncAt: now, affinity: resolverAffinity{declared: true, resolver: "named"}}
	b.arbitration.holder = holder
	b.arbitration.pending[pending.ID] = pending
	check := func(wantDefault, wantNamed int) {
		t.Helper()
		got := b.ResolverConnections([]string{"default", "named"})
		if got["default"] != wantDefault || got["named"] != wantNamed {
			t.Fatalf("got ranks %d, %d; want %d, %d", got["default"], got["named"], wantDefault, wantNamed)
		}
		if b.arbitration.holder != holder || b.arbitration.pending[pending.ID] != pending {
			t.Fatal("ranking changed browser ownership")
		}
	}
	check(1, 2)
	holder.affinity = resolverAffinity{declared: true, resolver: "default"}
	check(2, 2)
	holder.manual = true
	check(3, 1)
	holder.Outdated = true
	check(0, 0)
	holder.Outdated = false
	holder.LastSyncAt = now.Add(-sessionStaleAfter - time.Nanosecond)
	check(0, 2)
	holder.manual = false
	holder.LastSyncAt = now
	holder.affinity = resolverAffinity{declared: true}
	pending.Outdated = true
	check(0, 0)
	pending.Outdated = false
	pending.LastSyncAt = now.Add(-pendingExpireAfter - time.Second)
	check(0, 0)
}

// The preferred browser stops polling while the first library is working.
// Its pending session remains visible, but cannot take the next offer until
// it reconnects. The active library must not get another library's URL.
func TestResolverFallbackRoutesToLiveBrowserBeforeStalePreference(t *testing.T) {
	b := resolverBridge(t)
	now := time.Now()
	b.now = func() time.Time { return now }
	b.cfg.Browser.ProfileResolvers = map[string]string{"p-1": "default", "p-2": "a", "p-3": "b"}
	b.svc.Config.Browser.DefaultResolver = "a"
	connect := func(session, profile string) {
		t.Helper()
		b.HostHello(session, protocol.HostRelayedFeatures, "", &profile)
		runSyncAs(t, b, session, hello())
	}
	connect(sessA, "p-1")
	id := automaticHandoff(t, b, "")
	accept := func(session, name, base string) {
		t.Helper()
		msgs, _ := runSyncAs(t, b, session)
		if n := countType(msgs, protocol.MsgJobOffer); n != 1 || offeredURL(t, msgs) != submittedOpenURL(base) || !b.arbitration.isHolder(session) {
			t.Fatalf("wanted one %s offer in %s, got %+v", name, session, msgs)
		}
		wantResolver(t, b, id, name)
		runSyncAs(t, b, session, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
	}
	accept(sessA, "default", b.cfg.Browser.OpenURLBase)
	connect(testSessionID, "p-2")
	for range 2 {
		now = now.Add(sessionStaleAfter/2 + time.Second)
		runSyncAs(t, b, sessA)
	}
	connect(sessB, "p-3")
	refuse := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"})
	end := func(session string) {
		t.Helper()
		msgs, _ := runSyncAs(t, b, session, refuse, refuse)
		if countType(msgs, protocol.MsgJobOffer) != 0 {
			t.Fatal("a different library's offer reached the refusing browser")
		}
	}
	end(sessA)
	accept(sessB, "b", "https://b.example.edu/open")
	connect(testSessionID, "p-2")
	end(sessB)
	accept(testSessionID, "a", "https://a.example.edu/open")
	runSyncAs(t, b, testSessionID, refuse)
	if state := jobState(t, b.jobs, id); state != job.StateResolving || retryReasons(t, b.jobs, id, resolverFallbackEventReason) != 2 ||
		countEvents(t, b.jobs, id, "browser.no_entitlement_requeue") != 1 {
		t.Fatalf("want exactly one visit to each library then rediscovery, got %s", state)
	}
}

func TestResolverLateConnectionAfterRepeatedRefusal(t *testing.T) {
	b := resolverBridge(t)
	id := automaticHandoff(t, b, "")
	b.cfg.Browser.ProfileResolvers = map[string]string{"p-1": "default", "p-2": "b"}
	first, second := "p-1", "p-2"
	b.HostHello(sessA, protocol.HostRelayedFeatures, "", &first)
	runSyncAs(t, b, sessA, hello())
	refuse := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "document_delivery_available"})
	runSyncAs(t, b, sessA, refuse, refuse)
	wantResolver(t, b, id, "a")
	b.HostHello(sessB, protocol.HostRelayedFeatures, "", &second)
	runSyncAs(t, b, sessB, hello())
	runSyncAs(t, b, sessA)
	msgs, _ := runSyncAs(t, b, sessB)
	if got := offeredURL(t, msgs); got != submittedOpenURL("https://b.example.edu/open") {
		t.Fatalf("late connection received %q", got)
	}
	wantResolver(t, b, id, "b")
	for range 2 {
		msgs, _ = runSyncAs(t, b, sessB, refuse)
		if countType(msgs, protocol.MsgJobOffer) != 0 {
			t.Fatal("duplicate refusal reopened a route")
		}
		wantResolver(t, b, id, "b")
	}
}
