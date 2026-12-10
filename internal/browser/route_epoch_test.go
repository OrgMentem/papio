// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

func routeEpochHello(t *testing.T) []byte {
	t.Helper()
	return helloWithFeatures(t, "0.21.0", effectPermitFeature, providerDriveEpochV1Feature)
}

// offeredGenericEpoch builds the job's delegated offer and returns the
// generic drive tuple it carries.
func offeredGenericEpoch(t *testing.T, b *Bridge, jobs *job.Store, id string) (*protocol.JobOfferPayload, *protocol.ProviderDriveEpochStartRequestPayload) {
	t.Helper()
	row, err := jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := b.offer(*row, openHandoffAction(t, jobs, id), config.ModeDelegated)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := protocol.DecodeBrowserMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	offer := msg.Payload.(*protocol.JobOfferPayload)
	if offer.AccessMode != config.ModeDelegated || offer.DriveAttemptID == "" || offer.DriveOrdinal == nil ||
		offer.DriveStrategy != "generic" || offer.DriveRevision != "1" {
		t.Fatalf("delegated offer carries no generic drive epoch: %+v", offer)
	}
	return offer, &protocol.ProviderDriveEpochStartRequestPayload{
		DriveAttemptID: offer.DriveAttemptID, Ordinal: *offer.DriveOrdinal, Strategy: "generic", Revision: "1",
	}
}

func startOutcome(t *testing.T, b *Bridge, id string, start *protocol.ProviderDriveEpochStartRequestPayload) string {
	t.Helper()
	frames, err := b.providerDriveEpochStart(context.Background(), id, start)
	if err != nil {
		t.Fatal(err)
	}
	return permitOutcome(t, frames)
}

func genericPermitCount(t *testing.T, jobs *job.Store, id string) int {
	t.Helper()
	var n int
	if err := jobs.S.DB().QueryRow(`SELECT COUNT(*) FROM effect_permits WHERE job_id=? AND effect_kind=?`, id, string(job.EffectKindGenericDrive)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func retryReasons(t *testing.T, jobs *job.Store, id, reason string) int {
	t.Helper()
	var n int
	if err := jobs.S.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE job_id=? AND kind='job.retry_requested'
		AND json_extract(detail_json,'$.reason')=?`, id, reason).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Spec agent-actions-v2 section 1 item 4: the extension's agent acts only
// under a held permit for a generic drive epoch, and it must not need the
// generic planner to have produced a candidate first. Every kind of delegated
// handoff offer carries the tuple, and provider_drive_epoch_start with that
// tuple alone grants the permit. A daemon restart in the middle does not
// grant a second permit for the same ordinal.
func TestEveryDelegatedHandoffOfferGrantsAGenericPermitWithoutACandidate(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		park   func(t *testing.T, b *Bridge, jobs *job.Store) string
		domain string
	}{
		{"publisher first with a packaged adapter", func(t *testing.T, b *Bridge, jobs *job.Store) string {
			id, _ := parkPublisherFirst(t, jobs, "epoch-packaged")
			return id
		}, "publisher:doi.org"},
		{"publisher first generic", func(t *testing.T, b *Bridge, jobs *job.Store) string {
			b.cfg.Browser.OpenAthensDomain = "example.edu"
			id := parkInstitutional(t, jobs, "epoch-generic", work.Work{DOI: "10.1287/isre.2026.0001", Title: "A Generic Publisher Paper"}, "")
			if recorded, err := jobs.RecordPublisherFirstOffer(ctx, id, "generic", job.RouteMemoryKey{}); err != nil || !recorded {
				t.Fatalf("recorded=%v err=%v", recorded, err)
			}
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, job.PublisherFirstHandoffDetail, job.Access(true, "paywall")); err != nil {
				t.Fatal(err)
			}
			return id
		}, ""},
		{"open-access browser handoff", func(t *testing.T, b *Bridge, jobs *job.Store) string {
			id := park(t, jobs, "epoch-open-access", handoffWork())
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.OABrowserHandoffActionDetail("https://repository.example.org/paper.pdf"), job.Access(false, "anti_bot")); err != nil {
				t.Fatal(err)
			}
			return id
		}, ""},
		{"library route", func(t *testing.T, b *Bridge, jobs *job.Store) string {
			id := parkInstitutional(t, jobs, "epoch-library", handoffWork(), "")
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.InstitutionalOpenURLHandoffDetail, job.Access(true, "paywall")); err != nil {
				t.Fatal(err)
			}
			return id
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			id := tc.park(t, b, jobs)
			runSync(t, b, routeEpochHello(t))
			_, start := offeredGenericEpoch(t, b, jobs, id)
			// No generic candidate exists: the job has no provider_generic
			// history at all.
			events, err := jobs.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if kind, _ := event["kind"].(string); kind == "browser.provider_drive_epoch_started" {
					t.Fatalf("epoch started before the extension asked: %+v", event)
				}
			}
			if got := startOutcome(t, b, id, start); got != "started" {
				t.Fatalf("start = %q, want started", got)
			}
			permit, err := jobs.GetEffectPermitByIdentity(ctx, job.EffectPermitIdentity{
				JobID: id, Kind: job.EffectKindGenericDrive, DriveAttemptID: start.DriveAttemptID,
				Ordinal: start.Ordinal, Strategy: "generic", Revision: "1",
			})
			if err != nil || permit == nil || permit.Status != job.EffectPermitHeld {
				t.Fatalf("permit=%+v err=%v, want held", permit, err)
			}
			if tc.domain != "" && permit.SafetyDomainID != tc.domain {
				t.Fatalf("permit domain = %q, want %q", permit.SafetyDomainID, tc.domain)
			}

			restarted := NewBridge(jobs, b.svc, b.triage, b.watchRunner, b.preview, b.captureStore, b.holdings, b.zotio, b.cfg, b.Version)
			runSync(t, restarted, routeEpochHello(t))
			if got := startOutcome(t, restarted, id, start); got == "started" {
				t.Fatal("a restarted daemon granted the same ordinal a second permit")
			}
			if n := genericPermitCount(t, jobs, id); n != 1 {
				t.Fatalf("generic permits = %d, want 1", n)
			}
		})
	}
}

// Spec section 8.1: a publisher refusal on a publisher-first attempt gives
// exactly one library attempt. A second refusal reported for the job does
// not start another one.
func TestPublisherNoEntitlementGivesExactlyOneLibraryAttempt(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	id, _ := parkPublisherFirst(t, jobs, "publisher-refusal-once")
	runSync(t, b, routeEpochHello(t))
	_, publisherStart := offeredGenericEpoch(t, b, jobs, id)
	refusal := protocol.ProviderOutcomePayload{Outcome: "no_entitlement", AdapterID: "psychiatryonline", AdapterVersion: "0.1.1"}
	if err := b.outcome(ctx, id, "publisher-refusal-1", &refusal); err != nil {
		t.Fatal(err)
	}
	if next := openHandoffAction(t, jobs, id); next.Detail != app.InstitutionalOpenURLHandoffDetail {
		t.Fatalf("after the refusal the open action = %+v, want the library route", next)
	}
	if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
		t.Fatalf("attempt=%d err=%v", attempt, err)
	}
	_, libraryStart := offeredGenericEpoch(t, b, jobs, id)
	if libraryStart.DriveAttemptID == publisherStart.DriveAttemptID {
		t.Fatal("the library attempt reused the publisher's drive epoch")
	}
	// The publisher tuple was offered but never started; the fallback
	// superseded it, so it can never act.
	if got := startOutcome(t, b, id, publisherStart); got != "stale" {
		t.Fatalf("superseded publisher tuple start = %q, want stale", got)
	}

	duplicate := refusal
	if err := b.outcome(ctx, id, "publisher-refusal-2", &duplicate); err != nil {
		t.Fatal(err)
	}
	if n := retryReasons(t, jobs, id, job.PublisherFirstFallbackReason); n != 1 {
		t.Fatalf("publisher-first fallbacks = %d, want 1", n)
	}
	if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
		t.Fatalf("attempt after the second refusal = %d err=%v, want no new attempt", attempt, err)
	}
	if actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{id}); err != nil || len(actions) != 0 {
		t.Fatalf("open actions after the second refusal = %+v err=%v, want none", actions, err)
	}
}

// Spec section 8.2: a job submitted after route memory exists gets the
// library route first and the publisher route second, each in its own
// attempt and drive epoch; when both refuse, no third attempt starts and the
// job returns to rediscovery with the institutional route proven empty.
func TestLibraryFirstRefusalHandsTheJobToThePublisherOnce(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	w := work.Work{DOI: "10.1016/j.libraryfirst.2026.1", Title: "A Library First Paper"}
	id := parkInstitutional(t, jobs, "library-first-bridge", w, "")
	if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.InstitutionalOpenURLHandoffDetail, job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	key, ok := job.NewRouteMemoryKey("", "10.1016")
	if !ok {
		t.Fatal("route memory key refused")
	}
	if recorded, err := jobs.RecordLibraryFirstOffer(ctx, id, "sciencedirect", key); err != nil || !recorded {
		t.Fatalf("library-first recorded=%v err=%v", recorded, err)
	}
	runSync(t, b, routeEpochHello(t))
	libraryOffer, libraryStart := offeredGenericEpoch(t, b, jobs, id)
	if libraryOffer.OpenURL == "https://doi.org/"+w.DOI {
		t.Fatalf("library-first job offered the publisher first: %+v", libraryOffer)
	}
	if got := startOutcome(t, b, id, libraryStart); got != "started" {
		t.Fatalf("library start = %q", got)
	}
	if frames, err := b.providerDriveEpochResult(ctx, id, &protocol.ProviderDriveEpochResultRequestPayload{
		DriveAttemptID: libraryStart.DriveAttemptID, Ordinal: libraryStart.Ordinal, Strategy: "generic", Revision: "1", Outcome: "blocked",
	}); err != nil || permitOutcome(t, frames) != "applied" {
		t.Fatalf("library result: %v", err)
	}
	if err := b.outcome(ctx, id, "library-refusal", &protocol.ProviderOutcomePayload{Outcome: "no_entitlement"}); err != nil {
		t.Fatal(err)
	}
	if next := openHandoffAction(t, jobs, id); next.Detail != job.PublisherFirstHandoffDetail {
		t.Fatalf("after the library refusal the open action = %+v, want the publisher route", next)
	}
	if row, err := jobs.Get(ctx, id); err != nil || row.State != job.StateAwaitingHuman {
		t.Fatalf("job=%+v err=%v, want awaiting_human", row, err)
	}
	if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
		t.Fatalf("attempt=%d err=%v", attempt, err)
	}
	publisherOffer, publisherStart := offeredGenericEpoch(t, b, jobs, id)
	if publisherOffer.OpenURL != "https://doi.org/"+w.DOI || publisherStart.DriveAttemptID == libraryStart.DriveAttemptID {
		t.Fatalf("publisher offer = %+v, want the DOI in a fresh epoch", publisherOffer)
	}
	if got := startOutcome(t, b, id, libraryStart); got == "started" {
		t.Fatal("the settled library tuple acted again")
	}
	if got := startOutcome(t, b, id, publisherStart); got != "started" {
		t.Fatalf("publisher start = %q", got)
	}
	if frames, err := b.providerDriveEpochResult(ctx, id, &protocol.ProviderDriveEpochResultRequestPayload{
		DriveAttemptID: publisherStart.DriveAttemptID, Ordinal: publisherStart.Ordinal, Strategy: "generic", Revision: "1", Outcome: "blocked",
	}); err != nil || permitOutcome(t, frames) != "applied" {
		t.Fatalf("publisher result: %v", err)
	}
	if err := b.outcome(ctx, id, "publisher-refusal", &protocol.ProviderOutcomePayload{Outcome: "no_entitlement", AdapterID: "sciencedirect", AdapterVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil || row.State != job.StateResolving {
		t.Fatalf("job=%+v err=%v, want rediscovery after both routes refused", row, err)
	}
	if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
		t.Fatalf("attempt after both refusals = %d err=%v, want no third attempt", attempt, err)
	}
	if exhausted, err := b.institutionalRouteRequeued(ctx, id); err != nil || !exhausted {
		t.Fatalf("institutional route proven empty=%v err=%v", exhausted, err)
	}
}
