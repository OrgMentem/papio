// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
)

func TestResolverReadinessRecoversFromProbeSignOutOnly(t *testing.T) {
	b := resolverBridge(t)
	ctx := context.Background()
	runSync(t, b, hello())
	record := func(id string, verdict job.ProfileEvidenceVerdict, source job.ProfileEvidenceSource, at time.Time) {
		t.Helper()
		ok, _, err := b.recordProfileEvidence(ctx, id, "b", "", verdict, source, at.Format(time.RFC3339Nano))
		if err != nil || !ok {
			t.Fatalf("%s: accepted=%v err=%v", id, ok, err)
		}
	}
	check := func(want job.ProfileEvidenceVerdict, preferred string) {
		t.Helper()
		r, err := b.ResolverReadiness(ctx, "b")
		if err != nil || r.Evidence != want || r.Shared != "" {
			t.Fatalf("readiness=%+v err=%v, want %s without sharing", r, err, want)
		}
		if got := b.svc.PreferredResolver(ctx, handoffWork(), []string{"a", "b"}); got != preferred {
			t.Fatalf("preferred %s, want %s", got, preferred)
		}
	}
	const out, warm = job.ProfileEvidenceSignedOut, job.ProfileEvidenceWarmVerified
	const probe, provider = job.ProfileEvidenceProbe, job.ProfileEvidenceProviderOutcome
	before := time.Now().Add(-time.Minute)
	record("logout", out, probe, before)
	record("delayed", warm, probe, before.Add(time.Second))
	record("future", warm, probe, time.Now().Add(time.Hour))
	record("not-probe", warm, provider, time.Now())
	check(out, "a")
	record("fresh", warm, probe, time.Now())
	check(warm, "b")

	profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, "b")
	if err != nil || profile == nil {
		t.Fatalf("profile: %v", err)
	}
	o, ok, err := b.jobs.CurrentProfileEvidence(ctx, profile.ID, profile.Revision, b.arbitration.generation())
	if err != nil || !ok || o.Verdict != out {
		t.Fatalf("probe changed revocation: %+v %v", o, err)
	}
	for _, other := range []job.ProfileEvidenceObservation{
		{InstitutionProfileID: profile.ID, InstitutionProfileRevision: profile.Revision + 1, BrowserHolderGeneration: o.BrowserHolderGeneration},
		{InstitutionProfileID: profile.ID, InstitutionProfileRevision: profile.Revision, BrowserHolderGeneration: o.BrowserHolderGeneration + 1},
		{InstitutionProfileID: "other", InstitutionProfileRevision: profile.Revision, BrowserHolderGeneration: o.BrowserHolderGeneration},
	} {
		other.DaemonReceivedAt = o.DaemonReceivedAt
		if found, err := b.jobs.WarmProbeAfterSignOut(ctx, other); err != nil || found {
			t.Fatalf("probe crossed fence %+v: found=%v err=%v", other, found, err)
		}
	}
	record("again", out, probe, time.Now())
	check(out, "a")
	record("refused", out, provider, time.Now())
	record("passive", out, probe, time.Now())
	record("after-refusal", warm, probe, time.Now())
	check(out, "a")
}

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
