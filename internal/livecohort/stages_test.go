// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/drive"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/store/storetest"
	paperwork "papio/internal/work"
)

var stageStart = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

func eventAt(ms int, kind string, detail map[string]any) map[string]any {
	event := cohortEvent(kind, detail)
	event["at"] = store.FormatTime(stageStart.Add(time.Duration(ms) * time.Millisecond))
	return event
}

func moveAt(ms int, from, to, reason string) map[string]any {
	return eventAt(ms, "job.transition", map[string]any{"from": from, "to": to, "reason": reason})
}

func outcomeAt(ms int, outcome string) map[string]any {
	return eventAt(ms, "browser.provider_outcome", map[string]any{"outcome": outcome})
}

// parkedHistory is 10 ms queued and 90 ms of discovery, then awaiting_human
// from 100 ms.
func parkedHistory(events ...map[string]any) []map[string]any {
	return append([]map[string]any{
		eventAt(0, "job.created", nil),
		moveAt(10, job.StateQueued, job.StateResolving, ""),
		moveAt(100, job.StateResolving, job.StateAwaitingHuman, ""),
	}, events...)
}

func checkMeasurement(t *testing.T, got *Measurement, want Measurement) {
	t.Helper()
	if got == nil {
		t.Fatal("no measurement")
	}
	if !maps.Equal(got.StageMS, want.StageMS) || !maps.Equal(got.Actions, want.Actions) || got.Partial != want.Partial {
		t.Fatalf("got %+v, want %+v", *got, want)
	}
	for stage := range got.StageMS {
		if !knownStage(stage) {
			t.Fatalf("open stage key %q", stage)
		}
	}
	for action := range got.Actions {
		if !knownAction(action) {
			t.Fatalf("open action key %q", action)
		}
	}
}

func TestMeasurementStages(t *testing.T) {
	driving := map[string]any{"disposition": "driving"}
	queued := map[string]any{"disposition": "queued"}
	for _, tc := range []struct {
		name, state string
		events      []map[string]any
		want        Measurement
	}{
		{
			name: "A1 sign-in then two refusals", state: job.StateUnavailable,
			events: parkedHistory(
				eventAt(110, "browser.handoff_offered", nil),
				eventAt(120, "browser.job_accept", queued),
				eventAt(150, "browser.job_accept", driving),
				eventAt(200, "browser.auth_pending", nil),
				eventAt(250, "browser.auth_pending", nil),
				eventAt(260, "browser.job_accept", driving), // A reconnect during the sign-in.
				eventAt(900, "browser.auth_returned", nil),
				eventAt(950, "browser.auth_returned", nil),
				outcomeAt(1000, "ui_changed"),
				eventAt(1000, "job.retry_requested", map[string]any{"reason": "publisher_first_fallback"}),
				eventAt(1100, "browser.job_accept", nil),
				outcomeAt(1300, "no_entitlement"),
				moveAt(1310, job.StateAwaitingHuman, job.StateUnavailable, "no_entitlement"),
			),
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 10 + 30, stageDiscovery: 90, stageWaiting: 20 + 100 + 10,
				stageDriving: 50 + 100 + 200, stageSignIn: 700,
			}},
		},
		{
			name: "A2 download then import", state: job.StateImported,
			events: parkedHistory(
				eventAt(100, "browser.job_accept", driving),
				eventAt(400, "browser.download_started", nil),
				eventAt(500, "browser.download_complete", map[string]any{"download_id": 1}),
				moveAt(520, job.StateAwaitingHuman, job.StateValidating, "adopt_browser_download"),
				eventAt(525, "browser.auth_pending", nil), // Validation has already begun.
				moveAt(560, job.StateValidating, job.StateReady, ""),
				eventAt(560, job.ArtifactProducerEvent, map[string]any{"producer": "agent", "basis": "download_digest"}),
				moveAt(9000, job.StateReady, job.StateImported, ""),
				eventAt(9999, "handoff.opened", map[string]any{"principal": "cli"}),
			),
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 10, stageDiscovery: 90, stageWaiting: 0 + 20, stageDriving: 400, stageValidation: 40,
			}},
		},
		{
			name: "A3 repeated drives still open", state: job.StateAwaitingHuman,
			events: parkedHistory(
				eventAt(200, "browser.provider_drive_epoch_started", nil),
				outcomeAt(700, "ui_changed"),
				moveAt(710, job.StateAwaitingHuman, job.StateResolving, "rediscovery"),
				moveAt(750, job.StateResolving, job.StateAwaitingHuman, ""),
				eventAt(800, "browser.institutional_effect_authorized", nil),
				eventAt(900, "browser.page_capture", nil),
			),
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 10, stageDiscovery: 90 + 40, stageWaiting: 100 + 10 + 50, stageDriving: 500 + 100,
			}, Partial: true},
		},
		{
			name: "B1 unresolved review", state: job.StateNeedsReview,
			events: parkedHistory(
				eventAt(100, "browser.job_accept", nil),
				moveAt(300, job.StateAwaitingHuman, job.StateValidating, "adopt_browser_download"),
				moveAt(350, job.StateValidating, job.StateNeedsReview, ""),
			),
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 10, stageDiscovery: 90, stageWaiting: 0, stageDriving: 200, stageValidation: 50, stageReview: 0,
			}, Partial: true},
		},
		{
			name: "drive starts at the last event", state: job.StateAwaitingHuman,
			events: parkedHistory(eventAt(150, "browser.provider_drive_epoch_started", nil)),
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 10, stageDiscovery: 90, stageWaiting: 50, stageDriving: 0,
			}, Partial: true},
		},
		{
			name: "B3 open credential prompt", state: job.StateAwaitingHuman,
			events: parkedHistory(
				eventAt(150, "browser.job_accept", driving),
				outcomeAt(250, "human_auth_required"),
				eventAt(650, "drive.sign_in_stalled", nil),
			),
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 10, stageDiscovery: 90, stageWaiting: 50, stageDriving: 100, stageSignIn: 400,
			}, Partial: true},
		},
		{
			name: "daemon fetch with backoff and explicit retry", state: job.StateReady,
			events: []map[string]any{
				eventAt(0, "job.created", nil),
				moveAt(5, job.StateQueued, job.StateResolving, ""),
				moveAt(15, job.StateResolving, job.StateFetching, ""),
				moveAt(35, job.StateFetching, job.StateRetryWait, ""),
				moveAt(135, job.StateRetryWait, job.StateFetching, ""),
				moveAt(155, job.StateFetching, job.StateFailed, ""),
				eventAt(5155, "job.retry_requested", map[string]any{
					"from": job.StateFailed, "to": job.StateResolving, "reason": "explicit_retry", "retry_budget_reset": true,
				}),
				moveAt(5165, job.StateResolving, job.StateFetching, ""),
				moveAt(5185, job.StateFetching, job.StateValidating, ""),
				moveAt(5190, job.StateValidating, job.StateRetryWait, job.ReasonPublicationUnsettled),
				moveAt(5195, job.StateValidating, job.StateReady, ""), // Recovery keeps the journal's origin.
			},
			// The 5000 ms after the failure belong to no stage.
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 5, stageDiscovery: 10 + 10, stageFetch: 20 + 20 + 20, stageBackoff: 100 + 5, stageValidation: 5,
			}, Actions: map[string]int{actionExplicitRetry: 1}},
		},
		{
			name: "permission yield, direct route and lost surface", state: job.StateCancelled,
			events: parkedHistory(
				eventAt(100, "browser.job_accept", driving),
				eventAt(110, "browser.job_accept", map[string]any{"disposition": "queued", "yield_offer_id": "private-offer"}),
				eventAt(150, "browser.direct_route", map[string]any{"phase": "offered"}),
				eventAt(160, "browser.direct_route", map[string]any{"phase": "result", "cleanup_only": true}),
				eventAt(170, "browser.direct_route", map[string]any{"phase": "result"}),
				eventAt(200, "browser.auth_pending", nil),
				eventAt(230, job.AuthenticationClaimReleasedEvent, map[string]any{"reason": job.ClaimReleaseReservationDeadline, "effect_in_flight": false}),
				eventAt(250, job.AuthenticationClaimReleasedEvent, map[string]any{"reason": job.ClaimReleaseSurfaceLost, "effect_in_flight": false}),
				moveAt(300, job.StateAwaitingHuman, job.StateCancelled, ""),
			),
			want: Measurement{StageMS: map[string]int64{
				stageQueue: 10, stageDiscovery: 90, stageWaiting: 0 + 40 + 30 + 50, stageDriving: 10 + 20, stageSignIn: 50,
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := detail(tc.state, "")
			d.Events = tc.events
			var row Result
			row.observeBrowser(&d)
			row.observeBrowser(&d) // Another poll must not add time or actions.
			checkMeasurement(t, row.Measurement, tc.want)
		})
	}
}

func TestMeasurementUnknownHistory(t *testing.T) {
	untimed := moveAt(0, job.StateResolving, job.StateFetching, "")
	delete(untimed, "at")
	garbled := moveAt(0, job.StateResolving, job.StateFetching, "")
	garbled["at"] = "yesterday"
	created := eventAt(0, "job.created", nil)
	resolving := moveAt(10, job.StateQueued, job.StateResolving, "")
	failed := moveAt(90, job.StateFetching, job.StateFailed, "")
	for _, tc := range []struct {
		name   string
		events []map[string]any
		want   map[string]int64
	}{
		{"empty", nil, nil},
		{"only unrelated events", []map[string]any{eventAt(5, "notify.sent", nil)}, nil},
		{"no creation", []map[string]any{resolving, moveAt(40, job.StateResolving, job.StateFailed, "")},
			map[string]int64{stageDiscovery: 30}},
		{"missing time", []map[string]any{created, resolving, untimed, failed}, map[string]int64{stageQueue: 10}},
		{"unreadable time", []map[string]any{created, resolving, garbled, failed}, map[string]int64{stageQueue: 10}},
		{"clock stepped back", []map[string]any{created, resolving, moveAt(5, job.StateResolving, job.StateFetching, ""), failed},
			map[string]int64{stageQueue: 10, stageFetch: 80}},
		{"missing transition", []map[string]any{created, resolving, failed}, map[string]int64{stageQueue: 10}},
		{"unfamiliar state", []map[string]any{created, resolving, moveAt(40, job.StateResolving, "private-state", ""),
			moveAt(90, "private-state", job.StateFailed, "")}, map[string]int64{stageQueue: 10, stageDiscovery: 30}},
		{"row moved after the events were read", []map[string]any{created, resolving,
			moveAt(40, job.StateResolving, job.StateUnavailable, "")}, map[string]int64{stageQueue: 10, stageDiscovery: 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := detail(job.StateFailed, "")
			d.Events = tc.events
			checkMeasurement(t, measureJob(&d), Measurement{StageMS: tc.want, Partial: true})
		})
	}
	// A work that nobody could read has no measurement at all.
	data, err := json.Marshal(Result{Outcome: TimedOut})
	if err != nil || strings.Contains(string(data), `"measurement"`) {
		t.Fatalf("an unread history was reported: %s, %v", data, err)
	}
}

func TestMeasurementActionsNeedAnExplicitCommand(t *testing.T) {
	e := func(kind string, detail map[string]any) map[string]any { return eventAt(100, kind, detail) }
	for name, events := range map[string][]map[string]any{
		"walls and returns": {
			outcomeAt(100, "human_auth_required"), outcomeAt(100, "terms_acceptance_required"),
			e("browser.auth_pending", nil), e("browser.auth_returned", nil),
			e("browser.error", map[string]any{"code": "challenge_blocked"}), e("browser.challenge_cleared", nil),
		},
		"openers that are not the command line": {
			e("handoff.opened", map[string]any{"principal": job.PacerPrincipal}),
			e("handoff.opened", map[string]any{"principal": "mcp"}), e("handoff.opened", nil),
			e("drive.paced_open", nil),
		},
		"resolution without a verdict": {
			e("human_action.resolve", nil), e("human_action.resolve", map[string]any{"verdict": "private-verdict"}),
		},
		"shared retry reasons": {
			e("job.retry_requested", map[string]any{"reason": "operator_redrive"}),
			e("job.retry_requested", map[string]any{"reason": "explicit_retry"}),
			e("job.retry_requested", map[string]any{"reason": "adapter_upgraded"}),
		},
		"files without a supplier": {
			e(job.ArtifactProducerEvent, map[string]any{"producer": "unknown", "basis": "adapter_stopped"}),
			e(job.ArtifactProducerEvent, map[string]any{"producer": "viewer_capture", "basis": "viewer_capture"}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			// A resolved action also records what the daemon settled alone.
			d := detail(job.StateAwaitingHuman, "", job.HumanAction{Kind: "verify_identity", Status: "resolved"})
			d.Events = parkedHistory(events...)
			if got := measureJob(&d).Actions; len(got) != 0 {
				t.Fatalf("inferred a command: %v", got)
			}
		})
	}

	d := detail(job.StateReady, "")
	d.Events = parkedHistory(
		eventAt(110, "handoff.opened", map[string]any{"principal": "cli", "consumer": "private-consumer"}),
		eventAt(120, "browser.publisher_retry_requested", nil),
		eventAt(120, "job.retry_requested", map[string]any{"reason": "explicit_publisher_retry"}),
		moveAt(200, job.StateAwaitingHuman, job.StateNeedsReview, "private-reason"),
		eventAt(500, "human_action.resolve", map[string]any{"action_id": 1, "verdict": "accept"}),
		moveAt(500, job.StateNeedsReview, job.StateFetching, "review_accepted"),
		moveAt(510, job.StateFetching, job.StateAwaitingHuman, ""),
		eventAt(520, "human_action.resolve", map[string]any{"action_id": 2, "verdict": "dismiss"}),
		moveAt(600, job.StateAwaitingHuman, job.StateValidating, "adopt_supplied_pdf"),
		moveAt(650, job.StateValidating, job.StateReady, ""),
		eventAt(650, job.ArtifactProducerEvent, map[string]any{"producer": "manual", "basis": "operator_supplied"}),
	)
	m := measureJob(&d)
	checkMeasurement(t, m, Measurement{
		StageMS: map[string]int64{stageQueue: 10, stageDiscovery: 90, stageWaiting: 100 + 90, stageReview: 300, stageFetch: 10, stageValidation: 50},
		Actions: map[string]int{actionHandoffOpen: 1, actionPublisherRetry: 1, actionReviewAccept: 1, actionDismiss: 1, actionManualSupply: 1},
	})
	data, err := json.Marshal(m)
	if err != nil || strings.Contains(string(data), "private") {
		t.Fatalf("event text reached the report: %s, %v", data, err)
	}

	d.Events = parkedHistory(
		moveAt(200, job.StateAwaitingHuman, job.StateValidating, "adopt_browser_download"),
		moveAt(250, job.StateValidating, job.StateReady, ""),
		eventAt(250, job.ArtifactProducerEvent, map[string]any{"producer": "manual", "basis": "pdf_grab"}),
	)
	if got := measureJob(&d).Actions; got[actionManualSupply] != 1 || len(got) != 1 {
		t.Fatalf("lost a grabbed file: %v", got)
	}
}

func TestMeasurementJoinsCorrectedJob(t *testing.T) {
	paper := work("original", bench.AutonomousReady)
	paper.Request.DOI = "10.1000/original"
	run := func(originalEvents ...map[string]any) *Measurement {
		d := correctionDaemon(job.StateReady)
		original, child := d.states["job_original"][0], d.states["job_child"][0]
		link := original.Events[0]
		link["at"] = eventAt(500, "", nil)["at"]
		original.Events = slices.Concat(originalEvents, []map[string]any{
			link, moveAt(500, job.StateAwaitingHuman, job.StateUnavailable, "metadata_conflict"),
		})
		creation := child.Events[0]
		creation["at"] = eventAt(500, "", nil)["at"]
		child.Events = []map[string]any{creation, moveAt(530, job.StateQueued, job.StateResolving, "")}
		polling := child
		row := *child.Job
		row.State = job.StateResolving
		polling.Job = &row
		child.Events = slices.Concat(child.Events, []map[string]any{moveAt(600, job.StateResolving, job.StateReady, "")})
		d.states["job_original"] = []api.JobDetailV3{original}
		d.states["job_child"] = []api.JobDetailV3{polling, polling, child}
		r := runWith(t, d, cohortOf(paper), nil)
		if r.Results[0].CorrectedJobID != "job_child" {
			t.Fatalf("correction was not followed: %+v", r.Results[0])
		}
		return r.Results[0].Measurement
	}
	// 500 ms on the original, then 100 ms on the replacement.
	checkMeasurement(t, run(parkedHistory(
		eventAt(200, "handoff.opened", map[string]any{"principal": "cli"}),
		eventAt(300, "browser.job_accept", nil),
		outcomeAt(450, "wrong_work"),
	)...), Measurement{
		StageMS: map[string]int64{stageQueue: 10 + 30, stageDiscovery: 90 + 70, stageWaiting: 200 + 50, stageDriving: 150},
		Actions: map[string]int{actionHandoffOpen: 1},
	})
	// A gap in the original keeps the joined total a lower bound.
	checkMeasurement(t, run(), Measurement{
		StageMS: map[string]int64{stageQueue: 30, stageDiscovery: 70}, Partial: true,
	})
}

// One retry command writes several events. Each command must count once, on
// the first DOI retry and on the later retry that an adapter upgrade permits.
func TestMeasurementCountsEachPublisherRetryOnce(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	system, err := bootstrap.New(ctx, cfg)
	check(err)
	t.Cleanup(func() { _ = system.Close() })
	router := api.Router(system)
	call := func(method string, params map[string]any) {
		t.Helper()
		raw, err := json.Marshal(params)
		check(err)
		if _, rpcErr := router.Handle(ctx, ipc.Request{Method: method, Params: raw}); rpcErr != nil {
			t.Fatalf("%s: %+v", method, rpcErr)
		}
	}
	// The browser already has a newer adapter than the one that refuses below.
	call("browser.sync", map[string]any{
		"session_id": "aaaabbbbccccddddeeeeffff00001111",
		"messages": []any{map[string]any{
			"protocol": protocol.BrowserProtocolVersion, "type": "hello", "msg_id": "retry-hello", "seq": 0,
			"payload": map[string]any{
				"extension_version": "0.21.0", "adapter_versions": map[string]string{"proquest": "1.0.1"},
				"features": []string{protocol.InstitutionalMaterializationFeature, protocol.EffectPermitFeature},
			},
		}},
	})

	js := system.Jobs
	id, err := js.CreateRequest(ctx, "wr-retry", paperwork.Work{DOI: "10.1000/retry"}, "", "",
		job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any"}, nil, job.PrincipalCLI)
	check(err)
	check(js.Transition(ctx, id, job.StateQueued, job.StateResolving, nil))
	check(js.RecordEvent(ctx, id, "browser.provider_outcome", map[string]any{
		"outcome": "wrong_work", "adapter_id": "proquest", "adapter_version": "1.0.0",
	}))
	check(js.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, "manual_download", "different work", nil,
		job.Access(true, "landing_page"), job.WithHumanActionDiagnosis(job.DiagnosisReasonWrongWork)))
	openAction := func() job.HumanAction {
		t.Helper()
		actions, err := js.ListOpenHumanActionsForJobs(ctx, []string{id})
		check(err)
		if len(actions) != 1 {
			t.Fatalf("open actions = %+v, want one", actions)
		}
		return actions[0]
	}
	retry := func() {
		t.Helper()
		action := openAction()
		call("actions.retry_publisher", map[string]any{"action_id": action.ID, "expected_revision": action.Revision})
	}
	checkActions := func(want map[string]int) {
		t.Helper()
		events, err := js.Events(ctx, id)
		check(err)
		d := detailFor(id, job.StateAwaitingHuman, "")
		d.Events = events
		if got := measureJob(&d).Actions; !maps.Equal(got, want) {
			t.Fatalf("actions = %v, want %v", got, want)
		}
	}

	retry()
	checkActions(map[string]int{actionPublisherRetry: 1})

	// The DOI attempt fails too.
	_, err = js.S.DB().ExecContext(ctx, `UPDATE human_actions SET status='resolved' WHERE id=?`, openAction().ID)
	check(err)
	_, err = js.OpenHumanAction(ctx, id, "manual_download", job.PublisherHandoffDetail+"\nstill wrong",
		job.Access(true, "landing_page"), job.WithHumanActionDiagnosis(job.DiagnosisReasonWrongWork))
	check(err)
	retry()
	if job.IsPublisherHandoff(openAction()) {
		t.Fatal("the second retry did not take the adapter-upgrade path")
	}
	checkActions(map[string]int{actionPublisherRetry: 2})

	// A separate open is a command of its own.
	drive.RecordHandoffOpened(ctx, js, []string{id}, job.PrincipalCLI)
	checkActions(map[string]int{actionPublisherRetry: 2, actionHandoffOpen: 1})
}

// The daemon's own writer must produce the keys that the stages read.
func TestMeasurementReadsStoredEvents(t *testing.T) {
	var d api.JobDetailV3
	seedStore(t, func(ctx context.Context, js *job.Store) {
		id := createInspectorJob(t, ctx, js, "wr-stages", job.Attribution{}, false)
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		unavailable := job.WithTerminalReason(job.TerminalReasonInsufficientIdentityEvidence)
		check(js.Transition(ctx, id, job.StateQueued, job.StateResolving, nil))
		check(js.Transition(ctx, id, job.StateResolving, job.StateUnavailable, nil, unavailable))
		check(js.Retry(ctx, id))
		check(js.Transition(ctx, id, job.StateResolving, job.StateUnavailable, nil, unavailable))
		events, err := js.Events(ctx, id)
		check(err)
		d = detailFor(id, job.StateUnavailable, "")
		d.Events = events
	})
	m := measureJob(&d)
	_, queued := m.StageMS[stageQueue]
	_, resolved := m.StageMS[stageDiscovery]
	if m.Partial || !queued || !resolved || len(m.StageMS) != 2 || m.Actions[actionExplicitRetry] != 1 {
		t.Fatalf("stored history was not understood: %+v", m)
	}
}
