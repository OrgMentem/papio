// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"testing"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
)

// parkLibraryJob parks a delegated job on the institution's library route.
func parkLibraryJob(t *testing.T, jobs *job.Store, reqID string) string {
	t.Helper()
	id := parkInstitutional(t, jobs, reqID, handoffWork(), "")
	if _, err := jobs.OpenHumanAction(context.Background(), id, handoffActionKind, app.InstitutionalOpenURLHandoffDetail, job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	return id
}

// occupyLane starts a generic drive for a job of its own and returns the
// tuple whose permit now holds the global effect lane.
func occupyLane(t *testing.T, b *Bridge, jobs *job.Store, reqID string) (string, *protocol.ProviderDriveEpochStartRequestPayload) {
	t.Helper()
	id := parkLibraryJob(t, jobs, reqID)
	_, start := offeredGenericEpoch(t, b, jobs, id)
	if got := startOutcome(t, b, id, start); got != "started" {
		t.Fatalf("occupier start = %q", got)
	}
	return id, start
}

func settleEpoch(t *testing.T, b *Bridge, id string, start *protocol.ProviderDriveEpochStartRequestPayload) {
	t.Helper()
	frames, err := b.providerDriveEpochResult(context.Background(), id, &protocol.ProviderDriveEpochResultRequestPayload{
		DriveAttemptID: start.DriveAttemptID, Ordinal: start.Ordinal, Strategy: "generic", Revision: "1", Outcome: "unknown",
	})
	if err != nil || permitOutcome(t, frames) != "applied" {
		t.Fatalf("result for %s: %v", id, err)
	}
}

func jobOfferFor(msgs []*protocol.BrowserMessage, id string) *protocol.JobOfferPayload {
	for _, m := range msgs {
		if m.Type == protocol.MsgJobOffer && m.JobID == id {
			return m.Payload.(*protocol.JobOfferPayload)
		}
	}
	return nil
}

// Measured 2026-12-10: with one drive slot and nine delegated papers, the
// offers built while the first paper's agent held its permit carried no drive
// tuple, a job_offer is not re-sent, and those papers parked for a person.
// Two papers offered by the scheduler while a third holds the lane each get a
// tuple, are refused while the lane is held, and start in turn once it frees.
func TestOffersBuiltWhileAnotherPermitIsLiveCarryAStartableTuple(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, routeEpochHello(t))
	occupier, occupierStart := occupyLane(t, b, jobs, "lane-occupier")
	if live, err := jobs.LiveEffectPermit(ctx); err != nil || live == nil || live.JobID != occupier {
		t.Fatalf("live permit = %+v err=%v, want the occupier's", live, err)
	}
	second := parkLibraryJob(t, jobs, "lane-second")
	third := parkLibraryJob(t, jobs, "lane-third")

	msgs, _ := runSync(t, b)
	starts := map[string]*protocol.ProviderDriveEpochStartRequestPayload{}
	for _, id := range []string{second, third} {
		offer := jobOfferFor(msgs, id)
		if offer == nil {
			t.Fatalf("no job_offer for %s in %d frames", id, len(msgs))
		}
		if offer.DriveAttemptID == "" || offer.DriveOrdinal == nil || *offer.DriveOrdinal != 0 || offer.DriveStrategy != "generic" {
			t.Fatalf("offer for %s built during another permit carries no tuple: %+v", id, offer)
		}
		starts[id] = &protocol.ProviderDriveEpochStartRequestPayload{
			DriveAttemptID: offer.DriveAttemptID, Ordinal: *offer.DriveOrdinal, Strategy: "generic", Revision: offer.DriveRevision,
		}
		if got := startOutcome(t, b, id, starts[id]); got != "stale" {
			t.Fatalf("start for %s while the lane is held = %q, want stale", id, got)
		}
	}

	settleEpoch(t, b, occupier, occupierStart)
	if got := startOutcome(t, b, second, starts[second]); got != "started" {
		t.Fatalf("second start after the lane freed = %q", got)
	}
	if got := startOutcome(t, b, third, starts[third]); got != "stale" {
		t.Fatalf("third start while the second holds the lane = %q, want stale", got)
	}
	settleEpoch(t, b, second, starts[second])
	if got := startOutcome(t, b, third, starts[third]); got != "started" {
		t.Fatalf("third start after the second settled = %q", got)
	}
	for _, id := range []string{second, third} {
		if n := genericPermitCount(t, jobs, id); n != 1 {
			t.Fatalf("generic permits for %s = %d, want 1", id, n)
		}
	}
}

// A refreshed offer of the same job keeps its tuple, whether or not the lane
// was occupied when either offer was built: no second ordinal, no second
// attempt id.
func TestReofferDuringAnotherPermitKeepsTheSameTuple(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, routeEpochHello(t))
	id := parkLibraryJob(t, jobs, "reoffer-same")
	_, before := offeredGenericEpoch(t, b, jobs, id)
	occupier, occupierStart := occupyLane(t, b, jobs, "reoffer-occupier")
	_, during := offeredGenericEpoch(t, b, jobs, id)
	settleEpoch(t, b, occupier, occupierStart)
	_, after := offeredGenericEpoch(t, b, jobs, id)
	for _, got := range []*protocol.ProviderDriveEpochStartRequestPayload{during, after} {
		if got.DriveAttemptID != before.DriveAttemptID || got.Ordinal != before.Ordinal {
			t.Fatalf("re-offer tuple = %+v, want %+v", got, before)
		}
	}
	if n := eventCount(t, jobs, id, "browser.provider_drive_epoch_offered"); n != 1 {
		t.Fatalf("offered epochs = %d, want 1", n)
	}
}

// An offer built during another job's permit survives a daemon restart: the
// restarted daemon re-offers the same tuple, which starts once, and a second
// start of that ordinal grants no second permit.
func TestTupleOfferedDuringAnotherPermitStartsAfterARestart(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, routeEpochHello(t))
	occupier, occupierStart := occupyLane(t, b, jobs, "restart-occupier")
	id := parkLibraryJob(t, jobs, "restart-waiting")
	_, offered := offeredGenericEpoch(t, b, jobs, id)
	if got := startOutcome(t, b, id, offered); got != "stale" {
		t.Fatalf("start while the lane is held = %q, want stale", got)
	}
	settleEpoch(t, b, occupier, occupierStart)

	restarted := NewBridge(jobs, b.svc, b.triage, b.watchRunner, b.preview, b.captureStore, b.holdings, b.zotio, b.cfg, b.Version)
	runSync(t, restarted, routeEpochHello(t))
	_, reoffered := offeredGenericEpoch(t, restarted, jobs, id)
	if reoffered.DriveAttemptID != offered.DriveAttemptID || reoffered.Ordinal != offered.Ordinal {
		t.Fatalf("restarted re-offer = %+v, want %+v", reoffered, offered)
	}
	if got := startOutcome(t, restarted, id, reoffered); got != "started" {
		t.Fatalf("start after the restart = %q", got)
	}
	again := NewBridge(jobs, b.svc, b.triage, b.watchRunner, b.preview, b.captureStore, b.holdings, b.zotio, b.cfg, b.Version)
	runSync(t, again, routeEpochHello(t))
	if got := startOutcome(t, again, id, reoffered); got == "started" {
		t.Fatal("a second restart granted the same ordinal a second permit")
	}
	if n := genericPermitCount(t, jobs, id); n != 1 {
		t.Fatalf("generic permits = %d, want 1", n)
	}
}

// A tuple offered while the lane is occupied is still superseded by a route
// fallback: the old tuple never acts, and the fallback's fresh tuple starts
// once the lane frees.
func TestTupleOfferedDuringAnotherPermitIsSupersededByARouteFallback(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, routeEpochHello(t))
	occupier, occupierStart := occupyLane(t, b, jobs, "fallback-occupier")
	id := parkRouteMemoryJob(t, jobs, "fallback-waiting", "10.1176/appi.ajp.2026.20", false)
	_, publisher := offeredGenericEpoch(t, b, jobs, id)
	if err := b.outcome(ctx, id, "publisher-refusal", &protocol.ProviderOutcomePayload{Outcome: "no_entitlement", AdapterID: "psychiatryonline", AdapterVersion: "0.1.1"}); err != nil {
		t.Fatal(err)
	}
	if next := openHandoffAction(t, jobs, id); next.Detail != app.InstitutionalOpenURLHandoffDetail {
		t.Fatalf("open action = %+v, want the library fallback", next)
	}
	_, library := offeredGenericEpoch(t, b, jobs, id)
	if library.DriveAttemptID == publisher.DriveAttemptID {
		t.Fatal("the library fallback reused the publisher tuple")
	}
	settleEpoch(t, b, occupier, occupierStart)
	if got := startOutcome(t, b, id, publisher); got != "stale" {
		t.Fatalf("superseded publisher tuple start = %q, want stale", got)
	}
	if got := startOutcome(t, b, id, library); got != "started" {
		t.Fatalf("library tuple start = %q", got)
	}
}

// An unresolved legacy effect blocker (an effect an older binary started
// whose completion is unknown) fences every start, not the offer: the offer
// carries its tuple, the start is refused while the blocker stands, and the
// same tuple starts once the exact legacy result settles the blocker.
func TestTupleOfferedDuringALegacyBlockerStartsOnceItSettles(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	legacy := parkLibraryJob(t, jobs, "legacy-blocker")
	effectPermitOffer(t, jobs, legacy, "legacy-attempt", "other:legacy")
	if err := jobs.RecordEvent(ctx, legacy, "browser.provider_drive_epoch_started", map[string]any{
		"drive_attempt_id": "legacy-attempt", "ordinal": int64(0), "strategy": "generic", "revision": "1", "safety_domain": "other:legacy",
	}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ImportLegacyStartedEpochs(ctx); err != nil {
		t.Fatal(err)
	}
	if count, err := jobs.UnresolvedLegacyEffectBlockerCount(ctx); err != nil || count != 1 {
		t.Fatalf("legacy blockers = %d err=%v, want one", count, err)
	}
	runSync(t, b, routeEpochHello(t))
	id := parkLibraryJob(t, jobs, "legacy-waiting")
	_, start := offeredGenericEpoch(t, b, jobs, id)
	if got := startOutcome(t, b, id, start); got != "stale" {
		t.Fatalf("start while a legacy blocker stands = %q, want stale", got)
	}
	settleEpoch(t, b, legacy, &protocol.ProviderDriveEpochStartRequestPayload{DriveAttemptID: "legacy-attempt", Ordinal: 0, Strategy: "generic", Revision: "1"})
	if count, err := jobs.UnresolvedLegacyEffectBlockerCount(ctx); err != nil || count != 0 {
		t.Fatalf("legacy blockers after the exact result = %d err=%v, want none", count, err)
	}
	if got := startOutcome(t, b, id, start); got != "started" {
		t.Fatalf("start after the legacy blocker settled = %q", got)
	}
}
