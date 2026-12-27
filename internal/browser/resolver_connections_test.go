// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"testing"
	"time"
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
