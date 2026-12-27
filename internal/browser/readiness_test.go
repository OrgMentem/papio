// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
)

func TestResolverReadinessFencesSignInToTheServingBrowser(t *testing.T) {
	b, _, _, _ := newBridge(t)
	now := time.Now().UTC()
	b.now = func() time.Time { return now }
	connectResolverBrowsers(t, b)
	read := func(name string) ResolverReadiness {
		t.Helper()
		r, err := b.ResolverReadiness(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := read("east"); r.Route != "resolver" || r.Holder || r.Evidence != "" || !b.arbitration.isHolder(sessA) {
		t.Fatalf("pending browser should not claim the session or imply sign-in: %+v", r)
	}
	observe := func(verdict string) {
		t.Helper()
		now = now.Add(time.Millisecond)
		runSyncAs(t, b, sessA, inFrame(t, protocol.MsgSessionEvidence, "", map[string]any{
			"evidence": verdict, "origin_hint": "https://west.example.edu", "at": now.Format(time.RFC3339Nano),
		}))
	}
	observe("warm_verified")
	if r := read("west"); r.Route != "shared" || !r.Holder || r.Evidence != job.ProfileEvidenceWarmVerified {
		t.Fatalf("missing library page evidence: %+v", r)
	}
	observe("signed_out")
	if r := read("west"); r.Evidence != job.ProfileEvidenceSignedOut {
		t.Fatalf("expired sign-in still looks usable: %+v", r)
	}
	if _, err := b.Claim(sessB); err != nil {
		t.Fatal(err)
	}
	if r := read("west"); !r.Mismatch || r.Evidence != "" {
		t.Fatalf("manual selection inherited another browser's evidence: %+v", r)
	}
	now = now.Add(sessionStaleAfter + time.Second)
	if r := read("east"); r.Route != "" || r.Holder {
		t.Fatalf("stale browser still routable: %+v", r)
	}
}
