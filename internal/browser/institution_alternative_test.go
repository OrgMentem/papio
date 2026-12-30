// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/resolver"
	"papio/internal/work"
)

const resolverFallbackEventReason = "resolver_fallback"

// submittedOpenURL is the link for automaticHandoff's work, which is submitted
// with a DOI and no other metadata.
func submittedOpenURL(base string) string {
	return app.OpenURL(base, work.Work{DOI: handoffWork().DOI})
}

func offeredURL(t *testing.T, msgs []*protocol.BrowserMessage) string {
	t.Helper()
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	if offer == nil {
		t.Fatal("no replacement offer")
	}
	return offer.Payload.(*protocol.JobOfferPayload).OpenURL
}

func wantResolver(t *testing.T, b *Bridge, id, want string) {
	t.Helper()
	row, err := b.jobs.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateAwaitingHuman || row.Policy.Resolver != want {
		t.Fatalf("job is %s at %q, want awaiting_human at %q", row.State, row.Policy.Resolver, want)
	}
}

// The library's LibKey link and its OpenURL each get one turn before another
// institution does, whichever way the link ends.
func TestLibKeyFailureTriesOwnOpenURLBeforeAnotherInstitution(t *testing.T) {
	for _, outcome := range []string{"no_entitlement", "document_delivery_available", "wrong_work", "ui_changed"} {
		t.Run(outcome, func(t *testing.T) {
			b, jobs, cfg, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
				cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeLink, 42
				cfg.Browser.Resolvers = map[string]config.Institution{"a": {OpenURLBase: "https://a.example.edu/open"}}
			})
			b.svc.ResolverAvailability = b.ResolverAvailability
			id := automaticHandoff(t, b, "")
			msgs, _ := runSync(t, b, hello())
			if got := offeredURL(t, msgs); !strings.HasPrefix(got, "https://libkey.io/") {
				t.Fatalf("first offer = %q, want the LibKey link", got)
			}
			end := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": outcome})

			msgs, _ = runSync(t, b, end)
			if got := offeredURL(t, msgs); got != submittedOpenURL(cfg.Browser.OpenURLBase) {
				t.Fatalf("second offer = %q, want the same institution's OpenURL", got)
			}
			wantResolver(t, b, id, "default")

			// A repeat of the link's ending says nothing about the OpenURL.
			runSync(t, b, end)
			wantResolver(t, b, id, "default")
			if got := openHandoffAction(t, jobs, id).Detail; got != job.OpenURLFallbackDetail {
				t.Fatalf("repeat changed the OpenURL attempt to %q", got)
			}

			runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
			msgs, _ = runSync(t, b, end)
			if got := offeredURL(t, msgs); got != submittedOpenURL("https://a.example.edu/open") {
				t.Fatalf("third offer = %q, want the unused institution", got)
			}
			wantResolver(t, b, id, "a")
			if retryReasons(t, jobs, id, job.LibKeyFallbackReason) != 1 || retryReasons(t, jobs, id, resolverFallbackEventReason) != 1 {
				t.Fatal("expected one attempt per route")
			}
		})
	}
}

// An unpinned paper opens every library once before rediscovery, although an
// open copy comes first and each refusal is reported twice. The repair pass
// must not end a library's turn, and the open copy that rediscovery offers
// must not bring a refused library back.
func TestAutomaticPaperTriesEveryLibraryAroundOpenAccess(t *testing.T) {
	const (
		first  = "https://repository.example.org/item/1"
		second = "https://repository.example.org/item/2"
	)
	for _, outcome := range []string{"no_entitlement", "document_delivery_available"} {
		t.Run(outcome, func(t *testing.T) {
			b := resolverBridge(t)
			ctx := t.Context()
			// The candidates rank by source name.
			for i, target := range []string{first, second} {
				b.svc.Resolvers = append(b.svc.Resolvers, app.ResolverEntry{Adapter: landingSource{
					Source: "source-" + string(rune('a'+i)), URL: target, Version: resolver.VersionPublished,
					AccessBasis: resolver.AccessOpen, ReuseLicense: "unknown", IdentityConfidence: 1,
				}, Policy: config.Source{Enabled: true}})
			}
			b.svc.Fetch = func(context.Context, resolver.Candidate, string) (fetch.Result, error) {
				t.Error("a landing page reached the daemon downloader")
				return fetch.Result{}, &fetch.Error{Class: fetch.ClassInvalid}
			}
			id, err := b.svc.Submit(ctx, protocol.WorkRequest{
				SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_every_library",
				Identifiers: &protocol.Identifiers{DOI: handoffWork().DOI},
			})
			if err != nil {
				t.Fatal(err)
			}
			state := func(want string) *job.Row {
				t.Helper()
				row, err := b.jobs.Get(ctx, id)
				if err != nil || row.State != want {
					t.Fatalf("job = %+v, %v; want %s", row, err, want)
				}
				return row
			}
			process := func(from string) {
				t.Helper()
				if err := b.svc.Process(ctx, state(from)); err != nil {
					t.Fatal(err)
				}
			}
			attempts := map[string]bool{}
			// open takes the one new offer, lets the repair pass run while the
			// route is parked, and finishes the route's drive.
			open := func(msgs []*protocol.BrowserMessage, library, want string) {
				t.Helper()
				if n := countType(msgs, protocol.MsgJobOffer); n != 1 {
					t.Fatalf("job offers = %d, want one for %s", n, want)
				}
				offer := firstOfType(msgs, protocol.MsgJobOffer).Payload.(*protocol.JobOfferPayload)
				if offer.OpenURL != want || offer.DriveOrdinal == nil || attempts[offer.DriveAttemptID] {
					t.Fatalf("offer = %+v, want a new drive attempt at %s", offer, want)
				}
				attempts[offer.DriveAttemptID] = true
				action := openHandoffAction(t, b.jobs, id)
				if err := b.svc.HandoffRepairer().RunDue(ctx); err != nil {
					t.Fatal(err)
				}
				wantResolver(t, b, id, library)
				if got := openHandoffAction(t, b.jobs, id); got.ID != action.ID || got.Detail != action.Detail {
					t.Fatalf("the repair pass replaced %+v with %+v", action, got)
				}
				runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
				for _, kind := range []string{"browser.provider_drive_epoch_started", "browser.provider_drive_epoch_result"} {
					if err := b.jobs.RecordEvent(ctx, id, kind, map[string]any{
						"drive_attempt_id": offer.DriveAttemptID, "ordinal": *offer.DriveOrdinal,
						"strategy": offer.DriveStrategy, "revision": offer.DriveRevision,
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			refusal := func() []byte {
				return inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": outcome})
			}

			process(job.StateQueued)
			msgs, _ := runSync(t, b, routeEpochHello(t))
			open(msgs, "default", first)
			for _, library := range []struct{ name, base string }{
				{"default", b.cfg.Browser.OpenURLBase},
				{"a", "https://a.example.edu/open"},
				{"b", "https://b.example.edu/open"},
			} {
				msgs, _ = runSync(t, b, refusal(), refusal())
				if n := countEvents(t, b.jobs, id, "browser.no_entitlement_requeue"); n != 0 {
					t.Fatalf("libraries were marked spent before %s had its turn", library.name)
				}
				open(msgs, library.name, submittedOpenURL(library.base))
			}
			runSync(t, b, refusal())
			process(job.StateResolving)

			msgs, _ = runSync(t, b)
			open(msgs, "b", second)
			msgs, _ = runSync(t, b, refusal())
			if row := state(job.StateUnavailable); row.TerminalReason != outcome {
				t.Fatalf("terminal reason = %q, want %q", row.TerminalReason, outcome)
			}
			if countType(msgs, protocol.MsgJobOffer) != 0 {
				t.Fatal("a refused library was offered again")
			}
			if fallbacks, requeues := retryReasons(t, b.jobs, id, resolverFallbackEventReason),
				countEvents(t, b.jobs, id, "browser.no_entitlement_requeue"); fallbacks != 2 || requeues != 1 {
				t.Fatalf("library switches = %d, requeues = %d; want 2 and 1", fallbacks, requeues)
			}
		})
	}
}

func TestPageFailureTriesEachUnusedInstitutionOnce(t *testing.T) {
	for _, outcome := range []string{"wrong_work", "ui_changed"} {
		t.Run(outcome, func(t *testing.T) {
			b := resolverBridge(t)
			id := automaticHandoff(t, b, "")
			runSync(t, b, hello())
			end := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": outcome, "detail": "No source-controlled adapter matched this provider page."})
			for _, name := range []string{"a", "b"} {
				msgs, _ := runSync(t, b, end, end)
				if got, want := offeredURL(t, msgs), submittedOpenURL("https://"+name+".example.edu/open"); got != want {
					t.Fatalf("offer = %q, want %q", got, want)
				}
				runSync(t, b, end)
				wantResolver(t, b, id, name)
				runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
			}
			for range 2 {
				runSync(t, b, end)
				wantResolver(t, b, id, "b")
				action, err := b.openHandoffForJob(t.Context(), id)
				if err != nil || action == nil || action.Kind != manualDownloadActionKind {
					t.Fatalf("exhausted institutions left %+v, %v; want a manual download", action, err)
				}
			}
			if n := countEvents(t, b.jobs, id, "job.retry_requested"); n != 2 {
				t.Fatalf("started %d further attempts, want 2", n)
			}
		})
	}
}

func TestPublisherThenLibraryThenUnusedInstitution(t *testing.T) {
	b := resolverBridge(t)
	id := automaticHandoff(t, b, "")
	if ok, err := b.jobs.RecordPublisherFirstOffer(t.Context(), id, "sage", job.RouteMemoryKey{}); err != nil || !ok {
		t.Fatalf("publisher-first = %t, %v", ok, err)
	}
	if _, err := b.jobs.OpenHumanAction(t.Context(), id, handoffActionKind, job.PublisherFirstHandoffDetail, job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	runSync(t, b, hello())
	runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "ui_changed"}))
	wantResolver(t, b, id, "default")
	if got := openHandoffAction(t, b.jobs, id).Detail; got != app.InstitutionalOpenURLHandoffDetail {
		t.Fatalf("after the publisher = %q, want the library", got)
	}
	runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
	runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "wrong_work"}))
	wantResolver(t, b, id, "a")
	if n := countEvents(t, b.jobs, id, "job.retry_requested"); n != 2 {
		t.Fatalf("started %d further attempts, want 2", n)
	}
}

func TestPageFailureKeepsInstitution(t *testing.T) {
	for _, tc := range []string{"pinned", "conservative", "security", "sign-in", "open sign-in step", "held effect", "explicit publisher retry", "finished download"} {
		t.Run(tc, func(t *testing.T) {
			b := resolverBridge(t)
			pin, want := "", "default"
			if tc == "pinned" {
				pin, want = "a", "a"
			}
			id := automaticHandoff(t, b, pin)
			payload := protocol.ProviderOutcomePayload{Outcome: "ui_changed"}
			if tc == "explicit publisher retry" {
				if _, err := b.jobs.OpenHumanAction(t.Context(), id, handoffActionKind, job.PublisherHandoffDetail, job.Access(true, "landing_page")); err != nil {
					t.Fatal(err)
				}
			}
			runSync(t, b, hello())
			switch tc {
			case "conservative":
				b.cfg.AccessMode = config.ModeConservative
			case "security":
				payload.Detail = "The page shows a security check."
			case "sign-in":
				payload.Detail = "This paper needs your own sign-in."
			case "open sign-in step":
				if _, err := b.jobs.OpenHumanAction(t.Context(), id, "human_auth_required", "sign in", job.Access(true, "paywall")); err != nil {
					t.Fatal(err)
				}
			case "held effect":
				if _, err := b.jobs.S.DB().ExecContext(t.Context(), `INSERT INTO effect_permits
					(id,job_id,job_attempt_revision,browser_holder_generation,safety_domain_id,effect_kind,drive_attempt_id,ordinal,strategy,revision,status,created_at,updated_at)
					VALUES ('test',?,1,1,'domain','generic_drive','attempt',1,'generic','1','held',datetime('now'),datetime('now'))`, id); err != nil {
					t.Fatal(err)
				}
			case "finished download":
				b.pendingDownloads[browserDownloadKey{JobID: id}] = pendingBrowserDownload{}
			}
			if err := b.outcome(t.Context(), id, "page-failure", &payload); err != nil {
				t.Fatal(err)
			}
			wantResolver(t, b, id, want)
			if countEvents(t, b.jobs, id, "job.retry_requested") != 0 {
				t.Fatal("page failure started another attempt")
			}
		})
	}
}

// Papers run in parallel and share one effect lane. A sibling's live effect
// must not end this paper's search while an institution is unused.
func TestSiblingEffectDoesNotEndInstitutionSearch(t *testing.T) {
	for _, outcome := range []string{"no_entitlement", "wrong_work", "ui_changed"} {
		t.Run(outcome, func(t *testing.T) {
			b := resolverBridge(t)
			id := automaticHandoff(t, b, "")
			sibling := park(t, b.jobs, "wr_sibling", work.Work{DOI: "10.1002/example.43", Title: "Another Paper"})
			runSync(t, b, hello())
			if _, err := b.jobs.S.DB().ExecContext(t.Context(), `INSERT INTO effect_permits
				(id,job_id,job_attempt_revision,browser_holder_generation,safety_domain_id,effect_kind,drive_attempt_id,ordinal,strategy,revision,status,created_at,updated_at)
				VALUES ('sibling',?,1,1,'domain','generic_drive','attempt',1,'generic','1','held',datetime('now'),datetime('now'))`, sibling); err != nil {
				t.Fatal(err)
			}
			if err := b.outcome(t.Context(), id, "route-ended", &protocol.ProviderOutcomePayload{Outcome: outcome}); err != nil {
				t.Fatal(err)
			}
			wantResolver(t, b, id, "a")
		})
	}
}

// A sign-in that returned is finished, although its action stays open. A
// sign-in that started again still belongs to the user.
func TestPageFailureAfterSignIn(t *testing.T) {
	for _, again := range []bool{false, true} {
		name, want := "returned", "a"
		if again {
			name, want = "started again", "default"
		}
		t.Run(name, func(t *testing.T) {
			b := resolverBridge(t)
			id := automaticHandoff(t, b, "")
			runSync(t, b, hello())
			if err := b.outcome(t.Context(), id, "sign-in", &protocol.ProviderOutcomePayload{Outcome: "human_auth_required"}); err != nil {
				t.Fatal(err)
			}
			wantResolver(t, b, id, "default")
			runSync(t, b, inFrame(t, protocol.MsgAuthReturned, id, map[string]any{"elapsed_ms": 900}))
			if again {
				runSync(t, b, inFrame(t, protocol.MsgAuthPending, id, map[string]any{}))
			}
			if err := b.outcome(t.Context(), id, "page-failure", &protocol.ProviderOutcomePayload{Outcome: "ui_changed"}); err != nil {
				t.Fatal(err)
			}
			wantResolver(t, b, id, want)
			if again {
				return
			}
			actions, err := b.jobs.ListOpenHumanActionsForJobs(t.Context(), []string{id})
			if err != nil || len(actions) != 1 || actions[0].Kind != handoffActionKind {
				t.Fatalf("open actions = %+v, %v; want only the next institution's handoff", actions, err)
			}
		})
	}
}

// A refusal that arrives while the user still owes consent is late. It must
// leave the terms step, the handoff and the institution as they are. Once the
// step is closed, a refusal moves the paper on.
func TestRefusalKeepsOwedConsent(t *testing.T) {
	for _, outcome := range []string{"no_entitlement", "document_delivery_available"} {
		t.Run(outcome, func(t *testing.T) {
			b := resolverBridge(t)
			ctx := t.Context()
			id := automaticHandoff(t, b, "")
			runSync(t, b, hello())
			runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "terms_acceptance_required"}))
			before, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
			if err != nil || len(before) != 2 {
				t.Fatalf("open actions = %+v, %v; want the handoff and the terms step", before, err)
			}
			unchanged := func() {
				t.Helper()
				wantResolver(t, b, id, "default")
				after, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
				if err != nil || len(after) != len(before) {
					t.Fatalf("open actions = %+v, %v; want %+v", after, err, before)
				}
				for i := range before {
					if after[i].ID != before[i].ID || after[i].Kind != before[i].Kind || after[i].Revision != before[i].Revision {
						t.Fatalf("open actions = %+v, want %+v", after, before)
					}
				}
			}
			refusal := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": outcome})

			runSync(t, b, refusal, refusal)
			unchanged()
			if retries, requeues := countEvents(t, b.jobs, id, "job.retry_requested"),
				countEvents(t, b.jobs, id, "browser.no_entitlement_requeue"); retries != 0 || requeues != 0 {
				t.Fatalf("a late refusal started %d attempts and spent the library %d times", retries, requeues)
			}
			// Consent can open between the bridge's check and the switch.
			if ok, err := b.jobs.AdvanceResolver(ctx, openHandoffAction(t, b.jobs, id), "default", "a",
				app.InstitutionalOpenURLHandoffDetail, outcome); err != nil || ok {
				t.Fatalf("switch with consent owed = %t, %v", ok, err)
			}
			unchanged()

			for _, action := range before {
				if action.Kind == termsActionKind {
					if err := b.jobs.ResolveHumanAction(ctx, action.ID, "resolved"); err != nil {
						t.Fatal(err)
					}
				}
			}
			runSync(t, b, refusal)
			wantResolver(t, b, id, "a")
		})
	}
}

// Two institutions can share one resolver host. The next one still needs its
// own drive tuple, whether a poll or an explicit open offers it, even after the
// ended route's drive started and settled. Its own drive then counts as spent.
func TestNextInstitutionGetsAFreshDrive(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		name := "poll"
		if explicit {
			name = "explicit open"
		}
		t.Run(name, func(t *testing.T) {
			b, _, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
				cfg.Browser.OpenURLBase = "https://shared.example.edu/first"
				cfg.Browser.Resolvers = map[string]config.Institution{"a": {OpenURLBase: "https://shared.example.edu/second"}}
			})
			b.svc.ResolverAvailability = b.ResolverAvailability
			id := automaticHandoff(t, b, "")

			// drive starts and settles the generic epoch that an offer carries.
			drive := func(msgs []*protocol.BrowserMessage) *protocol.JobOfferPayload {
				t.Helper()
				msg := firstOfType(msgs, protocol.MsgJobOffer)
				if msg == nil {
					t.Fatal("no job offer")
				}
				offer := msg.Payload.(*protocol.JobOfferPayload)
				if offer.DriveAttemptID == "" || offer.DriveOrdinal == nil {
					t.Fatalf("offer carries no drive epoch: %+v", offer)
				}
				if got := startOutcome(t, b, id, &protocol.ProviderDriveEpochStartRequestPayload{
					DriveAttemptID: offer.DriveAttemptID, Ordinal: *offer.DriveOrdinal,
					Strategy: offer.DriveStrategy, Revision: offer.DriveRevision,
				}); got != "started" {
					t.Fatalf("drive start = %q, want started", got)
				}
				frames, err := b.providerDriveEpochResult(t.Context(), id, &protocol.ProviderDriveEpochResultRequestPayload{
					DriveAttemptID: offer.DriveAttemptID, Ordinal: *offer.DriveOrdinal,
					Strategy: offer.DriveStrategy, Revision: offer.DriveRevision, Outcome: "html",
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := permitOutcome(t, frames); got != "applied" {
					t.Fatalf("drive result = %q, want applied", got)
				}
				return offer
			}
			poll := func() []*protocol.BrowserMessage {
				t.Helper()
				if explicit {
					if queued, live, err := b.FocusHandoffs(t.Context(), []string{id}); err != nil || !live || queued != 1 {
						t.Fatalf("explicit open: queued=%d live=%t err=%v", queued, live, err)
					}
				}
				msgs, _ := runSync(t, b)
				return msgs
			}

			msgs, _ := runSync(t, b, routeEpochHello(t))
			first := drive(msgs)
			if err := b.outcome(t.Context(), id, "wrong-work", &protocol.ProviderOutcomePayload{Outcome: "wrong_work"}); err != nil {
				t.Fatal(err)
			}
			wantResolver(t, b, id, "a")

			msgs = poll()
			if explicit && firstOfType(msgs, protocol.MsgHandoffFocus) == nil {
				t.Fatal("explicit open sent no focus")
			}
			second := drive(msgs)
			if second.DriveAttemptID == first.DriveAttemptID || !strings.HasPrefix(second.OpenURL, "https://shared.example.edu/second?") {
				t.Fatalf("next institution offer = %+v, want its own URL and a fresh drive", second)
			}

			delete(b.offered, id)
			if firstOfType(poll(), protocol.MsgJobOffer) != nil {
				t.Fatal("the next institution's spent drive was offered again")
			}
		})
	}
}
