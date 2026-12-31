// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

func resolverBridge(t *testing.T) *Bridge {
	t.Helper()
	b, _, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
		cfg.Browser.Resolvers = map[string]config.Institution{"a": {OpenURLBase: "https://a.example.edu/open"}, "b": {OpenURLBase: "https://b.example.edu/open"}}
	})
	b.svc.ResolverAvailability = b.ResolverAvailability
	return b
}

func automaticHandoff(t *testing.T, b *Bridge, pin string) string {
	t.Helper()
	ctx := context.Background()
	id, err := b.svc.Submit(ctx, protocol.WorkRequest{SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_auto_resolver", Identifiers: &protocol.Identifiers{DOI: handoffWork().DOI}, Resolver: pin})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]string{{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFetching}, {job.StateFetching, job.StateAwaitingHuman}} {
		if err := b.jobs.Transition(ctx, id, step[0], step[1], map[string]any{"reason": "institutional_handoff"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.jobs.OpenHumanAction(ctx, id, handoffActionKind, app.InstitutionalOpenURLHandoffDetail, job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestResolverSelectionDuringBrowserSubmit(t *testing.T) {
	b := resolverBridge(t)
	runSync(t, b, hello())
	runSync(t, b, inFrame(t, protocol.MsgSessionEvidence, "", map[string]any{
		"evidence": "warm_verified", "origin_hint": "https://b.example.edu", "at": time.Now().UTC().Format(time.RFC3339),
	}))
	ack := sendWorkAcquire(t, b, protocol.WorkAcquirePayload{Input: "10.1000/browser-submit"})
	row, err := b.jobs.Get(context.Background(), ack.JobID)
	if err != nil || row.Policy.Resolver != "b" {
		t.Fatalf("browser submission did not select the warm profile: %v, %v", row, err)
	}
}

func TestResolverFallback(t *testing.T) {
	for _, outcome := range []string{"no_entitlement", "document_delivery_available"} {
		t.Run(outcome, func(t *testing.T) {
			b := resolverBridge(t)
			ctx := context.Background()
			id := automaticHandoff(t, b, "")
			runSync(t, b, hello())
			refuse := func() { runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": outcome})) }
			check := func(name, state string, left int) {
				t.Helper()
				row, err := b.jobs.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if row.Policy.Resolver != name || len(row.Policy.ResolverChoices) != left || row.State != state {
					t.Fatalf("want %s %s %d, got %s %+v", name, state, left, row.State, row.Policy)
				}
			}
			check("default", job.StateAwaitingHuman, 3)
			refuse()
			check("a", job.StateAwaitingHuman, 2)
			refuse()
			check("a", job.StateAwaitingHuman, 2)
			runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
			refuse()
			check("b", job.StateAwaitingHuman, 1)
			runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
			refuse()
			check("b", job.StateResolving, 1)
		})
	}
}

func TestResolverFallbackFences(t *testing.T) {
	for _, pin := range []string{"a", ""} {
		b := resolverBridge(t)
		id := automaticHandoff(t, b, pin)
		if pin == "" {
			b.cfg.AccessMode = config.ModeConservative
		}
		runSync(t, b, hello())
		runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
		row, err := b.jobs.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if row.State != job.StateResolving || pin != "" && row.Policy.Resolver != pin || pin == "" && row.Policy.Resolver != "default" {
			t.Fatalf("unexpected rotation: %+v", row.Policy)
		}
	}
}

func TestResolverFallbackPreservesPermissionAndFinalSignIn(t *testing.T) {
	b := resolverBridge(t)
	id := automaticHandoff(t, b, "")
	runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.HandoffPermissionYieldFeature))
	refuse := func() *protocol.BrowserMessage {
		t.Helper()
		msgs, _ := runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
		return firstOfType(msgs, protocol.MsgJobOffer)
	}
	offer := refuse()
	if offer == nil {
		t.Fatal("missing first fallback offer")
	}
	runSync(t, b, permissionYield(t, offer))
	if !b.permissionOffers[id].yielded {
		t.Fatal("browser did not park for permission")
	}
	if refuse() != nil || !b.permissionOffers[id].yielded {
		t.Fatal("late refusal replaced the permission-held tab")
	}
	wantResolver(t, b, id, "a")
	runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
	if refuse() == nil {
		t.Fatal("permission release did not allow the next fallback")
	}
	wantResolver(t, b, id, "b")
	runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}),
		inFrame(t, protocol.MsgAuthPending, id, map[string]any{}))
	action := openHandoffAction(t, b.jobs, id)
	refuse()
	if got := openHandoffAction(t, b.jobs, id); got.ID != action.ID || got.Revision != action.Revision {
		t.Fatal("late refusal replaced the last library's sign-in")
	}
	runSync(t, b, inFrame(t, protocol.MsgAuthReturned, id, map[string]any{"elapsed_ms": 750}))
	refuse()
	if state := jobState(t, b.jobs, id); state != job.StateResolving || retryReasons(t, b.jobs, id, resolverFallbackEventReason) != 2 {
		t.Fatalf("expected rediscovery after one visit per library, got %s", state)
	}
}

func TestResolverFallbackWaitsForCurrentSignIn(t *testing.T) {
	for _, tc := range []struct{ name, outcome string }{
		{"sign-in action", "no_entitlement"},
		{"sign-in action", "ui_changed"},
		{"pending without action", "document_delivery_available"},
		{"pending without action", "wrong_work"},
	} {
		t.Run(tc.name+"/"+tc.outcome, func(t *testing.T) {
			b := resolverBridge(t)
			id := automaticHandoff(t, b, "")
			runSync(t, b, hello())
			runSync(t, b, inFrame(t, protocol.MsgAuthReturned, id, map[string]any{"elapsed_ms": 500}))
			runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
			wantResolver(t, b, id, "a")
			runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
			if tc.name == "sign-in action" {
				if _, err := b.jobs.OpenHumanAction(t.Context(), id, "human_auth_required", "sign in", job.Access(true, "paywall")); err != nil {
					t.Fatal(err)
				}
			} else {
				runSync(t, b, inFrame(t, protocol.MsgAuthPending, id, map[string]any{}))
			}
			action := openHandoffAction(t, b.jobs, id)
			end := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": tc.outcome})
			runSync(t, b, end)
			wantResolver(t, b, id, "a")
			if got := openHandoffAction(t, b.jobs, id); got.ID != action.ID || got.Revision != action.Revision {
				t.Fatalf("late outcome replaced sign-in handoff: %+v", got)
			}
			if changed, err := b.jobs.AdvanceResolver(t.Context(), action, "a", "b", app.InstitutionalOpenURLHandoffDetail, tc.outcome); err != nil || changed {
				t.Fatalf("switch during sign-in: changed=%v err=%v", changed, err)
			}
			runSync(t, b, inFrame(t, protocol.MsgAuthReturned, id, map[string]any{"elapsed_ms": 750}))
			msgs, _ := runSync(t, b, end, end)
			if got := offeredURL(t, msgs); got != submittedOpenURL("https://b.example.edu/open") {
				t.Fatalf("after sign-in got %q", got)
			}
			wantResolver(t, b, id, "b")
		})
	}
}

func TestResolverFallbackAfterPublisherSignIn(t *testing.T) {
	for _, detail := range []string{"A sign-in challenge is waiting.", "Page changed."} {
		t.Run(detail, func(t *testing.T) {
			b := resolverBridge(t)
			id := automaticHandoff(t, b, "")
			if ok, err := b.jobs.RecordPublisherFirstOffer(t.Context(), id, "sage", job.RouteMemoryKey{}); err != nil || !ok {
				t.Fatalf("publisher-first = %v, %v", ok, err)
			}
			if _, err := b.jobs.OpenHumanAction(t.Context(), id, handoffActionKind, job.PublisherFirstHandoffDetail, job.Access(true, "paywall")); err != nil {
				t.Fatal(err)
			}
			runSync(t, b, hello())
			runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "human_auth_required"}))
			runSync(t, b, inFrame(t, protocol.MsgAuthReturned, id, map[string]any{"elapsed_ms": 900}))
			msgs, _ := runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "ui_changed", "detail": detail}))
			wantResolver(t, b, id, "default")
			if detail != "Page changed." {
				if countType(msgs, protocol.MsgJobOffer) != 0 || countEvents(t, b.jobs, id, "job.retry_requested") != 0 {
					t.Fatal("challenge started another route")
				}
				return
			}
			if got := offeredURL(t, msgs); got != submittedOpenURL(b.cfg.Browser.OpenURLBase) {
				t.Fatalf("publisher failure skipped its library: %q", got)
			}
			runSync(t, b, inFrame(t, protocol.MsgJobAccept, id, protocol.JobAcceptPayload{}))
			msgs, _ = runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
			if got := offeredURL(t, msgs); got != submittedOpenURL("https://a.example.edu/open") {
				t.Fatalf("a completed publisher sign-in blocked the next library: %q", got)
			}
		})
	}
}

func TestResolverLateConnectionCannotSpendProtectedRoute(t *testing.T) {
	for _, tc := range []string{"rediscovery", "publisher retry", "download started", "sign-in returned"} {
		t.Run(tc, func(t *testing.T) {
			b := resolverBridge(t)
			id := automaticHandoff(t, b, "")
			ctx := t.Context()
			var err error
			switch tc {
			case "rediscovery":
				err = b.jobs.RecordNoEntitlementRequeue(ctx, id, "no_entitlement")
			case "publisher retry":
				_, err = b.jobs.OpenHumanAction(ctx, id, handoffActionKind, job.PublisherHandoffDetail, job.Access(true, "landing_page"))
			case "download started":
				err = b.jobs.RecordEvent(ctx, id, "browser.download_started", map[string]any{"download_id": 42})
			case "sign-in returned":
				err = b.jobs.RecordEvent(ctx, id, "browser.auth_returned", map[string]any{"elapsed_ms": 500})
			}
			if err != nil {
				t.Fatal(err)
			}
			profile := "p-17"
			b.cfg.Browser.ProfileResolvers = map[string]string{profile: "b"}
			b.HostHello(sessA, protocol.HostRelayedFeatures, "", &profile)
			runSyncAs(t, b, sessA, hello())
			msgs, _ := runSyncAs(t, b, sessA)
			wantResolver(t, b, id, "default")
			if countType(msgs, protocol.MsgJobOffer) != 0 || retryReasons(t, b.jobs, id, resolverFallbackEventReason) != 0 {
				t.Fatal("late connection replaced a protected route")
			}
		})
	}
}

func TestResolverRefusalCannotReplaceDeliveryOrExplicitPublisher(t *testing.T) {
	for _, tc := range []string{"delivery", "publisher retry"} {
		t.Run(tc, func(t *testing.T) {
			b := resolverBridge(t)
			id := automaticHandoff(t, b, "")
			if tc == "publisher retry" {
				if _, err := b.jobs.OpenHumanAction(t.Context(), id, handoffActionKind, job.PublisherHandoffDetail, job.Access(true, "landing_page")); err != nil {
					t.Fatal(err)
				}
			}
			runSync(t, b, hello())
			if tc == "delivery" {
				b.pendingDownloads[browserDownloadKey{JobID: id}] = pendingBrowserDownload{ReceivedAt: b.now()}
			}
			if err := b.outcome(t.Context(), id, "refusal", &protocol.ProviderOutcomePayload{Outcome: "no_entitlement"}); err != nil {
				t.Fatal(err)
			}
			row, err := b.jobs.Get(t.Context(), id)
			if err != nil || row.Policy.Resolver != "default" || retryReasons(t, b.jobs, id, resolverFallbackEventReason) != 0 {
				t.Fatalf("unexpected switch: row=%+v err=%v", row, err)
			}
			if tc == "delivery" && (row.State != job.StateAwaitingHuman || countEvents(t, b.jobs, id, "browser.no_entitlement_requeue") != 0) {
				t.Fatal("refusal spent the route while delivery was pending")
			}
		})
	}
}

func TestResolverFallbackConcurrent(t *testing.T) {
	b := resolverBridge(t)
	id := automaticHandoff(t, b, "")
	ctx := context.Background()
	action, err := b.openHandoffForJob(ctx, id)
	if err != nil || action == nil {
		t.Fatal(err)
	}
	results := make(chan bool, 2)
	for _, next := range []string{"a", "b"} {
		go func() {
			ok, err := b.jobs.AdvanceResolver(ctx, *action, "default", next, app.InstitutionalOpenURLHandoffDetail, "no_entitlement")
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	if first, second := <-results, <-results; first == second {
		t.Fatal("concurrent refusals must commit exactly one new attempt")
	}
	row, err := b.jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	current, err := b.openHandoffForJob(ctx, id)
	if err != nil || current == nil {
		t.Fatal(err)
	}
	if ok, err := b.jobs.AdvanceResolver(ctx, *current, row.Policy.Resolver, "default", app.InstitutionalOpenURLHandoffDetail, "no_entitlement"); err != nil || ok {
		t.Fatalf("revisited consumed profile: %t %v", ok, err)
	}
}

func TestResolverLateConnection(t *testing.T) {
	for _, owned := range []bool{false, true} {
		b := resolverBridge(t)
		id := automaticHandoff(t, b, "")
		if owned {
			if err := b.jobs.RecordEvent(context.Background(), id, "browser.job_accept", map[string]any{}); err != nil {
				t.Fatal(err)
			}
		}
		b.cfg.Browser.ProfileResolvers = map[string]string{"p-17": "b"}
		profile := "p-17"
		b.HostHello(sessA, protocol.HostRelayedFeatures, "", &profile)
		runSyncAs(t, b, sessA, hello())
		runSyncAs(t, b, sessA)
		row, err := b.jobs.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		want := "b"
		if owned {
			want = "default"
		}
		if row.Policy.Resolver != want {
			t.Fatalf("owned=%t: got %s want %s", owned, row.Policy.Resolver, want)
		}
	}
}

func TestResolverReturnNeedsFreshProbeForPreference(t *testing.T) {
	b := resolverBridge(t)
	ctx := context.Background()
	runSync(t, b, hello())
	observe := func(id string, verdict job.ProfileEvidenceVerdict, at time.Time) {
		t.Helper()
		ok, _, err := b.recordProfileEvidence(ctx, id, "b", "", verdict, job.ProfileEvidenceProbe, at.Format(time.RFC3339Nano))
		if err != nil || !ok {
			t.Fatalf("record %s: accepted=%v err=%v", id, ok, err)
		}
	}
	check := func(want string, evidence job.ProfileEvidenceVerdict) {
		t.Helper()
		r, err := b.ResolverReadiness(ctx, "b")
		if err != nil || r.Evidence != evidence || r.Shared != "" {
			t.Fatalf("readiness=%+v err=%v, want %s without sharing", r, err, evidence)
		}
		if got := b.svc.PreferredResolver(ctx, handoffWork(), []string{"a", "b"}); got != want {
			t.Fatalf("preferred %s, want %s", got, want)
		}
	}
	before := time.Now().Add(-time.Minute)
	observe("return", job.ProfileEvidenceAuthReturned, before)
	check("a", job.ProfileEvidenceAuthReturned)
	observe("delayed", job.ProfileEvidenceWarmVerified, before)
	check("a", job.ProfileEvidenceAuthReturned)
	observe("fresh", job.ProfileEvidenceWarmVerified, time.Now())
	check("b", job.ProfileEvidenceWarmVerified)
	observe("logout", job.ProfileEvidenceSignedOut, time.Now())
	check("a", job.ProfileEvidenceSignedOut)
}

func TestResolverTimingReturnDoesNotLetDelayedProbeThrottleConfirmation(t *testing.T) {
	b := resolverBridge(t)
	ctx := context.Background()
	runSync(t, b, hello())
	send := func(kind string, observed time.Time, want job.ProfileEvidenceVerdict) {
		t.Helper()
		runSync(t, b, inFrame(t, protocol.MsgSessionEvidence, "", map[string]any{
			"evidence": kind, "origin_hint": "https://b.example.edu", "at": observed.UTC().Format(time.RFC3339Nano),
		}))
		r, err := b.ResolverReadiness(ctx, "b")
		if err != nil || r.Evidence != want || r.Shared != "" {
			t.Fatalf("readiness=%+v err=%v, want %s without sharing", r, err, want)
		}
	}
	before := time.Now().Add(-time.Second)
	send("auth_returned", time.Now(), job.ProfileEvidenceAuthReturned)
	send("warm_verified", before, job.ProfileEvidenceAuthReturned)
	send("warm_verified", time.Now(), job.ProfileEvidenceWarmVerified)
}

func TestResolverFallbackPrefersUntestedOverSignedOut(t *testing.T) {
	b := resolverBridge(t)
	id := automaticHandoff(t, b, "")
	runSync(t, b, hello())
	runSync(t, b, inFrame(t, protocol.MsgSessionEvidence, "", map[string]any{
		"evidence": "signed_out", "origin_hint": "https://a.example.edu", "at": time.Now().UTC().Format(time.RFC3339Nano),
	}))
	runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "no_entitlement"}))
	row, err := b.jobs.Get(context.Background(), id)
	if err != nil || row.Policy.Resolver != "b" {
		t.Fatalf("fallback ignored sign-out: row=%+v err=%v", row, err)
	}
}

func TestResolverWarmEvidenceExpires(t *testing.T) {
	b := resolverBridge(t)
	now := time.Now().UTC()
	b.now = func() time.Time { return now }
	runSync(t, b, hello())
	runSync(t, b, inFrame(t, protocol.MsgSessionEvidence, "", map[string]any{"evidence": "warm_verified", "origin_hint": "https://b.example.edu", "at": now.Format(time.RFC3339)}))
	choose := func() string {
		return b.svc.PreferredResolver(context.Background(), handoffWork(), b.cfg.ResolverNames())
	}
	if got := choose(); got != "b" {
		t.Fatalf("warm profile lost: %s", got)
	}
	now = now.Add(job.ProfileEvidenceTTL + time.Minute)
	b.arbitration.holderSession().LastSyncAt = now
	if got := choose(); got != "default" {
		t.Fatalf("expired evidence won: %s", got)
	}
}
