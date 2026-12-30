// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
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

// Two institutions can share one resolver host. The next one still needs its
// own drive tuple and must not inherit the ended route's latch.
func TestNextInstitutionGetsAFreshDrive(t *testing.T) {
	b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
		cfg.Browser.OpenURLBase = "https://shared.example.edu/first"
		cfg.Browser.Resolvers = map[string]config.Institution{"a": {OpenURLBase: "https://shared.example.edu/second"}}
	})
	b.svc.ResolverAvailability = b.ResolverAvailability
	id := automaticHandoff(t, b, "")
	runSync(t, b, routeEpochHello(t))
	first, _ := offeredGenericEpoch(t, b, jobs, id)
	if err := b.outcome(t.Context(), id, "wrong-work", &protocol.ProviderOutcomePayload{Outcome: "wrong_work"}); err != nil {
		t.Fatal(err)
	}
	wantResolver(t, b, id, "a")
	row, err := jobs.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if latched, err := b.browserOfferLatched(t.Context(), *row, openHandoffAction(t, jobs, id)); err != nil || latched {
		t.Fatalf("next institution latched=%t err=%v", latched, err)
	}
	second, _ := offeredGenericEpoch(t, b, jobs, id)
	if second.DriveAttemptID == first.DriveAttemptID || !strings.HasPrefix(second.OpenURL, "https://shared.example.edu/second?") {
		t.Fatalf("next institution offer = %+v, want its own URL and a fresh drive", second)
	}
}
