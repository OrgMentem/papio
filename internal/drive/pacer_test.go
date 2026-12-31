// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package drive

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

// fakeBrowser stands in for the holder bridge. An empty request is the
// pacer's holder probe; a non-empty one is an open.
type fakeBrowser struct {
	live   bool
	opened [][]string
	// openAnswer, when set, replaces the answer to an open (never to the
	// holder probe), so a holder can look live to the probe and gone to the
	// open that follows it.
	openAnswer func() (int, bool, error)
}

func (f *fakeBrowser) FocusHandoffs(_ context.Context, jobIDs []string) (int, bool, error) {
	if len(jobIDs) > 0 {
		f.opened = append(f.opened, append([]string(nil), jobIDs...))
		if f.openAnswer != nil {
			return f.openAnswer()
		}
	}
	if !f.live {
		return 0, false, nil
	}
	return len(jobIDs), true, nil
}

func (f *fakeBrowser) openedJobs() []string {
	var out []string
	for _, batch := range f.opened {
		out = append(out, batch...)
	}
	return out
}

type fakeSink struct{ intents []notify.Intent }

func (f *fakeSink) Route(_ context.Context, intent notify.Intent) error {
	f.intents = append(f.intents, intent)
	return nil
}

type harness struct {
	t       *testing.T
	jobs    *job.Store
	browser *fakeBrowser
	sink    *fakeSink
	clock   time.Time
	pacer   *Pacer
}

func newHarness(t *testing.T, enabled bool) *harness {
	t.Helper()
	s, err := store.Open(context.Background(), storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	h := &harness{t: t, jobs: &job.Store{S: s}, browser: &fakeBrowser{live: true}, sink: &fakeSink{}, clock: time.Now()}
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	cfg.Drive.Enabled = enabled
	h.pacer = &Pacer{Jobs: h.jobs, Config: cfg, Browser: h.browser, Notifier: h.sink, Now: func() time.Time { return h.clock }}
	return h
}

// park creates one job parked awaiting_human on an open action of kind.
func (h *harness) park(requestID, doi, kind string) string {
	h.t.Helper()
	return h.parkVia(requestID, doi, kind, "")
}

// parkVia parks a job whose policy routes it through a resolver profile.
func (h *harness) parkVia(requestID, doi, kind, resolver string) string {
	h.t.Helper()
	ctx := context.Background()
	id, err := h.jobs.CreateRequest(ctx, requestID, work.Work{DOI: doi}, "", "",
		job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any", FetchMaxBytes: 1 << 20, Resolver: resolver}, nil, job.PrincipalCLI)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		h.t.Fatal(err)
	}
	if err := h.jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman,
		kind, "institutional OpenURL handoff", nil, job.Access(true, "paywall")); err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *harness) run() {
	h.t.Helper()
	if err := h.pacer.RunDue(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) status() Status {
	h.t.Helper()
	status, err := h.pacer.Status(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return status
}

// settle stands in for the browser answering a drive.
func (h *harness) settle(jobID string) {
	h.t.Helper()
	if err := h.jobs.RecordEvent(context.Background(), jobID, "browser.provider_outcome", map[string]any{"outcome": "no_entitlement"}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) eventKinds(jobID string) []string {
	h.t.Helper()
	events, err := h.jobs.Events(context.Background(), jobID)
	if err != nil {
		h.t.Fatal(err)
	}
	var kinds []string
	for _, event := range events {
		kinds = append(kinds, event["kind"].(string))
	}
	return kinds
}

func TestPacerWatchdogRestartsAndRotates(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	first := h.park("wr_one", "10.1000/one", handoffKind)
	second := h.park("wr_two", "10.1000/two", handoffKind)
	third := h.park("wr_three", "10.1000/three", handoffKind)
	h.run()
	cfg := h.pacer.Config
	h.pacer = &Pacer{Jobs: h.jobs, Config: cfg, Browser: h.browser, Now: func() time.Time { return h.clock }}
	h.clock = h.clock.Add(cfg.Drive.EffectiveSettle() - time.Nanosecond)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first}) {
		t.Fatalf("restart lost the wait: %v", got)
	}
	h.clock = h.clock.Add(time.Nanosecond)
	h.run()
	h.settle(first) // A late answer cannot release the second paper.
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("late answer changed ownership: %v", got)
	}
	if err := h.jobs.Cancel(ctx, second, job.TerminalReasonCancelledByUser); err != nil {
		t.Fatal(err)
	}
	h.clock = h.clock.Add(cfg.Drive.EffectiveJobBackoff() + time.Hour)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second, third}) {
		t.Fatalf("oldest job monopolized the drive: %v", got)
	}
	opens, err := h.jobs.EventsOfKind(ctx, PacedOpenEvent, 3)
	if err != nil || len(opens) != 3 || opens[0].Detail["wake_reason"] != "job_departed" ||
		opens[1].Detail["wake_reason"] != "settle_elapsed" || opens[1].Detail["previous_open_seq"] != float64(opens[2].Seq) {
		t.Fatalf("wake history = %+v, %v", opens, err)
	}
}

func TestPacerRotationOnOneClockTick(t *testing.T) {
	h := newHarness(t, true)
	first := h.park("wr_first", "10.1000/first", handoffKind)
	second := h.park("wr_second", "10.1000/second", handoffKind)
	h.run()
	if _, err := h.jobs.S.DB().Exec(`UPDATE human_actions SET created_at =
		(SELECT at FROM events WHERE kind = ?)`, PacedOpenEvent); err != nil {
		t.Fatal(err)
	}
	h.clock = h.clock.Add(h.pacer.Config.Drive.EffectiveJobBackoff())
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("repeated the first turn on a timestamp tie: %v", got)
	}
}

func TestPacerWaitDoesNotDependOnOldPolicy(t *testing.T) {
	h := newHarness(t, true)
	first := h.park("wr_first", "10.1000/first", handoffKind)
	second := h.park("wr_second", "10.1000/second", handoffKind)
	h.run()
	if _, err := h.jobs.S.DB().Exec(`UPDATE jobs SET policy_json = '{' WHERE id = ?`, first); err != nil {
		t.Fatal(err)
	}
	if got := h.status().InFlight; got == nil || got.JobID != first {
		t.Fatalf("lost a live wait: %+v", got)
	}
	h.clock = h.clock.Add(h.pacer.Config.Drive.EffectiveSettle())
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("unreadable policy wedged the drive: %v", got)
	}
}

func TestPacerManualRedriveTracksOnlyItsOwnHandoff(t *testing.T) {
	h := newHarness(t, true)
	ctx := t.Context()
	first := h.park("wr_manual", "10.1000/manual", manualDownloadKind)
	second := h.park("wr_peer", "10.1000/peer", handoffKind)
	h.run()
	if got := h.status().InFlight; got == nil || got.JobID != first {
		t.Fatalf("lost the redriven handoff: %+v", got)
	}
	actions, err := h.jobs.ListOpenHumanActionsForJobs(ctx, []string{first})
	if err != nil || len(actions) != 1 {
		t.Fatalf("redriven handoff: %+v, %v", actions, err)
	}
	if err := h.jobs.ResolveHumanAction(ctx, actions[0].ID, "resolved"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.jobs.OpenHumanAction(ctx, first, handoffKind, "replacement", job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("replacement inherited the manual wait: %v", got)
	}
}

func TestPacerDoesNotRedriveAReplacementAtTheSameRevision(t *testing.T) {
	h := newHarness(t, true)
	ctx := t.Context()
	id := h.park("wr_manual", "10.1000/manual", manualDownloadKind)
	next := h.status().Next
	if err := h.jobs.ResolveHumanAction(ctx, next.ActionID, "resolved"); err != nil {
		t.Fatal(err)
	}
	replacement, err := h.jobs.OpenHumanAction(ctx, id, manualDownloadKind, "replacement", job.Access(true, "paywall"))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.pacer.open(ctx, h.clock, *next); err != nil {
		t.Fatal(err)
	}
	open, err := h.jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
	if err != nil || len(open) != 1 || open[0].ID != replacement || len(h.browser.opened) != 0 {
		t.Fatalf("stale redrive changed the replacement: %+v, %v", open, err)
	}
}

func TestPacerRotationOutlivesRecentHistory(t *testing.T) {
	h := newHarness(t, true)
	first := h.park("wr_repeat", "10.1000/repeat", handoffKind)
	second := h.park("wr_wait", "10.1000/wait", handoffKind)
	h.run()
	other := h.park("wr_other", "10.1000/other", handoffKind)
	_, err := h.jobs.S.DB().Exec(`WITH RECURSIVE n(i) AS (
		VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1000)
		INSERT INTO events(job_id, at, kind, detail_json) SELECT ?, ?, ?, '{}' FROM n`,
		other, store.Now(), PacedOpenEvent)
	if err != nil {
		t.Fatal(err)
	}
	h.clock = h.clock.Add(h.pacer.Config.Drive.EffectiveJobBackoff() + time.Hour)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("lost old turn outside recent window: %v", got)
	}
}

func TestPacerReplacedActionDoesNotInheritWait(t *testing.T) {
	h := newHarness(t, true)
	first := h.park("wr_replace", "10.1000/replace", handoffKind)
	second := h.park("wr_peer", "10.1000/peer", handoffKind)
	h.run()
	if _, err := h.jobs.S.DB().Exec(`UPDATE human_actions SET id = id + 100 WHERE job_id = ?`, first); err != nil {
		t.Fatal(err)
	}
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("stale wait blocked peer: %v", got)
	}
}

func TestPacerIsOffByDefault(t *testing.T) {
	h := newHarness(t, false)
	id := h.park("wr_off", "10.1000/off", "openurl_handoff")
	h.run()
	if len(h.browser.opened) != 0 {
		t.Fatalf("a default config opened %v", h.browser.opened)
	}
	status := h.status()
	if status.Enabled || !slices.Contains(status.Blockers, BlockDisabled) {
		t.Fatalf("status = %+v, want disabled", status)
	}
	if status.Next == nil || status.Next.JobID != id {
		t.Fatalf("status.next = %+v, want the parked job shown even while disabled", status.Next)
	}
}

// One paced open at a time: the second paper waits until the browser answers
// the first, and each open goes through the audited open path as "pacer".
func TestPacerOpensOldestFirstAndOneAtATime(t *testing.T) {
	h := newHarness(t, true)
	first := h.park("wr_first", "10.1000/first", "openurl_handoff")
	second := h.park("wr_second", "10.1000/second", "openurl_handoff")

	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first}) {
		t.Fatalf("opened %v, want the oldest parked job only", got)
	}
	events, err := h.jobs.Events(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	var principal any
	for _, event := range events {
		if event["kind"] == HandoffOpenedEvent {
			principal = event["detail"].(map[string]any)["principal"]
		}
	}
	if principal != "pacer" {
		t.Fatalf("handoff.opened principal = %v, want pacer", principal)
	}

	h.clock = h.clock.Add(2 * time.Minute)
	h.run()
	if got := h.browser.openedJobs(); len(got) != 1 {
		t.Fatalf("opened %v while the first open was still in flight", got)
	}
	if status := h.status(); status.InFlight == nil || status.InFlight.JobID != first || !slices.Contains(status.Blockers, BlockInFlight) {
		t.Fatalf("status = %+v, want the first job in flight", status)
	}

	h.settle(first)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("opened %v after the first settled, want the second next", got)
	}
}

func TestPacerQueuedReplyReleasesOnlyTheTablessWait(t *testing.T) {
	for _, mode := range []string{"queued", "driving", "sign-in", "claim", "new offer"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, true)
			first := h.park("wr_first", "10.1000/first", handoffKind)
			second := h.park("wr_second", "10.2000/second", handoffKind)
			h.run()
			if err := h.jobs.RecordEvent(context.Background(), first, "browser.job_accept",
				map[string]any{"disposition": job.JobAcceptDispositionQueued}); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "driving":
				h.appendEventAt(first, "browser.job_accept", h.clock)
			case "sign-in":
				h.stallSignIn(first)
			case "claim":
				seedBusyClaim(t, h, first, h.clock.Add(time.Minute))
			case "new offer":
				h.appendEventAt(first, "browser.handoff_offered", h.clock)
			}
			h.run()
			want := []string{first}
			if mode == "queued" {
				want = append(want, second)
			}
			if got := h.browser.openedJobs(); !slices.Equal(got, want) {
				t.Fatalf("opened %v, want %v; status %+v", got, want, h.status())
			}
		})
	}
}

func TestPacerQueuedFocusReservationDeadline(t *testing.T) {
	for _, mode := range []string{"late peer", "driving", "effect", "renewed", "late login", "late drive", "live claim"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, true)
			id := h.park("queued", "10.1000/queued", handoffKind)
			record := func(kind string, detail map[string]any) {
				t.Helper()
				if err := h.jobs.RecordEvent(t.Context(), id, kind, detail); err != nil {
					t.Fatal(err)
				}
			}
			disposition := job.JobAcceptDispositionQueued
			if mode == "driving" {
				disposition = "driving"
			}
			record("browser.job_accept", map[string]any{"disposition": disposition})
			if mode == "late peer" {
				record("browser.queue_hold", map[string]any{"reason": "session_evidence"})
			}
			h.run()
			reserved := time.Now()
			h.appendEventAt(id, job.AuthenticationClaimReservedEvent, reserved)
			record(job.AuthenticationClaimReleasedEvent, map[string]any{
				"reason": job.ClaimReleaseReservationDeadline, "state": "reserved",
				"bound": true, "effect_in_flight": mode == "effect",
			})
			if mode == "late peer" {
				record("browser.queue_hold", map[string]any{"reason": "drive_slot"})
			}
			h.clock = reserved.Add(h.pacer.Config.Drive.EffectiveSignInWait() - time.Second)
			if h.status().InFlight == nil {
				t.Fatal("released the focus inside the sign-in wait")
			}
			h.clock = h.clock.Add(time.Minute)
			switch mode {
			case "renewed":
				h.appendEventAt(id, job.AuthenticationClaimReservedEvent, h.clock)
			case "late login":
				h.appendEventAt(id, "browser.auth_pending", h.clock)
			case "late drive":
				h.appendEventAt(id, "browser.job_accept", h.clock)
			case "live claim":
				seedBusyClaim(t, h, id, h.clock.Add(time.Minute))
			}
			h.run()
			peer := h.park("late", "10.2000/late", handoffKind)
			h.run()
			want := []string{id}
			if mode == "late peer" {
				want = append(want, peer)
			}
			if got := h.browser.openedJobs(); !slices.Equal(got, want) {
				t.Fatalf("opened %v, want %v; status %+v", got, want, h.status())
			}
		})
	}
}

func TestPacerRespectsTheHourlyBound(t *testing.T) {
	h := newHarness(t, true)
	h.pacer.Config.Drive.MaxOpensPerHour = 2
	ids := []string{
		h.park("wr_rate_a", "10.1000/rate-a", "openurl_handoff"),
		h.park("wr_rate_b", "10.1000/rate-b", "openurl_handoff"),
		h.park("wr_rate_c", "10.1000/rate-c", "openurl_handoff"),
	}
	for range 3 {
		h.run()
		for _, id := range ids {
			h.settle(id)
		}
		h.clock = h.clock.Add(5 * time.Minute)
	}
	if got := h.browser.openedJobs(); !slices.Equal(got, ids[:2]) {
		t.Fatalf("opened %v within one hour, want exactly two", got)
	}
	if status := h.status(); status.OpensLastHour != 2 || !slices.Contains(status.Blockers, BlockRateLimit) {
		t.Fatalf("status = %+v, want the hourly bound reported", status)
	}
	h.clock = h.clock.Add(time.Hour)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, ids) {
		t.Fatalf("opened %v after the hour passed, want the third", got)
	}
}

func TestPacerDoesNothingWithoutAHolder(t *testing.T) {
	h := newHarness(t, true)
	h.browser.live = false
	id := h.park("wr_absent", "10.1000/absent", "openurl_handoff")
	h.run()
	if len(h.browser.opened) != 0 || slices.Contains(h.eventKinds(id), PacedOpenEvent) {
		t.Fatalf("opened %v with events %v while no holder was connected", h.browser.opened, h.eventKinds(id))
	}
	if status := h.status(); status.HolderConnected || !slices.Contains(status.Blockers, BlockHolderAbsent) {
		t.Fatalf("status = %+v, want holder_absent", status)
	}
}

// A provider serving its block page puts its host in cooldown. The pacer maps
// that host back to the DOI prefix of the papers that went there, so no paper
// under that prefix is opened until the cooldown ends.
func TestPacerSkipsProvidersInCooldown(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	blocked := h.park("wr_cool_blocked", "10.1016/j.example.2020.01.001", "openurl_handoff")
	other := h.park("wr_cool_other", "10.1234/other", "openurl_handoff")
	witness := h.park("wr_cool_witness", "10.1016/j.example.2020.01.002", "manual_download")
	until := h.clock.Add(30 * time.Minute).UTC().Format(time.RFC3339Nano)
	if err := h.jobs.RecordEvent(ctx, witness, job.ProviderCooldownEvent, map[string]any{
		"host": "www.sciencedirect.com", "until": until, "outcome": "rate_limited",
	}); err != nil {
		t.Fatal(err)
	}
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{other}) {
		t.Fatalf("opened %v during a sciencedirect cooldown, want only the unrelated paper", got)
	}
	if status := h.status(); status.Skipped[SkipHostCooldown] < 1 {
		t.Fatalf("status.skipped = %v, want the cooled paper counted", status.Skipped)
	}

	h.settle(other)
	h.clock = h.clock.Add(31 * time.Minute)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{other, blocked}) {
		t.Fatalf("opened %v after the cooldown, want the cooled paper next", got)
	}
}

func TestPacerSkipsAJobBehindARecentChallenge(t *testing.T) {
	h := newHarness(t, true)
	challenged := h.park("wr_challenge", "10.1002/challenged", "openurl_handoff")
	sibling := h.park("wr_challenge_sibling", "10.1002/sibling", "openurl_handoff")
	other := h.park("wr_challenge_other", "10.5555/other", "openurl_handoff")
	if err := h.jobs.S.AppendEvent(context.Background(), challenged, "browser.error", map[string]any{"code": "challenge_blocked"}); err != nil {
		t.Fatal(err)
	}
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{other}) {
		t.Fatalf("opened %v, want neither the challenged paper nor its prefix sibling %s", got, sibling)
	}
}

// stallSignIn stands in for a paced paper whose provider asked for an
// institutional sign-in that never came back: the bridge records
// browser.auth_pending on the job and opens the institution's login gate,
// keyed on the authentication claim like every login gate the bridge opens.
func (h *harness) stallSignIn(jobID string) {
	h.t.Helper()
	ctx := context.Background()
	if err := h.jobs.S.AppendEvent(ctx, jobID, "browser.auth_pending", nil); err != nil {
		h.t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := h.jobs.UpsertHumanGateObservation(ctx, job.HumanGateObservation{
		ID: "gate-login-institution", GateType: job.HumanGateLogin, ScopeClass: string(job.HumanGateScopeAuthenticationClaim),
		ScopeKey: "claim-institution", ClaimMemberJobIDs: []string{jobID}, ObservationRevision: 1, Status: job.HumanGateOpen,
		DetailJSON: `{"source":"auth_pending"}`, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		h.t.Fatal(err)
	}
}

// Measured live 2026-09-23: one paced paper's provider route (Informit)
// asked for a sign-in nobody completed, and the whole drive stopped. A stall
// on one paper settles that paper and cools its route; the drive goes on.
func TestAStalledPacedSignInSettlesThatPaperAndTheDriveContinues(t *testing.T) {
	h := newHarness(t, true)
	stalled := h.park("wr_stall_a", "10.3316/informit.a", "openurl_handoff")
	sameRoute := h.park("wr_stall_c", "10.3316/informit.c", "openurl_handoff")
	other := h.park("wr_stall_b", "10.5555/other", "openurl_handoff")
	h.run()
	h.stallSignIn(stalled)
	h.clock = h.clock.Add(11 * time.Minute)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{stalled, other}) {
		t.Fatalf("opened %v, want the stalled paper then the next paper on another route (not %s)", got, sameRoute)
	}
	status := h.status()
	if status.Paused || len(h.sink.intents) != 0 {
		t.Fatalf("status = %+v with %d notices, want no pause for one paper's sign-in", status, len(h.sink.intents))
	}
	if !slices.Contains(h.eventKinds(stalled), SignInStalledEvent) {
		t.Fatalf("events %v, want the stalled open settled", h.eventKinds(stalled))
	}
	if status.Skipped[SkipHostCooldown] < 1 {
		t.Fatalf("status.skipped = %v, want the same-route paper cooled", status.Skipped)
	}
}

// Two consecutive paced papers on different providers both stuck at the
// sign-in is evidence about the shared institutional sign-in: the drive
// pauses once and notifies once. It resumes on the next sign-in that
// returns, or on an operator resume, which that same evidence cannot undo.
func TestConsecutiveStallsOnDifferentProvidersPauseTheDriveOnce(t *testing.T) {
	for _, exit := range []string{"sign_in_returns", "operator_resume"} {
		t.Run(exit, func(t *testing.T) {
			h := newHarness(t, true)
			ctx := context.Background()
			first := h.park("wr_shared_a", "10.1111/a", "openurl_handoff")
			second := h.park("wr_shared_b", "10.2222/b", "openurl_handoff")
			third := h.park("wr_shared_c", "10.3333/c", "openurl_handoff")
			h.run()
			h.stallSignIn(first)
			h.clock = h.clock.Add(11 * time.Minute)
			h.run()
			h.stallSignIn(second)
			h.clock = h.clock.Add(11 * time.Minute)
			h.run()
			h.run()
			if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
				t.Fatalf("opened %v, want two opens and then a pause", got)
			}
			if len(h.sink.intents) != 1 || h.sink.intents[0].Category != notify.CategoryDecisionOpened {
				t.Fatalf("notifications = %+v, want exactly one decision notice", h.sink.intents)
			}
			if status := h.status(); !status.Paused || status.PausedReason != PauseSignIn {
				t.Fatalf("status = %+v, want paused for the shared sign-in", status)
			}

			if exit == "sign_in_returns" {
				if err := h.jobs.S.AppendEvent(ctx, second, "browser.auth_returned", nil); err != nil {
					t.Fatal(err)
				}
				if err := h.jobs.ResolveHumanGate(ctx, job.HumanGateLogin, string(job.HumanGateScopeAuthenticationClaim), "claim-institution", 1); err != nil {
					t.Fatal(err)
				}
			} else if _, err := h.pacer.Resume(ctx); err != nil {
				t.Fatal(err)
			}
			h.run()
			h.run()
			if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second, third}) {
				t.Fatalf("opened %v after %s, want the drive resumed", got, exit)
			}
			if status := h.status(); status.Paused || len(h.sink.intents) != 1 {
				t.Fatalf("status = %+v with %d notices after %s, want resumed and still one notice", status, len(h.sink.intents), exit)
			}
		})
	}
}

// Stalls through two resolver profiles are two institutions' sign-ins, not
// one shared sign-in: each paper's route cools, the drive does not pause,
// and a paper through a third profile still opens.
func TestStallsAtDifferentInstitutionsDoNotPauseTheDrive(t *testing.T) {
	h := newHarness(t, true)
	h.pacer.Config.Browser.Resolvers = map[string]config.Institution{
		"alpha": {OpenURLBase: "https://alpha.example.edu/openurl"},
		"beta":  {OpenURLBase: "https://beta.example.edu/openurl"},
		"gamma": {OpenURLBase: "https://gamma.example.edu/openurl"},
	}
	first := h.parkVia("wr_inst_a", "10.1111/a", "openurl_handoff", "alpha")
	second := h.parkVia("wr_inst_b", "10.2222/b", "openurl_handoff", "beta")
	third := h.parkVia("wr_inst_c", "10.3333/c", "openurl_handoff", "gamma")
	h.run()
	h.stallSignIn(first)
	h.clock = h.clock.Add(11 * time.Minute)
	h.run()
	h.stallSignIn(second)
	h.clock = h.clock.Add(11 * time.Minute)
	h.run()
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second, third}) {
		t.Fatalf("opened %v, want the third institution's paper opened after two unrelated stalls", got)
	}
	if status := h.status(); status.Paused || len(h.sink.intents) != 0 {
		t.Fatalf("status = %+v with %d notices, want no shared sign-in pause", status, len(h.sink.intents))
	}
}

// appendEventAt records a job event at a chosen time, as the bridge would
// have recorded it then.
func (h *harness) appendEventAt(jobID, kind string, at time.Time) {
	h.t.Helper()
	if _, err := h.jobs.S.DB().ExecContext(context.Background(),
		"INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, ?, '{}')",
		jobID, store.FormatTime(at), kind); err != nil {
		h.t.Fatal(err)
	}
}

// auth_pending toggles per tab: a sign-in that returned and then asked
// again is a fresh sign-in, and its wait starts at the new auth_pending,
// not at the first one.
func TestAReturnedSignInRestartsTheSignInWait(t *testing.T) {
	h := newHarness(t, true)
	id := h.park("wr_rechallenge", "10.1000/rechallenge", "openurl_handoff")
	h.run()
	start := h.clock
	h.appendEventAt(id, "browser.auth_pending", start.Add(time.Minute))
	h.appendEventAt(id, "browser.auth_returned", start.Add(2*time.Minute))
	h.appendEventAt(id, "browser.auth_pending", start.Add(9*time.Minute))
	h.clock = start.Add(12 * time.Minute)
	h.run()
	if slices.Contains(h.eventKinds(id), SignInStalledEvent) {
		t.Fatalf("events %v, want no stall three minutes into a fresh sign-in", h.eventKinds(id))
	}
	h.clock = start.Add(20 * time.Minute)
	h.run()
	if !slices.Contains(h.eventKinds(id), SignInStalledEvent) {
		t.Fatalf("events %v, want a stall once the fresh sign-in outlived its wait", h.eventKinds(id))
	}
}

// The live pause of 2026-09-23 was written by the old binary for one
// paper's stall. After the upgrade it must clear by itself, and an operator
// resume must hold against the sign-in evidence that is already known.
func TestAnOldSignInPauseClearsAndAnOperatorResumeHolds(t *testing.T) {
	for _, operatorResume := range []bool{false, true} {
		t.Run(fmt.Sprintf("operator_resume=%t", operatorResume), func(t *testing.T) {
			h := newHarness(t, true)
			ctx := context.Background()
			stalled := h.park("wr_legacy_a", "10.3316/legacy", "openurl_handoff")
			next := h.park("wr_legacy_b", "10.5555/next", "openurl_handoff")
			h.run()
			h.stallSignIn(stalled)
			h.clock = h.clock.Add(11 * time.Minute)
			if err := h.jobs.S.RecordSystemEvent(ctx, PausedEvent, map[string]any{
				"reason": PauseSignIn, "gate_type": string(job.HumanGateLogin),
			}); err != nil {
				t.Fatal(err)
			}
			if operatorResume {
				if _, err := h.pacer.Resume(ctx); err != nil {
					t.Fatal(err)
				}
			}
			h.run()
			h.run()
			if status := h.status(); status.Paused || len(h.sink.intents) != 0 {
				t.Fatalf("status = %+v with %d notices, want the old pause cleared and not re-raised", status, len(h.sink.intents))
			}
			if got := h.browser.openedJobs(); !slices.Equal(got, []string{stalled, next}) {
				t.Fatalf("opened %v, want the drive to continue with the next paper", got)
			}
		})
	}
}

func TestPacerSharedLoginGate(t *testing.T) {
	for _, mode := range []string{"shared grant", "shared wall", "live", "released", "renewed sibling", "old release"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, true)
			ctx := t.Context()
			first := h.park("owner", "10.1000/owner", handoffKind)
			second := h.park("sibling", "10.2000/sibling", handoffKind)
			h.run()
			h.settle(first)
			when := store.Now()
			detail := `{"source":"auth_pending"}`
			if mode == "shared grant" || mode == "shared wall" {
				detail = job.SharedLoginGateDetail
			} else {
				if _, err := h.jobs.ReserveAuthenticationEntryLease(ctx, job.AuthenticationEntryLeaseInput{
					AuthenticationClaimID: "shared", LeaseID: "entry", OwnerID: first,
					BrowserHolderGeneration: 1, LeaseUntil: time.Now().Add(time.Minute),
				}); err != nil {
					t.Fatal(err)
				}
				if mode != "live" {
					if err := h.jobs.ExpireAuthenticationEntryLease(ctx, "shared", 1, "entry", job.ClaimReleaseBindDeadline); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "old release" {
					when = store.Now()
				}
			}
			if err := h.jobs.UpsertHumanGateObservation(ctx, job.HumanGateObservation{
				ID: "login", GateType: job.HumanGateLogin, ScopeClass: string(job.HumanGateScopeAuthenticationClaim),
				ScopeKey: "shared", ClaimMemberJobIDs: []string{second, first}, ObservationRevision: 1,
				Status: job.HumanGateOpen, DetailJSON: detail, CreatedAt: when, UpdatedAt: when,
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "shared wall" || mode == "renewed sibling" {
				h.appendEventAt(second, "browser.auth_pending", h.clock.Add(time.Second))
			}
			h.run()
			want := []string{first}
			if mode == "shared grant" || mode == "released" {
				want = append(want, second)
			}
			if got := h.browser.openedJobs(); !slices.Equal(got, want) {
				t.Fatalf("opened %v, want %v; status %+v", got, want, h.status())
			}
		})
	}
}

// Live run 2026-12-31: the paper that failed used a sign-in another paper had
// completed, so no lease of its own could end the wait at its login gate.
func TestPacerContinuesAfterAFailureOnASharedSignIn(t *testing.T) {
	for _, tc := range []struct{ otherWall, otherParked bool }{{}, {otherWall: true}, {otherWall: true, otherParked: true}} {
		t.Run(fmt.Sprintf("another paper at a wall %v after its own failure %v", tc.otherWall, tc.otherParked), func(t *testing.T) {
			h := newHarness(t, true)
			ctx := t.Context()
			first := h.park("wr_shared_owner", "10.1000/owner", handoffKind)
			second := h.park("wr_shared_failed", "10.2000/failed", handoffKind)
			third := h.park("wr_shared_next", "10.3000/next", handoffKind)
			h.run()
			h.settle(first)
			if tc.otherParked {
				// The first paper's own route failed earlier, so its tab
				// belongs to a parked claim when a person signs in there.
				seedBusyClaim(t, h, first, h.clock.Add(time.Hour))
				if _, err := h.jobs.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET phase='bound'`); err != nil {
					t.Fatal(err)
				}
				if err := h.jobs.EndSignInRoute(ctx, first, 1, "connect.publisher.example.test", time.Now()); err != nil {
					t.Fatal(err)
				}
				claim, err := h.jobs.MaterializationClaimByBindingID(ctx, "pacer-binding")
				if err != nil || claim == nil || claim.Phase != "parked" {
					t.Fatalf("first paper's claim = %+v, %v; want it parked", claim, err)
				}
			}
			if _, err := h.jobs.ReserveAuthenticationEntryLease(ctx, job.AuthenticationEntryLeaseInput{
				AuthenticationClaimID: "shared", LeaseID: "entry", OwnerID: first,
				BrowserHolderGeneration: 1, LeaseUntil: time.Now().Add(time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.jobs.S.DB().ExecContext(ctx, `UPDATE authentication_entry_leases
				SET state='human', human_owner_id=owner_id, lease_until=NULL`); err != nil {
				t.Fatal(err)
			}
			before, found, err := h.jobs.GetAuthenticationEntryLease(ctx, "shared")
			if err != nil || !found {
				t.Fatalf("shared entry: found=%v err=%v", found, err)
			}
			h.run()

			if err := h.jobs.RecordEvent(ctx, second, "browser.auth_pending", nil); err != nil {
				t.Fatal(err)
			}
			now := store.Now()
			if err := h.jobs.UpsertHumanGateObservation(ctx, job.HumanGateObservation{
				ID: "login", GateType: job.HumanGateLogin, ScopeClass: string(job.HumanGateScopeAuthenticationClaim),
				ScopeKey: "shared", ClaimMemberJobIDs: []string{first, second, third}, ObservationRevision: 1,
				Status: job.HumanGateOpen, DetailJSON: `{"source":"auth_pending"}`, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.otherWall {
				if err := h.jobs.RecordEvent(ctx, first, "browser.auth_pending", nil); err != nil {
					t.Fatal(err)
				}
			}
			h.run()
			if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
				t.Fatalf("opened %v while the second paper signs in", got)
			}

			if err := h.jobs.EndSignInRoute(ctx, second, 1, "connect.publisher.example.test", time.Now()); err != nil {
				t.Fatal(err)
			}
			h.run()
			want := []string{first, second}
			if !tc.otherWall {
				want = append(want, third)
			}
			if got := h.browser.openedJobs(); !slices.Equal(got, want) {
				t.Fatalf("opened %v, want %v; status %+v", got, want, h.status())
			}
			attention, err := h.jobs.CurrentHumanAttention(ctx)
			if err != nil || (len(attention.Gates) == 1) != tc.otherWall {
				t.Fatalf("open gates = %+v, %v; want the login gate open: %v", attention.Gates, err, tc.otherWall)
			}
			after, _, err := h.jobs.GetAuthenticationEntryLease(ctx, "shared")
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("shared entry = %+v, %v; want it unchanged from %+v", after, err, before)
			}
		})
	}
}

func TestPacerLostSignInSurface(t *testing.T) {
	for _, tc := range []struct {
		name, claim                    string
		effect, renewed, busy, advance bool
	}{
		{name: "lost", claim: "claim-institution", advance: true},
		{name: "other claim", claim: "other"},
		{name: "unresolved effect", claim: "claim-institution", effect: true},
		{name: "new wall", claim: "claim-institution", renewed: true},
		{name: "busy until lease expires", claim: "claim-institution", busy: true, advance: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, true)
			first := h.park("wr_lost", "10.1000/lost", handoffKind)
			second := h.park("wr_next", "10.2000/next", handoffKind)
			h.run()
			h.stallSignIn(first)
			if err := h.jobs.RecordEvent(context.Background(), first, job.AuthenticationClaimReleasedEvent, map[string]any{
				"reason": job.ClaimReleaseBindDeadline, "claim_id": tc.claim, "effect_in_flight": tc.effect,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.renewed {
				h.appendEventAt(first, "browser.auth_pending", h.clock.Add(time.Second))
			}
			if tc.busy {
				seedBusyClaim(t, h, first, h.clock.Add(time.Minute))
				h.run()
				if !slices.Contains(h.status().Blockers, BlockBrowserBusy) || len(h.browser.openedJobs()) != 1 {
					t.Fatal("surface loss bypassed a live claim")
				}
			}
			h.clock = h.clock.Add(2 * time.Minute)
			h.run()
			want := []string{first}
			if tc.advance {
				want = append(want, second)
			}
			if got := h.browser.openedJobs(); !slices.Equal(got, want) {
				t.Fatalf("opened %v, want %v, status %+v", got, want, h.status())
			}
		})
	}
}

// A sign-in inside its wait bound is somebody at the identity provider: the
// pacer waits without pausing or notifying.
func TestPacerWaitsOnAFreshSignIn(t *testing.T) {
	h := newHarness(t, true)
	id := h.park("wr_fresh_signin", "10.1000/fresh", "openurl_handoff")
	now := h.clock.UTC().Format(time.RFC3339Nano)
	if err := h.jobs.UpsertHumanGateObservation(context.Background(), job.HumanGateObservation{
		ID: "gate-fresh-1", GateType: job.HumanGateMFA, ScopeClass: string(job.HumanGateScopeAuthenticationClaim),
		ScopeKey: "claim-fresh", DependentJobIDs: []string{id}, ObservationRevision: 1, Status: job.HumanGateOpen,
		DetailJSON: `{}`, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	h.run()
	status := h.status()
	if len(h.browser.opened) != 0 || len(h.sink.intents) != 0 || status.Paused || !slices.Contains(status.Blockers, BlockSignInPending) {
		t.Fatalf("opened=%v notices=%d status=%+v, want a quiet wait", h.browser.opened, len(h.sink.intents), status)
	}
}

func TestPacerBacksOffAJobItOpened(t *testing.T) {
	h := newHarness(t, true)
	id := h.park("wr_backoff", "10.1000/backoff", "openurl_handoff")
	h.run()
	h.settle(id)
	h.clock = h.clock.Add(5 * time.Hour)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{id}) {
		t.Fatalf("opened %v within the backoff, want one open", got)
	}
	h.clock = h.clock.Add(time.Hour + time.Minute)
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{id, id}) {
		t.Fatalf("opened %v after the backoff, want the job again", got)
	}
}

func TestOperatorPauseHoldsUntilResume(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	id := h.park("wr_pause", "10.1000/pause", "openurl_handoff")
	if _, err := h.pacer.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	h.run()
	if len(h.browser.opened) != 0 {
		t.Fatalf("opened %v while the operator paused the drive", h.browser.opened)
	}
	status, err := h.pacer.Resume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Paused {
		t.Fatalf("status after resume = %+v", status)
	}
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{id}) {
		t.Fatalf("opened %v after resume", got)
	}
}

// seedBusyClaim pins one live materialization claim on an unrelated job, the
// exact "browser is driving something" state LiveBrowserWork counts.
func seedBusyClaim(t *testing.T, h *harness, jobID string, future time.Time) {
	t.Helper()
	created := store.FormatTime(future.Add(-time.Hour))
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT OR IGNORE INTO institution_profiles
		  (id, configured_name, revision, authority_digest, authentication_claim_id, created_at, updated_at)
		  VALUES ('pacer-profile', 'pacer profile', 1, 'digest', 'auth-claim', ?, ?)`, []any{created, created}},
		{`INSERT INTO browser_candidates
		  (id, job_id, job_attempt_revision, institution_profile_id, institution_profile_revision,
		   route_revision, route_class, identifier_strategy, pre_route_safety_key, safety_domain_id,
		   adapter_revision, effect_contract_id, status, created_at, updated_at)
		  VALUES ('pacer-cand', ?, 1, 'pacer-profile', 1, 1, 'institutional', 'doi',
		          'pre-route', 'institution:institutional', 'adapter-1', 'effect-1', 'claimed', ?, ?)`, []any{jobID, created, created}},
		{`INSERT INTO materialization_claims
		  (id, candidate_id, browser_holder_generation, materialization_kind, binding_id,
		   phase, lease_until, created_at, updated_at)
		  VALUES ('pacer-claim', 'pacer-cand', 1, 'browser_tab', 'pacer-binding', 'claimed', ?, ?, ?)`, []any{store.FormatTime(future), created, created}},
	} {
		if _, err := h.jobs.S.DB().ExecContext(context.Background(), stmt.query, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPacerSkipsBusyDuplicateForeignAndParked covers the four candidate
// guards the pacer applies before it opens a handoff in the operator's own
// browser. Each case starts from the oldest-first pass, then checks which job
// opens and which skip counter records the pass-over.
func TestPacerSkipsBusyDuplicateForeignAndParked(t *testing.T) {
	t.Run("browser busy", func(t *testing.T) {
		h := newHarness(t, true)
		busy := h.park("wr_busy_claim", "10.1000/busy-claim", "openurl_handoff")
		h.park("wr_busy_next", "10.5555/busy-next", "openurl_handoff")
		seedBusyClaim(t, h, busy, h.clock.Add(time.Hour))
		h.run()
		if got := h.browser.openedJobs(); len(got) != 0 {
			t.Fatalf("opened %v with a live claim on the browser, want nothing", got)
		}
		status := h.status()
		if !slices.Contains(status.Blockers, BlockBrowserBusy) {
			t.Fatalf("blockers = %v, want %s", status.Blockers, BlockBrowserBusy)
		}
	})
	t.Run("duplicate action", func(t *testing.T) {
		h := newHarness(t, true)
		ctx := context.Background()
		dup := h.park("wr_dup", "10.1000/dup", "openurl_handoff")
		other := h.park("wr_dup_other", "10.5555/dup-other", "openurl_handoff")
		if _, err := h.jobs.OpenHumanAction(ctx, dup, "manual_download", "second prompt", job.Access(false, "landing_page")); err != nil {
			t.Fatal(err)
		}
		h.run()
		if got := h.browser.openedJobs(); !slices.Equal(got, []string{other}) {
			t.Fatalf("opened %v, want the unambiguous next job %s", got, other)
		}
		if status := h.status(); status.Skipped[SkipDuplicateOnJob] != 2 {
			t.Fatalf("skipped = %v, want two %s counts for the ambiguous job", status.Skipped, SkipDuplicateOnJob)
		}
	})
	t.Run("foreign kind", func(t *testing.T) {
		h := newHarness(t, true)
		ctx := context.Background()
		foreign := h.park("wr_foreign", "10.1000/foreign", "openurl_handoff")
		other := h.park("wr_foreign_other", "10.5555/foreign-other", "openurl_handoff")
		if _, err := h.jobs.S.DB().ExecContext(ctx, `UPDATE human_actions SET kind='verify_identity' WHERE job_id=?`, foreign); err != nil {
			t.Fatal(err)
		}
		h.run()
		if got := h.browser.openedJobs(); !slices.Equal(got, []string{other}) {
			t.Fatalf("opened %v, want the openable next job %s", got, other)
		}
		if status := h.status(); status.Skipped[SkipOtherKind] != 1 {
			t.Fatalf("skipped = %v, want one %s count", status.Skipped, SkipOtherKind)
		}
	})
	t.Run("not awaiting", func(t *testing.T) {
		h := newHarness(t, true)
		ctx := context.Background()
		parked := h.park("wr_ready", "10.1000/ready", "openurl_handoff")
		other := h.park("wr_ready_other", "10.5555/ready-other", "openurl_handoff")
		if _, err := h.jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET state='ready' WHERE id=?`, parked); err != nil {
			t.Fatal(err)
		}
		h.run()
		if got := h.browser.openedJobs(); !slices.Equal(got, []string{other}) {
			t.Fatalf("opened %v, want the parked job %s", got, other)
		}
		if status := h.status(); status.Skipped[SkipNotAwaiting] != 1 {
			t.Fatalf("skipped = %v, want one %s count", status.Skipped, SkipNotAwaiting)
		}
	})
}

// declinedReason returns the reason recorded on jobID's drive.open_declined
// event, or "" when it has none.
func (h *harness) declinedReason(jobID string) string {
	h.t.Helper()
	events, err := h.jobs.Events(context.Background(), jobID)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, event := range events {
		if event["kind"] == OpenDeclinedEvent {
			reason, _ := event["detail"].(map[string]any)["reason"].(string)
			return reason
		}
	}
	return ""
}

// A paced open the browser cannot honour must settle at once. Losing the
// decline event leaves Status reporting a paper with no surface as in flight,
// and nothing else opens for the whole settle window.
func TestPacerDeclinedOpenSettlesAndNextPaperOpensImmediately(t *testing.T) {
	boom := fmt.Errorf("bridge exploded")
	for _, test := range []struct {
		name       string
		answer     func() (int, bool, error)
		wantReason string
		wantErr    bool
	}{
		{"holder_absent", func() (int, bool, error) { return 0, false, nil }, "holder_absent", false},
		{"not_offerable", func() (int, bool, error) { return 0, true, nil }, "not_offerable", false},
		{"error", func() (int, bool, error) { return 0, false, boom }, "error", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, true)
			first := h.park("wr_decl_first", "10.1000/decl-first", "openurl_handoff")
			second := h.park("wr_decl_second", "10.1000/decl-second", "openurl_handoff")
			h.browser.openAnswer = test.answer
			err := h.pacer.RunDue(context.Background())
			if test.wantErr != (err != nil) {
				t.Fatalf("RunDue error = %v, want error: %v", err, test.wantErr)
			}
			if got := h.declinedReason(first); got != test.wantReason {
				t.Fatalf("declined reason = %q, want %q (events %v)", got, test.wantReason, h.eventKinds(first))
			}
			if status := h.status(); status.InFlight != nil || slices.Contains(status.Blockers, BlockInFlight) {
				t.Fatalf("status = %+v, a declined open must not stay in flight", status)
			}
			h.browser.openAnswer = nil
			h.run()
			if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
				t.Fatalf("opened %v, want the second paper opened on the very next pass", got)
			}
		})
	}
}

// A redrive the store refuses is a race with the browser or the operator, not
// a pacer failure: the open settles as declined and the pass returns nil.
func TestPacerRefusedRedriveDeclinesWithoutFailingThePass(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	id := h.park("wr_refused", "10.1000/refused", "manual_download")
	action, err := h.jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
	if err != nil || len(action) != 1 {
		t.Fatalf("open actions = %+v, %v", action, err)
	}
	// A live lease is the store's "being worked" conflict.
	if _, err := h.jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET lease_owner='worker', lease_expires_at=? WHERE id=?`,
		store.FormatTime(h.clock.Add(time.Hour)), id); err != nil {
		t.Fatal(err)
	}
	err = h.pacer.open(ctx, h.clock, Candidate{JobID: id, ActionID: action[0].ID, Action: manualDownloadKind, Reason: "redrive_manual_download", revision: action[0].Revision})
	if err != nil {
		t.Fatalf("open returned %v, want nil for a refused redrive", err)
	}
	if got := h.declinedReason(id); got != "redrive_refused" {
		t.Fatalf("declined reason = %q, want redrive_refused", got)
	}
	if len(h.browser.opened) != 0 {
		t.Fatalf("opened %v after a refused redrive", h.browser.opened)
	}
}

// A manual download is redriven through the same store function `jobs
// redrive` uses, then opened; a conservative advisory is never opened,
// because its only surface is the OS launcher outside papio's window.
func TestPacerRedrivesManualDownloadsAndNeverOpensAdvisories(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	advisory := h.park("wr_advisory", "10.1000/advisory", "openurl_available")
	manual := h.park("wr_manual", "10.1000/manual", "manual_download")
	h.run()
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{manual}) {
		t.Fatalf("opened %v, want the redriven manual download and not the advisory %s", got, advisory)
	}
	open, err := h.jobs.ListOpenHumanActionsForJobs(ctx, []string{manual})
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Kind != "openurl_handoff" {
		t.Fatalf("open actions after the paced redrive = %+v, want one institutional handoff", open)
	}
	if !slices.Contains(h.eventKinds(manual), "job.retry_requested") {
		t.Fatalf("events %v, want the ordinary redrive record", h.eventKinds(manual))
	}
}

// Live 2026-09-24 (job_49a7…): the paced drive redrove the manual download the
// PMC open-access page left, and the redrive opened the library route, which
// had already reported no entitlement. The browser drove it, the library said
// no entitlement again, and the job ended unavailable with PMC still in hand.
// The redrive now returns the job to resolving, so the pass opens nothing:
// resolving re-derives the open-access handoff, which the bridge offers.
func TestPacerRedriveOfOpenAccessManualDownloadNeverOpensTheLibraryRoute(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	id, err := h.jobs.CreateRequest(ctx, "wr_oa_manual", work.Work{DOI: "10.1001/oa.manual"}, "", "",
		job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	// The library route proved empty on an earlier pass.
	if err := h.jobs.RecordEvent(ctx, id, "browser.no_entitlement_requeue", map[string]any{"outcome": "no_entitlement"}); err != nil {
		t.Fatal(err)
	}
	if err := h.jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, handoffKind,
		app.OABrowserHandoffActionDetail("https://pmc.example.org/articles/PMC1/"), nil, job.Access(false, "anti_bot")); err != nil {
		t.Fatal(err)
	}
	// The article agent could not drive the open-access page.
	if _, err := h.jobs.S.DB().ExecContext(ctx, `UPDATE human_actions SET status='resolved' WHERE job_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := h.jobs.RecordEvent(ctx, id, "browser.provider_outcome", map[string]any{"outcome": "ui_changed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.jobs.OpenHumanAction(ctx, id, manualDownloadKind,
		"papio has no adapter for this provider yet; download the PDF yourself for now", job.Access(false, "landing_page")); err != nil {
		t.Fatal(err)
	}

	h.run()
	if got := h.browser.openedJobs(); len(got) != 0 {
		t.Fatalf("pacer surfaced %v, want nothing opened on the rediscovery pass", got)
	}
	open, err := h.jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
	if err != nil || len(open) != 0 {
		t.Fatalf("open actions after the paced redrive = %+v err=%v; want no library handoff", open, err)
	}
	row, err := h.jobs.Get(ctx, id)
	if err != nil || row.State != job.StateResolving {
		t.Fatalf("job after the paced redrive = %+v err=%v; want resolving", row, err)
	}
	kinds := h.eventKinds(id)
	if !slices.Contains(kinds, PacedOpenEvent) || !slices.Contains(kinds, "job.retry_requested") || slices.Contains(kinds, OpenDeclinedEvent) {
		t.Fatalf("events %v; want the paced open and its redrive, and no declined open", kinds)
	}
}

// Quiet hours in the notification config also quiet the drive.
func TestPacerHonoursQuietHours(t *testing.T) {
	h := newHarness(t, true)
	h.park("wr_quiet", "10.1000/quiet", "openurl_handoff")
	local := h.clock.In(time.Local)
	start := local.Add(-time.Hour).Format("15:04")
	end := local.Add(time.Hour).Format("15:04")
	h.pacer.Config.Notify.QuietHours = start + "-" + end
	h.run()
	if status := h.status(); len(h.browser.opened) != 0 || !slices.Contains(status.Blockers, BlockQuietHours) {
		t.Fatalf("opened %v with blockers %v inside quiet hours", h.browser.opened, status.Blockers)
	}
}

// A crash between the pause commit and the sign-in notice must not silence
// the episode: the next pass retries the notice under the same episode key
// instead of pausing again, and the retry does not duplicate a notice that
// already went out.
func TestPauseNoticeRetriesAfterACrashBetweenPauseAndRoute(t *testing.T) {
	newUnannouncedPause := func(t *testing.T) *harness {
		h := newHarness(t, true)
		first := h.park("wr_pause_retry_a", "10.1111/a", "openurl_handoff")
		second := h.park("wr_pause_retry_b", "10.2222/b", "openurl_handoff")
		h.run()
		h.stallSignIn(first)
		h.clock = h.clock.Add(11 * time.Minute)
		h.run()
		h.stallSignIn(second)
		h.clock = h.clock.Add(11 * time.Minute)
		// This pass pauses without a notifier, so only the pause episode
		// survives, exactly like a kill after RecordSystemEvent.
		h.pacer.Notifier = nil
		h.run()
		if status := h.status(); !status.Paused || len(h.sink.intents) != 0 {
			t.Fatalf("status = %+v with %d notices, want an unannounced pause", status, len(h.sink.intents))
		}
		h.pacer.Notifier = h.sink
		return h
	}
	h := newUnannouncedPause(t)
	opensBefore := len(h.browser.openedJobs())
	h.run()
	if len(h.sink.intents) != 1 {
		t.Fatalf("notices = %d, want exactly one retried pause notice", len(h.sink.intents))
	}
	if got := len(h.browser.openedJobs()); got != opensBefore {
		t.Fatalf("opened %d jobs after the retry, want no new open while paused", got)
	}
	h.run()
	if len(h.sink.intents) != 1 {
		t.Fatalf("notices = %d after a second pass, want no duplicate", len(h.sink.intents))
	}
}

// A route the pacer cannot name (a job that cannot be read, or a paper with
// no DOI prefix) is not a second provider: it never satisfies the
// two-provider predicate for the shared sign-in pause.
func TestUnknownRoutesNeverCountAsTwoProvidersForTheSharedSignIn(t *testing.T) {
	cases := []struct {
		name         string
		dois         [2]string
		missingLater bool
		want         bool
	}{
		{name: "two known prefixes", dois: [2]string{"10.1111/a", "10.2222/b"}, want: true},
		{name: "two jobs without DOIs", dois: [2]string{"", ""}},
		{name: "one empty and one known prefix", dois: [2]string{"", "10.2222/b"}},
		{name: "known prefix and a job that cannot be read", dois: [2]string{"10.1111/a", ""}, missingLater: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, true)
			ctx := context.Background()
			earlier := h.park("wr_unk_a", tc.dois[0], "openurl_handoff")
			later := h.park("wr_unk_b", tc.dois[1], "openurl_handoff")
			if tc.missingLater {
				later = "job_does_not_exist"
			}
			opens := []job.EventRecord{{Seq: 9002, JobID: later}, {Seq: 9001, JobID: earlier}}
			for _, open := range opens {
				if err := h.jobs.S.RecordSystemEvent(ctx, SignInStalledEvent, map[string]any{"paced_open_seq": float64(open.Seq)}); err != nil {
					t.Fatal(err)
				}
			}
			got, _, err := h.pacer.sharedSignInEvidence(ctx, opens)
			if err != nil {
				t.Fatal(err)
			}
			if (got != nil) != tc.want {
				t.Fatalf("evidence = %+v, want evidence=%t", got, tc.want)
			}
		})
	}
}

// A failed route lookup is not evidence that the shared sign-in cleared: an
// existing pause stays as it is, with no resume, no re-pause and no new
// notice, and the drive opens nothing while the lookup fails.
func TestAFailedRouteLookupLeavesAnExistingPauseUnchanged(t *testing.T) {
	h := newHarness(t, true)
	ctx := context.Background()
	first := h.park("wr_lookup_a", "10.1111/a", "openurl_handoff")
	second := h.park("wr_lookup_b", "10.2222/b", "openurl_handoff")
	third := h.park("wr_lookup_c", "10.3333/c", "openurl_handoff")
	h.run()
	h.stallSignIn(first)
	h.clock = h.clock.Add(11 * time.Minute)
	h.run()
	h.stallSignIn(second)
	h.clock = h.clock.Add(11 * time.Minute)
	h.run()
	h.run()
	if status := h.status(); !status.Paused || len(h.sink.intents) != 1 {
		t.Fatalf("status = %+v with %d notices, want the shared sign-in pause", status, len(h.sink.intents))
	}

	// The pause owes its notice: drop the marker, as a Route failure would
	// have left it.
	if _, err := h.jobs.S.DB().ExecContext(ctx, "DELETE FROM events WHERE kind = ?", PausedNotifiedEvent); err != nil {
		t.Fatal(err)
	}
	var policy string
	if err := h.jobs.S.DB().QueryRowContext(ctx, "SELECT policy_json FROM jobs WHERE id = ?", second).Scan(&policy); err != nil {
		t.Fatal(err)
	}
	setPolicy := func(value string) {
		t.Helper()
		if _, err := h.jobs.S.DB().ExecContext(ctx, "UPDATE jobs SET policy_json = ? WHERE id = ?", value, second); err != nil {
			t.Fatal(err)
		}
	}
	setPolicy("not json")
	h.run()
	h.run()
	resumes, err := h.jobs.EventsOfKind(ctx, ResumedEvent, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(resumes) != 0 || !h.status().Paused {
		t.Fatalf("resumes = %d, status = %+v, want the pause unchanged by a failed lookup", len(resumes), h.status())
	}
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("opened %v, want no open (not %s) while the lookup fails", got, third)
	}

	if len(h.sink.intents) != 1 {
		t.Fatalf("%d notices after a failed lookup, want none routed on that pass", len(h.sink.intents))
	}

	setPolicy(policy)
	h.run()
	h.run()
	if status := h.status(); !status.Paused || len(h.sink.intents) != 2 {
		t.Fatalf("status = %+v with %d notices after the lookup recovered, want the pause held and the owed notice routed once", status, len(h.sink.intents))
	}
	if got := h.browser.openedJobs(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("opened %v, want the pause held", got)
	}
}
