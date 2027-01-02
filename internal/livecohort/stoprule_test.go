// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/job"
)

type signalFunc func() ([]StopSignal, error)

// StopSignals returns only the signals of the jobs asked for, as the store does.
func (f signalFunc) StopSignals(_ context.Context, jobIDs []string) ([]StopSignal, error) {
	all, err := f()
	return slices.DeleteFunc(slices.Clone(all), func(s StopSignal) bool { return !slices.Contains(jobIDs, s.JobID) }), err
}

func signals(list ...StopSignal) signalFunc {
	return func() ([]StopSignal, error) { return list, nil }
}

// afterSubmitting holds the signals back until the daemon has n jobs, so the
// test exercises settlement and not the submission loop.
func afterSubmitting(daemon *fakeDaemon, n int, list ...StopSignal) signalFunc {
	return func() ([]StopSignal, error) {
		if len(daemon.submitted) < n {
			return nil, nil
		}
		return list, nil
	}
}

func doiWork(key, doi string) bench.Work {
	return bench.Work{Key: key, Request: bench.Request{DOI: doi}, ExpectedClass: bench.ReadyAfterHumanBoundary}
}

// stopRun keeps jobs unless the stop rule cancels them, so every cancellation
// in these tests is the rule's own.
func stopRun(t *testing.T, daemon *fakeDaemon, reader StopSignalReader, cohort bench.Cohort, mutate func(*Options)) (Report, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := Options{
		Cohort: cohort, Caller: daemon, Lookup: daemon, StopSignals: reader, RunID: "testrun",
		PerWorkBudget: time.Minute, ParkSettle: time.Microsecond, Poll: time.Microsecond,
	}
	if mutate != nil {
		mutate(&opts)
	}
	return Run(ctx, opts)
}

func outcomes(report Report) map[string]Outcome {
	out := map[string]Outcome{}
	for _, row := range report.Results {
		out[row.Key] = row.Outcome
	}
	return out
}

func TestARefusalStopsTheWholeRun(t *testing.T) {
	for _, kind := range []SignalKind{signalRefused, signalHTTP429} {
		t.Run(string(kind), func(t *testing.T) {
			daemon := newFakeDaemon()
			daemon.states["job_refused"] = []api.JobDetailV3{detail(job.StateRetryWait, "")}
			daemon.states["job_other"] = []api.JobDetailV3{detail(job.StateFetching, "")}
			daemon.states["job_got"] = []api.JobDetailV3{detail(job.StateReady, "")}
			reader := afterSubmitting(daemon, 3, StopSignal{JobID: "job_refused", Kind: kind, Host: "www.example.org", At: time.Now()})
			report, err := stopRun(t, daemon, reader, cohortOf(
				doiWork("other", "10.1371/a"), doiWork("refused", "10.1016/b"), doiWork("got", "10.1038/c")), nil)
			if !errors.Is(err, ErrStopped) {
				t.Fatalf("err = %v, want ErrStopped", err)
			}
			got := outcomes(report)
			if got["refused"] != Withheld || got["other"] != Withheld || !got["got"].ready() {
				t.Fatalf("outcomes = %v", got)
			}
			slices.Sort(daemon.cancelled)
			if !slices.Equal(daemon.cancelled, []string{"job_other", "job_refused"}) {
				t.Fatalf("cancelled = %v", daemon.cancelled)
			}
			// The one miss is "got": this daemon has no PDF to verify.
			if report.Missed != 1 || report.AcquisitionMisses != 1 || len(report.Cancelled) != 2 {
				t.Fatalf("withheld papers counted as failures, or not named: %+v", report)
			}
			if s := report.StopRule.Stopped; s == nil || s.Reason != kind || s.Key != "refused" {
				t.Fatalf("stop = %+v", s)
			}
			var text strings.Builder
			if err := report.Render(&text); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text.String(), "STOPPED EARLY      "+string(kind)+" for refused at www.example.org") ||
				!strings.Contains(text.String(), "withheld           2 of 3") {
				t.Fatalf("report hides the stop:\n%s", text.String())
			}
		})
	}
}

func TestAnOpenCheckHoldsOnlyItsPublisher(t *testing.T) {
	// 10.1002, 10.1111 and 10.1598 are one publisher's site.
	cohort := cohortOf(doiWork("walled", "10.1002/a"), doiWork("sibling", "10.1111/b"),
		doiWork("legacy", "10.1598/c"), doiWork("other", "10.1016/d"))
	now := time.Now()
	wall := StopSignal{JobID: "job_walled", Kind: signalChallenge, At: now.Add(-challengeLimit)}
	again := StopSignal{JobID: "job_walled", Kind: signalChallenge, At: now}
	cleared := StopSignal{JobID: "job_walled", Kind: signalCleared, At: now}
	young := StopSignal{JobID: "job_walled", Kind: signalChallenge, At: now.Add(time.Minute - challengeLimit)}
	for _, tc := range []struct {
		name    string
		signals []StopSignal
		held    bool
	}{
		{"past the limit", []StopSignal{wall}, true},
		{"a repeat does not restart the wait", []StopSignal{wall, again}, true},
		{"cleared", []StopSignal{wall, cleared}, false},
		{"cleared, then a new check", []StopSignal{wall, cleared, again}, false},
		{"within the limit", []StopSignal{young}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := newFakeDaemon()
			parked := detail(job.StateAwaitingHuman, "", job.HumanAction{Kind: "openurl_handoff", Status: "open"})
			for _, key := range []string{"walled", "sibling", "legacy", "other"} {
				daemon.states["job_"+key] = []api.JobDetailV3{parked}
			}
			report, err := stopRun(t, daemon, afterSubmitting(daemon, 4, tc.signals...), cohort, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := outcomes(report)
			if got["other"] != HumanBoundary || slices.Contains(daemon.cancelled, "job_other") {
				t.Fatalf("another publisher was held: %v, cancelled %v", got, daemon.cancelled)
			}
			if !tc.held {
				if len(daemon.cancelled) != 0 || len(report.StopRule.Held) != 0 {
					t.Fatalf("held without cause: cancelled %v, %+v", daemon.cancelled, report.StopRule)
				}
				return
			}
			if got["sibling"] != Withheld || got["legacy"] != Withheld || len(daemon.cancelled) != 3 {
				t.Fatalf("outcomes = %v, cancelled %v", got, daemon.cancelled)
			}
			if len(report.StopRule.Held) != 1 || report.StopRule.Held[0].Key != "walled" {
				t.Fatalf("held = %+v", report.StopRule.Held)
			}
		})
	}
}

// The paper that met the check has a real result. A park that the run already
// recorded keeps its outcome, but its live job must still end.
func TestAnOpenCheckKeepsItsOwnResultAndEndsParkedSiblings(t *testing.T) {
	now := time.Now()
	daemon := newFakeDaemon()
	parked := detail(job.StateAwaitingHuman, "", job.HumanAction{Kind: "openurl_handoff", Status: "open"})
	daemon.states["job_walled"] = []api.JobDetailV3{parked}
	daemon.states["job_sibling"] = []api.JobDetailV3{parked}
	daemon.states["job_busy"] = []api.JobDetailV3{detail(job.StateFetching, "")}
	rule := &stopRule{reader: signals(StopSignal{JobID: "job_walled", Kind: signalChallenge, At: now.Add(-challengeLimit)}), lastRead: now}
	opts := Options{Caller: daemon}
	row := func(key, doi string, outcome Outcome) *Result {
		return &Result{Key: key, Request: "doi:" + doi, JobID: "job_" + key, CreatedByRun: true, Outcome: outcome, submittedAt: now}
	}
	walled, sibling, busy := row("walled", "10.1002/a", ""), row("sibling", "10.1111/b", HumanBoundary), row("busy", "10.1016/c", "")
	walled.parkedSince = now
	rows := []*Result{walled, sibling, busy}
	rule.check(context.Background(), opts, rows)
	for row, want := range map[*Result]bool{walled: true, sibling: true, busy: false} {
		if done, waiting := rule.withhold(context.Background(), opts, row); done != want || waiting {
			t.Fatalf("%s: done %v, waiting %v", row.Key, done, waiting)
		}
	}
	slices.Sort(daemon.cancelled)
	if walled.Outcome != HumanBoundary || walled.StopDetail != "stop rule: security check still open" {
		t.Fatalf("walled = %q %q", walled.Outcome, walled.StopDetail)
	}
	if sibling.Outcome != HumanBoundary || !slices.Equal(daemon.cancelled, []string{"job_sibling", "job_walled"}) {
		t.Fatalf("sibling = %q, cancelled = %v", sibling.Outcome, daemon.cancelled)
	}
}

// A cancellation can lose the race with the paper, or fail for a moment.
func TestWithholdKeepsAPaperAndRetriesACancellation(t *testing.T) {
	daemon := newFakeDaemon()
	daemon.states["job_late"] = []api.JobDetailV3{detail(job.StateReady, "")}
	daemon.states["job_busy"] = []api.JobDetailV3{detail(job.StateFetching, "")}
	daemon.refuseCancel = true
	reader := signals(StopSignal{JobID: "job_busy", Kind: signalRefused, At: time.Now()})
	polls := 0
	report, err := stopRun(t, daemon, reader, cohortOf(doiWork("late", "10.1002/a"), doiWork("busy", "10.1016/b")), func(o *Options) {
		o.Now = func() time.Time {
			if polls++; polls > 20 {
				daemon.refuseCancel = false
			}
			return time.Now()
		}
	})
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v", err)
	}
	got := outcomes(report)
	if !got["late"].ready() || got["busy"] != Withheld {
		t.Fatalf("outcomes = %v", got)
	}
	for _, row := range report.Results {
		if row.CleanupNote != "" {
			t.Fatalf("%s keeps a stale note: %s", row.Key, row.CleanupNote)
		}
	}
}

func TestUnreadableSignalsStopTheRunOnlyAfterTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		step time.Duration
		stop bool
	}{{"brief", time.Millisecond, false}, {"lasting", signalsLimit, true}} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := newFakeDaemon()
			daemon.states["job_a"] = []api.JobDetailV3{detail(job.StateFetching, ""), detail(job.StateReady, "")}
			clock := time.Now()
			reader := signalFunc(func() ([]StopSignal, error) { return nil, errors.New("locked") })
			report, err := stopRun(t, daemon, reader, cohortOf(doiWork("a", "10.1002/a")), func(o *Options) {
				o.PerWorkBudget = time.Hour
				o.Now = func() time.Time { clock = clock.Add(tc.step); return clock }
			})
			if errors.Is(err, ErrStopped) != tc.stop || (report.StopRule.Stopped != nil) != tc.stop {
				t.Fatalf("err = %v, stop = %+v", err, report.StopRule.Stopped)
			}
		})
	}
}

func TestStoreInspectorReadsStopSignals(t *testing.T) {
	ids := map[string]string{}
	dataDir := seedStore(t, func(ctx context.Context, js *job.Store) {
		for _, name := range []string{"refused", "walled", "solved", "landing", "limited", "forbidden", "foreign"} {
			ids[name] = createInspectorJob(t, ctx, js, "wr-stop-"+name, job.Attribution{}, false)
		}
		event := func(name, kind string, detail map[string]any) {
			if err := js.RecordEvent(ctx, ids[name], kind, detail); err != nil {
				t.Fatal(err)
			}
		}
		event("refused", "browser.provider_outcome", map[string]any{"outcome": "ui_changed"})
		event("refused", "browser.provider_outcome", map[string]any{"outcome": "rate_limited", "host": "www.example.org"})
		event("walled", "browser.error", map[string]any{"code": "challenge_blocked"})
		event("walled", "browser.error", map[string]any{"code": "download_failed"})
		event("solved", "browser.error", map[string]any{"code": "challenge_blocked"})
		event("solved", job.ChallengeClearedEvent, nil)
		event("landing", "job.landing_read", map[string]any{"retryable": true, "http_status": 503, "host": "www.example.net"})
		event("landing", "job.landing_read", map[string]any{"retryable": true, "http_status": 429, "host": "www.example.com"})
		event("foreign", "browser.provider_outcome", map[string]any{"outcome": "rate_limited"})
		fetch := func(name, stage string, status int, detail string) {
			attempt, err := js.StartAttempt(ctx, ids[name], 0, stage, "unpaywall")
			if err == nil {
				err = js.FinishAttempt(ctx, attempt, "invalid", status, detail)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		fetch("limited", "fetch", 429, "*fetch.Error(http-429) host=doi.org final=pdf.Example.org")
		fetch("limited", "resolve", 429, "a metadata service, not a publisher")
		for range 2 {
			fetch("forbidden", "fetch", 403, "*fetch.Error(challenge) host=www.example.net final=www.example.net")
		}
	})
	inspector := openInspector(t, dataDir)
	var mine []string
	var rows []*Result
	for name, id := range ids {
		if name != "foreign" {
			mine = append(mine, id)
			rows = append(rows, &Result{Key: name, JobID: id})
		}
	}
	got, err := inspector.StopSignals(t.Context(), mine)
	if err != nil {
		t.Fatal(err)
	}
	want := []StopSignal{
		{JobID: ids["refused"], Kind: signalRefused, Host: "www.example.org"},
		{JobID: ids["walled"], Kind: signalChallenge},
		{JobID: ids["solved"], Kind: signalChallenge},
		{JobID: ids["solved"], Kind: signalCleared},
		{JobID: ids["landing"], Kind: signalHTTP429, Host: "www.example.com"},
		{JobID: ids["limited"], Kind: signalHTTP429, Host: "pdf.example.org"},
	}
	for i := range got {
		if got[i].At.IsZero() {
			t.Errorf("signal %d has no time", i)
		}
		got[i].At = time.Time{}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("signals = %+v\nwant %+v", got, want)
	}
	refusals, err := inspector.directRefusals(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refusals, []DirectRefusal{
		{Host: "www.example.net", Status: 403, Requests: 2, Papers: 1},
		{Host: "pdf.example.org", Status: 429, Requests: 1, Papers: 1},
	}) {
		t.Fatalf("direct refusals = %+v", refusals)
	}
}

// The daemon can commit a cancellation whose reply is lost, and the work's
// budget can end meanwhile. Neither may turn the stop into a papio failure.
func TestAnUnconfirmedCancellationOutlivesTheBudget(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		daemon := newFakeDaemon()
		daemon.states["job_busy"] = []api.JobDetailV3{detail(job.StateFetching, "")}
		daemon.refuseCancel = true
		clock, polls := time.Now(), 0
		reader := signals(StopSignal{JobID: "job_busy", Kind: signalRefused, At: clock})
		report, err := stopRun(t, daemon, reader, cohortOf(doiWork("busy", "10.1016/b")), func(o *Options) {
			o.PerWorkBudget = time.Second
			o.Now = func() time.Time {
				if polls++; confirmed && polls == 10 {
					daemon.states["job_busy"] = []api.JobDetailV3{detail(job.StateCancelled, "")}
				}
				clock = clock.Add(time.Second)
				return clock
			}
		})
		row := report.Results[0]
		if !errors.Is(err, ErrStopped) || row.Outcome != Withheld || row.CleanedUp != confirmed || (row.CleanupNote == "") != confirmed {
			t.Fatalf("confirmed %v: err %v, row %+v", confirmed, err, row)
		}
	}
}

func TestARefusalDuringSubmissionStopsTheRest(t *testing.T) {
	daemon := newFakeDaemon()
	daemon.states["job_first"] = []api.JobDetailV3{detail(job.StateFetching, "")}
	reader := signalFunc(func() ([]StopSignal, error) {
		if len(daemon.submitted) == 0 {
			return nil, nil
		}
		return []StopSignal{{JobID: "job_first", Kind: signalHTTP429, At: time.Now()}}, nil
	})
	report, err := stopRun(t, daemon, reader, cohortOf(doiWork("first", "10.1016/a"), doiWork("second", "10.1002/b")), nil)
	if !errors.Is(err, ErrStopped) || !slices.Equal(daemon.submitted, []string{"job_first"}) {
		t.Fatalf("err = %v, submitted = %v", err, daemon.submitted)
	}
	if got := outcomes(report); got["first"] != Withheld || got["second"] != Withheld || report.Results[1].JobID != "" {
		t.Fatalf("results = %+v", report.Results)
	}
}

// The last pass settles the only paper before its signal is readable.
func TestASignalInTheLastPassIsNotLost(t *testing.T) {
	daemon := newFakeDaemon()
	daemon.states["job_a"] = []api.JobDetailV3{detail(job.StateUnavailable, "no legal candidates")}
	reader := signalFunc(func() ([]StopSignal, error) {
		if daemon.polls["job_a"] == 0 {
			return nil, nil
		}
		return []StopSignal{{JobID: "job_a", Kind: signalHTTP429, At: time.Now()}}, nil
	})
	report, err := stopRun(t, daemon, reader, cohortOf(doiWork("a", "10.1016/a")), nil)
	if !errors.Is(err, ErrStopped) || report.StopRule.Stopped == nil || report.Results[0].Outcome != Unavailable {
		t.Fatalf("err = %v, report = %+v", err, report.Results)
	}
}

func TestAPaperThatBeatsTheCancellationAfterAParkIsReported(t *testing.T) {
	daemon := newFakeDaemon()
	daemon.states["job_a"] = []api.JobDetailV3{detail(job.StateReady, "")}
	rule := &stopRule{report: StopReport{Stopped: &StopEvent{Reason: signalHTTP429}}}
	row := &Result{Key: "a", JobID: "job_a", CreatedByRun: true, Outcome: HumanBoundary}
	done, waiting := rule.withhold(context.Background(), Options{Caller: daemon}, row)
	if !done || waiting || !row.LateCompletion || row.Outcome != HumanBoundary || len(daemon.cancelled) != 0 {
		t.Fatalf("done %v, waiting %v, row %+v", done, waiting, row)
	}
}
