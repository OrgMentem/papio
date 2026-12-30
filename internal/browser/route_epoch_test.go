// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

func witnessRoute(t *testing.T, jobs *job.Store, id string) string {
	t.Helper()
	var route string
	err := jobs.S.DB().QueryRow(`SELECT route FROM route_memory_witnesses WHERE job_id=?`, id).Scan(&route)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return route
}

func eventCount(t *testing.T, jobs *job.Store, id, kind string) int {
	t.Helper()
	var n int
	if err := jobs.S.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE job_id=? AND kind=?`, id, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// parkRouteMemoryJob parks a job on its first route exactly as route
// selection does, with its route-memory witness.
func parkRouteMemoryJob(t *testing.T, jobs *job.Store, reqID, doi string, libraryFirst bool) string {
	t.Helper()
	ctx := context.Background()
	id := parkInstitutional(t, jobs, reqID, work.Work{DOI: doi, Title: "A Route Memory Paper"}, "")
	prefix, _, _ := strings.Cut(doi, "/")
	key, ok := job.NewRouteMemoryKey("", prefix)
	if !ok {
		t.Fatalf("no route memory key for %s", doi)
	}
	detail := job.PublisherFirstHandoffDetail
	if libraryFirst {
		detail = app.InstitutionalOpenURLHandoffDetail
		if recorded, err := jobs.RecordLibraryFirstOffer(ctx, id, "psychiatryonline", key); err != nil || !recorded {
			t.Fatalf("library-first recorded=%v err=%v", recorded, err)
		}
	} else if recorded, err := jobs.RecordPublisherFirstOffer(ctx, id, "psychiatryonline", key); err != nil || !recorded {
		t.Fatalf("publisher-first recorded=%v err=%v", recorded, err)
	}
	if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, detail, job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	return id
}

// Spec section 8.1: a publisher refusal on a publisher-first attempt gives
// exactly one library attempt. Two page callbacks can classify one refusal
// page, and provider_outcome names no attempt: the repeat, whether it rides
// in the same batch or the next, must leave the library attempt and its
// route-memory witness in place. Once the browser has begun the library
// attempt (it acknowledged the library offer), a refusal is the library's.
func TestRepeatedPublisherRefusalLeavesTheLibraryAttempt(t *testing.T) {
	ctx := context.Background()
	refusal := map[string]any{"outcome": "no_entitlement", "adapter_id": "psychiatryonline", "adapter_version": "0.1.1"}
	for _, sameBatch := range []bool{true, false} {
		t.Run(map[bool]string{true: "same batch", false: "next batch"}[sameBatch], func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			id := parkRouteMemoryJob(t, jobs, "publisher-refusal-repeat", "10.1176/appi.ajp.2026.1", false)
			runSync(t, b, routeEpochHello(t))
			_, publisherStart := offeredGenericEpoch(t, b, jobs, id)
			first, second := inFrame(t, protocol.MsgProviderOutcome, id, refusal), inFrame(t, protocol.MsgProviderOutcome, id, refusal)
			if sameBatch {
				runSync(t, b, first, second)
			} else {
				runSync(t, b, first)
				runSync(t, b, second)
			}
			if next := openHandoffAction(t, jobs, id); next.Detail != app.InstitutionalOpenURLHandoffDetail {
				t.Fatalf("open action = %+v, want the library route", next)
			}
			if row, err := jobs.Get(ctx, id); err != nil || row.State != job.StateAwaitingHuman {
				t.Fatalf("job=%+v err=%v, want awaiting_human", row, err)
			}
			if n := retryReasons(t, jobs, id, job.PublisherFirstFallbackReason); n != 1 {
				t.Fatalf("publisher-first fallbacks = %d, want 1", n)
			}
			if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
				t.Fatalf("attempt=%d err=%v", attempt, err)
			}
			if got := witnessRoute(t, jobs, id); got != "library_after_publisher_refusal" {
				t.Fatalf("witness route = %q, want the library witness", got)
			}
			if n := eventCount(t, jobs, id, "browser.route_outcome_superseded"); n != 1 {
				t.Fatalf("superseded outcomes recorded = %d, want 1", n)
			}
			if n := eventCount(t, jobs, id, "browser.no_entitlement_requeue"); n != 0 {
				t.Fatalf("library route marked spent %d times before it ran", n)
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

			runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, map[string]any{}))
			runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
			if row, err := jobs.Get(ctx, id); err != nil || row.State != job.StateResolving {
				t.Fatalf("job after the library refusal = %+v err=%v, want rediscovery", row, err)
			}
			if got := witnessRoute(t, jobs, id); got != "" {
				t.Fatalf("witness after the library refusal = %q, want none", got)
			}
			if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
				t.Fatalf("attempt after the library refusal = %d err=%v, want no new attempt", attempt, err)
			}
		})
	}
}

// The same fence in the reverse order: a library-first job's repeated
// library refusal leaves its one publisher fallback in place.
func TestRepeatedLibraryRefusalLeavesThePublisherFallback(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	id := parkRouteMemoryJob(t, jobs, "library-refusal-repeat", "10.1176/appi.ajp.2026.2", true)
	runSync(t, b, routeEpochHello(t))
	library, err := b.openHandoffForJob(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	refusal := map[string]any{"outcome": "no_entitlement"}
	runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, refusal), inFrame(t, protocol.MsgProviderOutcome, id, refusal))
	next := openHandoffAction(t, jobs, id)
	if next.Detail != job.PublisherFirstHandoffDetail {
		t.Fatalf("open action = %+v, want the publisher fallback", next)
	}
	// A fresh action: offer pacing measures it from the fallback, not from
	// the library handoff's creation.
	if next.ID == library.ID {
		t.Fatalf("publisher fallback reused the library action %d", library.ID)
	}
	if n := retryReasons(t, jobs, id, job.LibraryFirstFallbackReason); n != 1 {
		t.Fatalf("library-first fallbacks = %d, want 1", n)
	}
	if got := witnessRoute(t, jobs, id); got != "publisher_first" {
		t.Fatalf("witness route = %q, want the publisher witness", got)
	}
	if n := eventCount(t, jobs, id, "browser.route_outcome_superseded"); n != 1 {
		t.Fatalf("superseded outcomes recorded = %d, want 1", n)
	}
}

// Spec section 8.2: a library-first job whose library route lands on the
// wrong work, or whose drive ends with a terminal ui_changed, still has its
// publisher route: it takes the same one fallback. A security check and a
// PDF viewer keep their existing handling.
func TestLibraryFirstWrongWorkTakesThePublisherFallback(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		outcome      protocol.ProviderOutcomePayload
		wantFallback bool
	}{
		{"wrong work", protocol.ProviderOutcomePayload{Outcome: "wrong_work"}, true},
		{"terminal ui_changed", protocol.ProviderOutcomePayload{Outcome: "ui_changed", Detail: "Article agent fallback stopped [identity_missing]"}, true},
		{"security check", protocol.ProviderOutcomePayload{Outcome: "ui_changed", Detail: "security check on the provider page"}, false},
		{"PDF viewer", protocol.ProviderOutcomePayload{Outcome: "native_viewer_download_required"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			id := parkRouteMemoryJob(t, jobs, "library-first-wrong-work", "10.1176/appi.ajp.2026.3", true)
			runSync(t, b, routeEpochHello(t))
			payload := tc.outcome
			if err := b.outcome(ctx, id, "library-"+tc.name, &payload); err != nil {
				t.Fatal(err)
			}
			fallbacks := retryReasons(t, jobs, id, job.LibraryFirstFallbackReason)
			actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			publisherOpen := len(actions) == 1 && actions[0].Detail == job.PublisherFirstHandoffDetail
			if tc.wantFallback != (fallbacks == 1 && publisherOpen) {
				t.Fatalf("fallbacks=%d actions=%+v, want fallback=%v", fallbacks, actions, tc.wantFallback)
			}
		})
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

// Spec section 8.1: the library attempt after a publisher refusal goes
// through the institution's resolver. A publisher adapter's refusal is the
// kind of provider evidence that otherwise makes the scheduler try a
// publisher direct GET before the resolver; for this attempt it must not.
func TestLibraryFallbackIsNeverAPublisherDirectGet(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	wiley := protocol.ProviderOutcomePayload{Outcome: "no_entitlement", AdapterID: "wiley", AdapterVersion: "1.0.0"}

	// Control: the same evidence on an ordinary library job names the
	// publisher's direct route.
	ordinary := parkInstitutional(t, jobs, "direct-get-ordinary", work.Work{DOI: "10.1002/example.71", Title: "A Wiley Paper"}, "")
	if err := jobs.RecordEvent(ctx, ordinary, "browser.provider_outcome", map[string]any{"outcome": "no_entitlement", "adapter_id": "wiley"}); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, ordinary)
	if err != nil {
		t.Fatal(err)
	}
	if candidates, err := b.directRouteCandidates(ctx, *row); err != nil || len(candidates) == 0 {
		t.Fatalf("control direct routes = %+v err=%v, want the publisher family", candidates, err)
	}

	id := parkRouteMemoryJob(t, jobs, "direct-get-fallback", "10.1002/example.72", false)
	runSync(t, b, routeEpochHello(t))
	if err := b.outcome(ctx, id, "wiley-refusal", &wiley); err != nil {
		t.Fatal(err)
	}
	if next := openHandoffAction(t, jobs, id); next.Detail != app.InstitutionalOpenURLHandoffDetail {
		t.Fatalf("open action = %+v, want the library route", next)
	}
	row, err = jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if candidates, err := b.directRouteCandidates(ctx, *row); err != nil || len(candidates) != 0 {
		t.Fatalf("library fallback direct routes = %+v err=%v, want none", candidates, err)
	}
}

// A route fallback starts a new attempt, and an adoption belongs to the attempt
// that reported it. A refusal that arrives during the adoption waits for it: an
// adopted PDF or a retry supersedes the refusal, and a file that never arrived
// leaves the refusal to move the paper on once.
func TestRefusalWaitsForAdoption(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		file, retried bool
		wantState     string
		wantAcks      int
		wantFallbacks int
	}{
		{name: "adopted", file: true, wantState: job.StateReady, wantAcks: 1},
		{name: "missing file", wantState: job.StateAwaitingHuman, wantAcks: 1, wantFallbacks: 1},
		{name: "retried", retried: true, wantState: job.StateAwaitingHuman},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			b.adoptionGrace = 0
			t.Cleanup(b.CloseAcquisitionBackend)
			id := park(t, jobs, "refused-during-adoption", handoffWork())
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.OABrowserHandoffActionDetail("https://repository.example.org/paper.pdf"), job.Access(false, "anti_bot")); err != nil {
				t.Fatal(err)
			}
			syncWithin(t, b, testSessionID, hello())

			// An earlier file run of this paper keeps the reported download in
			// line, before validation closes the handoff.
			earlier := make(chan struct{})
			release := sync.OnceFunc(func() { close(earlier) })
			t.Cleanup(release)
			b.mu.Lock()
			b.adoptions[id] = earlier
			b.mu.Unlock()
			if tc.file {
				writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
			}
			if msgs := syncWithin(t, b, testSessionID, reportDownload(t, id, "paper.pdf", 535)); countAcks(msgs, id) != 0 {
				t.Fatal("the download was acknowledged before its adoption ran")
			}
			before := openHandoffAction(t, jobs, id)
			refusal := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"})
			syncWithin(t, b, testSessionID, refusal, refusal)
			syncWithin(t, b, testSessionID)
			if after := openHandoffAction(t, jobs, id); after.ID != before.ID || after.Revision != before.Revision || after.Detail != before.Detail {
				t.Fatalf("a refusal during the adoption changed the handoff from %+v to %+v", before, after)
			}
			if n := eventCount(t, jobs, id, "job.retry_requested"); n != 0 {
				t.Fatalf("a refusal during the adoption started %d attempts", n)
			}
			if tc.retried {
				if err := jobs.RecordEvent(ctx, id, "job.retry_requested", nil); err != nil {
					t.Fatal(err)
				}
			}

			release()
			b.adoptionRuns.Wait()
			acks := countAcks(syncWithin(t, b, testSessionID), id)
			acks += countAcks(syncWithin(t, b, testSessionID), id)
			if state := jobState(t, jobs, id); state != tc.wantState || acks != tc.wantAcks {
				t.Fatalf("state = %s with %d acks, want %s with %d", state, acks, tc.wantState, tc.wantAcks)
			}
			if n := retryReasons(t, jobs, id, job.OAFallbackReason); n != tc.wantFallbacks {
				t.Fatalf("fallbacks after the adoption = %d, want %d", n, tc.wantFallbacks)
			}
			if tc.wantState != job.StateAwaitingHuman {
				return
			}
			want := before.Detail
			if tc.wantFallbacks != 0 {
				want = app.InstitutionalOpenURLHandoffDetail
			}
			if got := openHandoffAction(t, jobs, id).Detail; got != want {
				t.Fatalf("open handoff = %q, want %q", got, want)
			}
		})
	}
}

// The ack of a finished adoption makes the browser drop its download, and a new
// attempt makes that ack stale. A held refusal therefore waits until the ack
// has reached the browser that reported the file, and no longer than that
// browser stays connected.
func TestHeldRefusalWaitsForTheAck(t *testing.T) {
	type fixture struct {
		b      *Bridge
		id     string
		settle func()                                   // ends the adoption; the file never arrived
		sync   func(session string, wantAcks int)       // one good Sync
		moved  func(when string, want bool)             // whether the refusal was applied
		during func(ctx context.Context, action func()) // one Sync of the reporter; action runs after its acks were drained
	}
	setup := func(t *testing.T) fixture {
		b, jobs, _, _ := newBridge(t)
		now := time.Now()
		b.now = func() time.Time { return now }
		b.adoptionGrace = 0
		t.Cleanup(b.CloseAcquisitionBackend)
		id := park(t, jobs, "refused-before-ack", handoffWork())
		if _, err := jobs.OpenHumanAction(t.Context(), id, handoffActionKind, app.OABrowserHandoffActionDetail("https://repository.example.org/paper.pdf"), job.Access(false, "anti_bot")); err != nil {
			t.Fatal(err)
		}
		syncWithin(t, b, sessA, materializationHello(t))
		syncWithin(t, b, sessB, materializationHello(t))
		if _, err := b.Claim(sessA); err != nil {
			t.Fatal(err)
		}
		earlier := make(chan struct{})
		release := sync.OnceFunc(func() { close(earlier) })
		t.Cleanup(release)
		b.mu.Lock()
		b.adoptions[id] = earlier
		b.mu.Unlock()
		syncWithin(t, b, sessA, reportDownload(t, id, "paper.pdf", 535))
		syncWithin(t, b, sessA, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
		return fixture{
			b: b, id: id,
			settle: func() {
				release()
				b.adoptionRuns.Wait()
			},
			sync: func(session string, wantAcks int) {
				t.Helper()
				if n := countAcks(syncWithin(t, b, session), id); n != wantAcks {
					t.Fatalf("acks = %d, want %d", n, wantAcks)
				}
			},
			moved: func(when string, want bool) {
				t.Helper()
				detail, fallbacks := openHandoffAction(t, jobs, id).Detail, retryReasons(t, jobs, id, job.OAFallbackReason)
				if got := detail == app.InstitutionalOpenURLHandoffDetail; got != want || (fallbacks == 1) != want {
					t.Fatalf("%s: open handoff = %q with %d fallbacks, want the refusal applied = %t", when, detail, fallbacks, want)
				}
			},
			during: func(ctx context.Context, action func()) {
				t.Helper()
				ran := false
				b.scheduleEligibleCandidates = func(context.Context, int, job.CandidateScheduleCursor) (job.CandidateSchedulePage, error) {
					ran = true
					action()
					return job.CandidateSchedulePage{}, nil
				}
				_, _ = b.Sync(ctx, sessA, false, nil)
				b.scheduleEligibleCandidates = nil
				if !ran {
					t.Fatal("the Sync never reached its scheduler")
				}
			},
		}
	}

	t.Run("settled after the drain", func(t *testing.T) {
		f := setup(t)
		f.during(t.Context(), f.settle)
		f.moved("ack not sent", false)
		f.sync(sessA, 1)
		f.moved("ack on this reply", false)
		f.sync(sessA, 0)
		f.moved("ack delivered", true)
	})
	t.Run("refusal after the adoption", func(t *testing.T) {
		f := setup(t)
		f.b.mu.Lock()
		delete(f.b.heldOutcomes, f.id)
		f.b.mu.Unlock()
		f.settle()
		refusal := inFrame(t, protocol.MsgProviderOutcome, f.id, map[string]any{"outcome": "no_entitlement"})
		if n := countAcks(syncWithin(t, f.b, sessA, refusal), f.id); n != 1 {
			t.Fatalf("acks beside the refusal = %d, want 1", n)
		}
		f.moved("ack on this reply", false)
		f.sync(sessA, 0)
		f.moved("ack delivered", true)
	})
	t.Run("failed reply", func(t *testing.T) {
		f := setup(t)
		f.settle()
		f.b.mu.Lock()
		f.b.fileReplies[sessA] = []*fileReply{{msgType: "not_a_frame", payload: struct{}{}}}
		f.b.mu.Unlock()
		if _, err := f.b.Sync(t.Context(), sessA, false, nil); !errors.Is(err, ErrOutboundFrame) {
			t.Fatalf("sync = %v, want a failed reply", err)
		}
		f.b.mu.Lock()
		delete(f.b.fileReplies, sessA)
		f.b.mu.Unlock()
		f.moved("reply failed", false)
		f.sync(sessA, 1)
		f.moved("ack on this reply", false)
		f.sync(sessA, 0)
		f.moved("ack delivered", true)
	})
	t.Run("cancelled reply", func(t *testing.T) {
		f := setup(t)
		f.settle()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.during(ctx, cancel)
		f.moved("reply cancelled", false)
		f.sync(sessA, 1)
		f.moved("ack on this reply", false)
		f.sync(sessA, 0)
		f.moved("ack delivered", true)
	})
	t.Run("demoted reporter", func(t *testing.T) {
		f := setup(t)
		if _, err := f.b.Claim(sessB); err != nil {
			t.Fatal(err)
		}
		f.settle()
		f.sync(sessB, 0)
		f.moved("ack owed to the old browser", false)
		f.sync(sessA, 1)
		f.moved("ack on the old browser's reply", false)
		f.sync(sessB, 0)
		f.moved("ack delivered", true)
	})
	t.Run("departed reporter", func(t *testing.T) {
		f := setup(t)
		if _, err := f.b.Claim(sessB); err != nil {
			t.Fatal(err)
		}
		f.settle()
		if _, err := f.b.Sync(t.Context(), sessA, true, nil); err != nil {
			t.Fatal(err)
		}
		f.sync(sessB, 0)
		f.moved("no browser waits for the ack", true)
	})
}

// Papers share one effect lane. Only a paper's own unsettled drive keeps it on
// a failed open-access route. A sibling's drive still delays the library drive.
func TestBlockedHandoffWaitsOnlyForItsOwnDrive(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		own    bool
		status job.EffectPermitStatus
	}{
		{"own held", true, job.EffectPermitHeld},
		{"own unknown", true, job.EffectPermitUnknownCompletion},
		{"sibling held", false, job.EffectPermitHeld},
		{"sibling unknown", false, job.EffectPermitUnknownCompletion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			id := park(t, jobs, "blocked-open-access", handoffWork())
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, app.OABrowserHandoffActionDetail("https://repository.example.org/paper.pdf"), job.Access(false, "anti_bot")); err != nil {
				t.Fatal(err)
			}
			owner := id
			if !tc.own {
				owner = parkInstitutional(t, jobs, "blocked-sibling", work.Work{DOI: "10.1002/example.43", Title: "Another Paper"}, "")
				if _, err := jobs.OpenHumanAction(ctx, owner, handoffActionKind, app.InstitutionalOpenURLHandoffDetail, job.Access(true, "paywall")); err != nil {
					t.Fatal(err)
				}
			}
			runSync(t, b, routeEpochHello(t))
			_, drive := offeredGenericEpoch(t, b, jobs, owner)
			if got := startOutcome(t, b, owner, drive); got != "started" {
				t.Fatalf("occupying drive = %q, want started", got)
			}
			setPermit := func(status job.EffectPermitStatus) {
				t.Helper()
				if _, err := jobs.S.DB().Exec(`UPDATE effect_permits SET status=? WHERE job_id=?`, string(status), owner); err != nil {
					t.Fatal(err)
				}
			}
			setPermit(tc.status)
			before := openHandoffAction(t, jobs, id)

			changed, err := b.fallbackBlockedHandoff(ctx, id, "ui_changed")
			if err != nil || changed == tc.own {
				t.Fatalf("fallback = %t, %v; want %t", changed, err, !tc.own)
			}
			after := openHandoffAction(t, jobs, id)
			if tc.own {
				if after.ID != before.ID || after.Revision != before.Revision || after.Detail != before.Detail ||
					retryReasons(t, jobs, id, job.OAFallbackReason) != 0 {
					t.Fatalf("refused fallback changed the handoff from %+v to %+v", before, after)
				}
				return
			}
			if after.Detail != app.InstitutionalOpenURLHandoffDetail || retryReasons(t, jobs, id, job.OAFallbackReason) != 1 {
				t.Fatalf("open action = %+v, want one library fallback", after)
			}
			_, library := offeredGenericEpoch(t, b, jobs, id)
			if got := startOutcome(t, b, id, library); got == "started" {
				t.Fatal("the library drive started while the sibling occupied the lane")
			}
			setPermit(job.EffectPermitSettled)
			if got := startOutcome(t, b, id, library); got != "started" {
				t.Fatalf("library drive after the sibling settled = %q, want started", got)
			}
		})
	}
}

// The switch retires the exact claim it names. The job's own institutional
// effect refuses the switch and keeps that claim; a sibling's effect does
// neither, and the sibling keeps its claim and permit.
func TestBlockedHandoffRetiresOnlyItsOwnClaim(t *testing.T) {
	ctx := context.Background()
	for _, own := range []bool{true, false} {
		t.Run(map[bool]string{true: "own effect", false: "sibling effect"}[own], func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			runSync(t, b, materializationHello(t))
			sibling := seedSurfaceCloseClaim(t, b, jobs, "blocked-claim-sibling", "route_issued")
			claim := seedSurfaceCloseClaim(t, b, jobs, "blocked-claim", "route_issued")
			candidate, err := jobs.GetBrowserCandidate(ctx, claim.CandidateID)
			if err != nil || candidate == nil {
				t.Fatalf("candidate = %+v, %v", candidate, err)
			}
			if _, err := jobs.OpenHumanAction(ctx, candidate.JobID, handoffActionKind, job.LibKeyHandoffDetail, job.HandoffAccess(job.LibKeyHandoffDetail)); err != nil {
				t.Fatal(err)
			}
			occupied, wantPhase, wantDetail := sibling, "abandoned", job.OpenURLFallbackDetail
			if own {
				occupied, wantPhase, wantDetail = claim, "route_issued", job.LibKeyHandoffDetail
			}
			seedLiveEffectPermitForClaim(t, jobs, occupied, "permit-blocked-claim")

			changed, err := jobs.AdvanceBlockedHandoff(ctx, openHandoffAction(t, jobs, candidate.JobID),
				job.OpenURLFallbackDetail, "provider_permission_missing", claim.BindingID)
			if err != nil || changed == own {
				t.Fatalf("advanced = %t, %v; want %t", changed, err, !own)
			}
			if got := openHandoffAction(t, jobs, candidate.JobID).Detail; got != wantDetail {
				t.Fatalf("open action = %q, want %q", got, wantDetail)
			}
			for _, want := range []struct{ id, phase string }{{claim.ID, wantPhase}, {sibling.ID, "route_issued"}} {
				if got, err := jobs.GetMaterializationClaim(ctx, want.id); err != nil || got == nil || got.Phase != want.phase {
					t.Fatalf("claim %s = %+v, %v; want phase %s", want.id, got, err, want.phase)
				}
			}
			var status string
			if err := jobs.S.DB().QueryRow(`SELECT status FROM effect_permits WHERE id='permit-blocked-claim'`).Scan(&status); err != nil || status != "held" {
				t.Fatalf("permit status = %q, %v; want held", status, err)
			}
		})
	}
}
