// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"papio/internal/bench"
	"papio/internal/job"
)

func historical(t *testing.T, id, day string, rows ...Result) HistoricalRun {
	t.Helper()
	at := "2026-01-" + day + "T00:00:00Z"
	for i := range rows {
		rows[i].Verdict = rows[i].ExpectedVerdict()
	}
	data, err := json.Marshal(Report{RunID: id, CohortID: "test", StartedAt: at, FinishedAt: at, Measured: len(rows), Results: rows, WrongAccepts: 999})
	if err != nil {
		t.Fatal(err)
	}
	h, err := DecodeHistory(data)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestReplayStopsAndCosts(t *testing.T) {
	r := Result{Key: "a", Request: "a", Expected: bench.AutonomousReady, Outcome: HumanBoundary, JobID: "j1", StopDetail: "sign_in", PermissionError: "provider_permission_missing", BrowserQueue: queueProgress{Offers: 1, Reoffers: 4, QueuedAccepts: 2, QueuedOnly: true, AuthPending: 2}, AuthReturns: 1}
	first := historical(t, "z", "01", r)
	r.JobID = "j2"
	r.Outcome = TimedOut
	r.FinalState = "resolving"
	r.StopDetail = ""
	r.PermissionError = ""
	r.BrowserQueue = queueProgress{DrivingAccepts: 1, ModelRequests: 3, ModelDecisions: 1, DownloadStarts: 2, DownloadCompletions: 1}
	r.SpentUSD = 0.15
	second := historical(t, "y", "02", r)
	r.JobID = "j3"
	r.Outcome = AutonomousReady
	r.FinalState = "ready"
	r.VerifiedFullText = true
	r.ArtifactSHA256 = strings.Repeat("a", 64)
	r.Audit = &PDFAudit{Bytes: AuditIntact, Identity: AuditMatch}
	r.BrowserQueue = queueProgress{ModelRequests: 2, ModelDecisions: 2}
	r.SpentUSD = 0.25
	other := Result{Key: "b", Request: "b", JobID: "j4", Outcome: Failed, Expected: bench.AutonomousReady, BrowserQueue: queueProgress{Offers: 2, ModelRequests: 4}}
	third := historical(t, "x", "03", r, other)
	r.Cached = true
	r.JobID = "j5"
	r.SpentUSD = 0
	r.BrowserQueue = queueProgress{}
	last := historical(t, "w", "04", r)
	h, err := ReplayHistory([]HistoricalRun{last, second, third, first}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := h.Timeline[0].Stops[0]
	b := h.Timeline[1].Stops[0]
	c := h.Timeline[2]
	if a.Reason != "sign_in" || a.Permission == "" || !slices.Contains(a.Gaps, "queued_not_driving") || !slices.Contains(a.Gaps, "more_auth_waits_than_returns") || a.Queue.DrivingAccepts != 0 {
		t.Fatalf("queue: %+v", a)
	}
	for _, gap := range []string{"requests_without_decision", "downloads_without_completion", "download_without_ready"} {
		if !slices.Contains(b.Gaps, gap) {
			t.Fatalf("missing %s: %+v", gap, b)
		}
	}
	if !slices.Contains(c.Stops[1].Gaps, "offer_without_accept") || c.WrongAccepts != 0 || c.Efficiency.FreshMatches != 1 || *c.Efficiency.RequestsPerMatch != 6 || h.Timeline[1].Efficiency.RequestsPerMatch != nil || !slices.Equal(h.NoFreshMatch, []string{"b"}) {
		t.Fatal(h)
	}
	u := h.Preview(bench.Cohort{Works: []bench.Work{{Key: "a"}, {Key: "c"}}})
	if u.Samples != 1 || u.Spend != 0.25 || u.Requests != 2 || !slices.Equal(u.Unknown, []string{"c"}) {
		t.Fatal(u)
	}
}

func TestReplayDistinguishesModelChoiceFromWinningFile(t *testing.T) {
	base := Result{Request: "citation", Expected: bench.ReadyAfterHumanBoundary, Outcome: AssistedReady,
		VerifiedFullText: true, ArtifactSHA256: strings.Repeat("b", 64), Producer: "agent",
		Audit: &PDFAudit{Bytes: AuditIntact, Identity: AuditMatch}, Interventions: []job.Intervention{},
		BrowserQueue: queueProgress{ModelRequests: 2, ModelDecisions: 2}}
	rows := []Result{base, base, base, base, base, base, base}
	for i, key := range []string{"agent", "unknown", "legacy", "sign_in", "unproven", "cached", "corrected"} {
		rows[i].Key, rows[i].JobID = key, "job-"+key
	}
	rows[1].Producer = "unknown"
	rows[2].Interventions = nil
	rows[3].AuthReturns = 1
	rows[4].Audit = &PDFAudit{Bytes: AuditIntact, Identity: AuditInconclusive}
	rows[5].Cached = true
	rows[6].Producer, rows[6].CorrectedJobID = "adapter", "replacement"
	rows[6].PredecessorUsage = &modelUsage{Requests: 1, Decisions: 1}
	rows[6].BrowserQueue = queueProgress{}
	rows[6].Interventions = []job.Intervention{job.InterventionReview}
	replay, err := ReplayHistory([]HistoricalRun{historical(t, "one", "01", rows...)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := replay.Timeline[0]
	if u := s.Efficiency; u.Decisions != 13 || u.DecisionWorks != 7 || u.WithoutHistory != 7 || u.FreshMatches != 5 || u.AgentMatches != 3 || u.NoHelpSeen != 1 {
		t.Fatalf("model or producer credit: %+v", u)
	}
	for i, o := range s.Stops {
		if o.NoHelpSeen != (i == 0) || o.FreshMatch != (i != 4 && i != 5) || o.Grade == "fresh_autonomous_verified" {
			t.Fatalf("action record and evidence diverged: %+v", o)
		}
	}
}

func TestReplayReconciledSkipConfirmsJobWithoutMeasuringIt(t *testing.T) {
	first := historical(t, "first", "01", Result{Key: "a", Request: "a", Expected: bench.AutonomousReady, Outcome: SubmitAmbiguous})
	second, err := DecodeHistory([]byte(`{"run_id":"second","cohort_id":"test","started_at":"2026-01-02T00:00:00Z","finished_at":"2026-01-02T00:00:01Z","measured":0,"skipped":[{"key":"a","job_id":"recovered"},{"key":"b"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	h, err := ReplayHistory([]HistoricalRun{first, second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.NeverSubmitted, []string{"b"}) || !slices.Equal(h.NoFreshMatch, []string{"a"}) ||
		len(h.Timeline[1].Stops) != 0 || h.Timeline[1].Efficiency.Samples != 0 {
		t.Fatalf("recovered job counted as missing or measured: %+v", h)
	}
}

func TestReplayCorrectedWorkUsage(t *testing.T) {
	d := correctionDaemon("ready")
	request := cohortEvent("browser.agent_decision_requested", nil)
	decision := cohortEvent("browser.agent_decision_completed", map[string]any{"outcome": "decision"})
	stale := cohortEvent("browser.agent_decision_completed", map[string]any{"outcome": "stale"})
	original := &d.states["job_original"][0]
	original.Events = append([]map[string]any{request, stale, request, decision}, original.Events...)
	child := &d.states["job_child"][0]
	child.Events = append(child.Events, request, decision)
	row := runWith(t, d, cohortOf(work("original", bench.ReadyAfterHumanBoundary)), nil).Results[0]
	row.VerifiedFullText = true
	row.ArtifactSHA256 = strings.Repeat("a", 64)
	row.Audit = &PDFAudit{Bytes: AuditIntact, Identity: AuditMatch}
	h, err := ReplayHistory([]HistoricalRun{historical(t, "one", "01", row)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []Usage{h.Timeline[0].Efficiency, h.Preview(panelFixture("original"))} {
		if u.Spend != 3 || u.Requests != 3 || u.Decisions != 2 || u.RequestsPerMatch == nil || *u.RequestsPerMatch != 3 {
			t.Fatalf("incorrect usage for corrected work: %+v", u)
		}
	}
	if q := h.Timeline[0].Stops[0].Queue; q.ModelRequests != 1 || q.ModelDecisions != 1 {
		t.Fatalf("original job contaminated replacement queue: %+v", q)
	}
	row.PredecessorUsage = nil
	h, err = ReplayHistory([]HistoricalRun{historical(t, "old", "02", row)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []Usage{h.Timeline[0].Efficiency, h.Preview(panelFixture("original"))} {
		if u.Samples != 0 || !slices.Equal(u.Unknown, []string{"original"}) || u.RequestsPerMatch != nil {
			t.Fatalf("legacy report understated usage: %+v", u)
		}
	}
}

func TestReplayInterruptedPollDoesNotReplaceMeasuredUsage(t *testing.T) {
	r := Result{Key: "a", Request: "a", Expected: bench.AutonomousReady, Outcome: TimedOut,
		JobID: "first", FinalState: "resolving", SpentUSD: 0.25, BrowserQueue: queueProgress{ModelRequests: 2}}
	first := historical(t, "first", "01", r)
	r.JobID, r.FinalState, r.SpentUSD, r.BrowserQueue = "second", "", 0, queueProgress{}
	r.StopDetail = "run cancelled before this job settled"
	h, err := ReplayHistory([]HistoricalRun{first, historical(t, "second", "02", r)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if u := h.Timeline[1].Efficiency; u.Samples != 0 || !slices.Equal(u.Unknown, []string{"a"}) {
		t.Fatalf("treated a missing poll as free: %+v", u)
	}
	if u := h.Preview(panelFixture("a")); u.Spend != 0.25 || u.Requests != 2 {
		t.Fatalf("lost earlier usage: %+v", u)
	}
}

func TestReplayMeasuresAcrossRuns(t *testing.T) {
	r := metricRow("a", "doi:10.5555/one", "j1", AutonomousReady)
	r.VerifiedFullText, r.ArtifactSHA256 = true, strings.Repeat("a", 64)
	r.Audit = &PDFAudit{Bytes: AuditIntact, Identity: AuditMatch}
	r.Measurement = &Measurement{StageMS: map[string]int64{"driving": 40}, Actions: map[string]int{"manual_supply": 1}}
	first := historical(t, "one", "01", r)
	// A later run reuses the PDF, and its report predates measurements.
	r.JobID, r.Cached, r.Measurement = "j2", true, nil
	second := historical(t, "two", "02", r)
	first.Metrics = Metrics{Rows: 999}
	h, err := ReplayHistory([]HistoricalRun{second, first}, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct{ Metrics Metrics }
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	want := Metrics{Rows: 2, RequestedWorks: 1, RepeatedRows: 1, VerifiedRows: 2, VerifiedWorks: 1, ExactPDFs: 1,
		FreshAuditedWorks: 1, MeasuredRows: 1, UnmeasuredRows: 1,
		Stages:  []StageTotal{{Stage: "driving", Jobs: 1, TotalMS: 40}},
		Actions: []ActionTotal{{Action: "manual_supply", Jobs: 1, Count: 1}}}
	if !reflect.DeepEqual(decoded.Metrics, want) {
		t.Fatalf("got %+v, want %+v", decoded.Metrics, want)
	}
}

func TestReplayCannotCreditAnUnconfirmedJob(t *testing.T) {
	r := Result{Key: "a", Request: "a", Expected: bench.AutonomousReady, Outcome: AutonomousReady,
		VerifiedFullText: true, ArtifactSHA256: strings.Repeat("a", 64), Audit: &PDFAudit{Bytes: AuditIntact, Identity: AuditMatch}}
	h, err := ReplayHistory([]HistoricalRun{historical(t, "one", "01", r)}, nil)
	if err != nil || !slices.Equal(h.NoFreshMatch, []string{"a"}) || !slices.Equal(h.NeverSubmitted, []string{"a"}) {
		t.Fatal(h, err)
	}
}

func TestReplayAuditAndLateControls(t *testing.T) {
	r := Result{Key: "a", Request: "a", Expected: bench.AutonomousReady, Outcome: AutonomousReady, JobID: "j1", VerifiedFullText: true, ArtifactSHA256: strings.Repeat("b", 64), Audit: &PDFAudit{Bytes: AuditIntact, Identity: AuditMismatch}}
	late := r
	late.Key = "b"
	late.Expected = bench.HonestUnavailable
	late.Outcome = TimedOut
	late.LateCompletion = true
	late.Audit = nil
	late.JobID = "j2"
	h, err := ReplayHistory([]HistoricalRun{historical(t, "one", "01", r, late)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := h.Timeline[0]
	if s.WrongAccepts != 1 || s.Efficiency.FreshMatches != 0 || !slices.Contains(s.Stops[0].Gaps, "audit_mismatch") || !slices.Contains(s.Stops[1].Gaps, "late_completion") || !slices.Contains(s.Stops[1].Gaps, "missing_audit") {
		t.Fatal(s)
	}
}

func TestReplayLegacyAndInvalid(t *testing.T) {
	const data = `{"run_id":"one","cohort_id":"test","started_at":"2026-01-01T12:00:00Z","finished_at":"2026-01-01T12:01:00Z","measured":1,"results":[{"job_id":"j","key":"a","request":"a","outcome":"failed","expected_class":"autonomous_ready","verdict":"missed"}]}`
	r, err := DecodeHistory([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	h, err := ReplayHistory([]HistoricalRun{r}, nil)
	if err != nil || !slices.Equal(h.Timeline[0].Efficiency.Unknown, []string{"a"}) {
		t.Fatal(h, err)
	}
	for old, replacement := range map[string]string{"missed": "met", "failed": "future", "12:01": "11:00", `"measured":1`: `"measured":2`} {
		if _, err := DecodeHistory([]byte(strings.Replace(data, old, replacement, 1))); err == nil {
			t.Fatal(old)
		}
	}
	if _, err := ReplayHistory([]HistoricalRun{r, r}, nil); err == nil {
		t.Fatal("duplicate run")
	}
	changed := r.Results[0]
	changed.Request = "different"
	if _, err := ReplayHistory([]HistoricalRun{r, historical(t, "two", "02", changed)}, nil); err == nil {
		t.Fatal("different identity")
	}
}
