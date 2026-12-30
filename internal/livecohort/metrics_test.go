// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"papio/internal/bench"
	"papio/internal/job"
)

func metricRow(key, request, jobID string, outcome Outcome) Result {
	r := Result{Key: key, Request: request, JobID: jobID, Expected: bench.AutonomousReady, Outcome: outcome}
	r.Verdict = r.ExpectedVerdict()
	return r
}

func verifiedRow(key, request, jobID, digest string) Result {
	r := metricRow(key, request, jobID, AutonomousReady)
	r.VerifiedFullText, r.ArtifactSHA256 = true, strings.Repeat(digest, 64)
	r.Audit = &PDFAudit{Bytes: AuditIntact, Identity: AuditMatch}
	return r
}

// The two arms ask for five papers in six rows. A2 and B2 are one paper with
// one PDF. B1's PDF prints the DOI with one slash, but its request has two.
func sixRows() []Result {
	a1 := metricRow("a1", "doi:10.5555/closed", "job-a1", Unavailable)
	a1.Measurement = &Measurement{StageMS: map[string]int64{"driving": 100, "sign_in": 1000}, Actions: map[string]int{"handoff_open": 1}}
	a2 := verifiedRow("a2", "doi:10.5555/Shared", "job-a2", "a")
	a2.Measurement = &Measurement{StageMS: map[string]int64{"driving": 20, "validation": 5}}
	a3 := metricRow("a3", "doi:10.5555/churn", "job-a3", HumanBoundary)
	a3.Measurement = &Measurement{StageMS: map[string]int64{"driving": 5000}, Partial: true}
	b1 := metricRow("b1", "doi:10.5555//slash", "job-b1", IdentityReview)
	b1.Measurement = &Measurement{StageMS: map[string]int64{"review": 0}, Actions: map[string]int{"handoff_open": 2}}
	b2 := verifiedRow("b2", "doi:10.5555/shared", "job-b2", "a")
	b2.Measurement = &Measurement{StageMS: map[string]int64{"driving": 30, "validation": 5}}
	b3 := metricRow("b3", "doi:10.5555/library", "job-b3", HumanBoundary)
	return []Result{a1, a2, a3, b1, b2, b3}
}

func TestMeasureSixRowTrial(t *testing.T) {
	rows := sixRows()
	want := Metrics{
		Rows: 6, RequestedWorks: 5, RepeatedRows: 1,
		VerifiedRows: 2, VerifiedWorks: 1, ExactPDFs: 1, FreshAuditedWorks: 1,
		HumanBoundaryRows: 3, MeasuredRows: 5, PartialRows: 1, UnmeasuredRows: 1,
		Stages:  []StageTotal{{"driving", 4, 5150}, {"review", 1, 0}, {"sign_in", 1, 1000}, {"validation", 2, 10}},
		Actions: []ActionTotal{{"handoff_open", 2, 3}},
	}
	if got := Measure(rows); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	slices.Reverse(rows)
	if got := Measure(rows); !reflect.DeepEqual(got, want) {
		t.Fatalf("row order changed the metrics: %+v", got)
	}

	report := Report{Results: rows}
	report.summarize()
	if !reflect.DeepEqual(report.Metrics, want) {
		t.Fatalf("report metrics: %+v", report.Metrics)
	}
	var text bytes.Buffer
	if err := report.Render(&text); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"requested works    5 in 6 rows   repeated rows 1",
		"exact PDFs         1 in 2 verified rows",
		"partial 1, unknown 1",
		"handoff_open=3 in 2 jobs",
		"driving=5150ms in 4 jobs",
	} {
		if !strings.Contains(text.String(), line) {
			t.Errorf("missing %q in\n%s", line, text.String())
		}
	}
}

func TestMeasureSeparatesWorks(t *testing.T) {
	for _, tc := range []struct {
		name                string
		requests            []string
		works, unidentified int
	}{
		{"both slash spellings", []string{"doi:10.5555/x", "doi:10.5555//x"}, 2, 0},
		{"DOI case and URL form", []string{"doi:10.5555/X", "doi:https://doi.org/10.5555/x"}, 1, 0},
		{"arXiv versions", []string{"arxiv:2401.00001v1", "arxiv:2401.00001v2"}, 2, 0},
		{"arXiv DOI", []string{"arxiv:2401.00001", "doi:10.48550/arXiv.2401.00001"}, 1, 0},
		{"same digits, other scheme", []string{"pmid:12345", "doi:10.5555/12345"}, 2, 0},
		{"PMID zeros", []string{"pmid:0012345", "pmid:12345"}, 1, 0},
		{"equal titles", []string{"A synthetic title", "A synthetic title"}, 0, 2},
		{"invalid identifiers", []string{"doi:nonsense", "doi:nonsense", "pmid:none"}, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rows []Result
			for i, request := range tc.requests {
				// One key for all: a key never names a work across cohorts.
				rows = append(rows, verifiedRow("same", request, string(rune('a'+i)), "a"))
			}
			m := Measure(rows)
			if m.RequestedWorks != tc.works || m.VerifiedWorks != tc.works || m.UnidentifiedRows != tc.unidentified ||
				m.VerifiedUnidentifiedRows != tc.unidentified || m.RepeatedRows != len(rows)-tc.works-tc.unidentified || m.ExactPDFs != 1 {
				t.Fatalf("%+v", m)
			}
		})
	}
}

func TestMeasureEvidence(t *testing.T) {
	const doi = "doi:10.5555/x"
	for _, tc := range []struct {
		name   string
		change func(*Result)
		want   Metrics
	}{
		{"fresh", func(*Result) {}, Metrics{VerifiedRows: 1, VerifiedWorks: 1, ExactPDFs: 1, FreshAuditedWorks: 1}},
		{"cached", func(r *Result) { r.Cached = true }, Metrics{VerifiedRows: 1, VerifiedWorks: 1, ExactPDFs: 1, CachedOnlyWorks: 1}},
		{"no audit", func(r *Result) { r.Audit = nil }, Metrics{VerifiedRows: 1, VerifiedWorks: 1, ExactPDFs: 1, UnauditedRows: 1}},
		{"inconclusive audit", func(r *Result) { r.Audit.Identity = AuditInconclusive }, Metrics{VerifiedRows: 1, VerifiedWorks: 1, ExactPDFs: 1, UnauditedRows: 1}},
		{"audit mismatch", func(r *Result) { r.Audit.Identity = AuditMismatch }, Metrics{ContradictedRows: 1}},
		{"corrupt bytes", func(r *Result) { r.Audit.Bytes = AuditCorrupt }, Metrics{ContradictedRows: 1}},
		{"wrong accept", func(r *Result) { r.Verdict = VerdictWrongAccept }, Metrics{ContradictedRows: 1}},
		{"not verified", func(r *Result) { r.VerifiedFullText = false }, Metrics{UnverifiedReadyRows: 1}},
		{"invalid digest", func(r *Result) { r.ArtifactSHA256 = "abc" }, Metrics{UnverifiedReadyRows: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := verifiedRow("a", doi, "job", "a")
			tc.change(&r)
			tc.want.Rows, tc.want.RequestedWorks, tc.want.UnmeasuredRows = 1, 1, 1
			if got := Measure([]Result{r}); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}

	cached := verifiedRow("b", doi, "job-2", "a")
	cached.Cached = true
	other := verifiedRow("c", doi, "job-3", "b")
	m := Measure([]Result{cached, verifiedRow("a", doi, "job-1", "a"), other})
	if m.VerifiedWorks != 1 || m.ExactPDFs != 2 || m.FreshAuditedWorks != 1 || m.CachedOnlyWorks != 0 {
		t.Fatalf("a cache hit changed a fresh work: %+v", m)
	}
}

func TestMeasureCountsEachJobOnce(t *testing.T) {
	early := metricRow("a", "doi:10.5555/typo", "original", Unavailable)
	early.Measurement = &Measurement{StageMS: map[string]int64{"queue": 10}, Actions: map[string]int{"explicit_retry": 1}}
	corrected := verifiedRow("a", "doi:10.5555/typo", "original", "a")
	corrected.CorrectedJobID, corrected.CorrectedDOI = "replacement", "10.5555/right"
	corrected.Measurement = &Measurement{StageMS: map[string]int64{"queue": 15}, Actions: map[string]int{"explicit_retry": 1}}
	direct := verifiedRow("b", "doi:10.5555/right", "replacement", "a")
	direct.Measurement = &Measurement{StageMS: map[string]int64{"queue": 5}}
	m := Measure([]Result{early, corrected, direct})
	if m.RepeatedJobRows != 2 || m.RequestedWorks != 2 || m.VerifiedWorks != 1 || m.ExactPDFs != 1 ||
		!slices.Equal(m.Stages, []StageTotal{{"queue", 1, 15}}) || !slices.Equal(m.Actions, []ActionTotal{{"explicit_retry", 1, 1}}) {
		t.Fatalf("job counted twice: %+v", m)
	}

	// Without a job ID nothing shows that two rows are one observation.
	early.JobID = ""
	if m := Measure([]Result{early, early}); m.RepeatedJobRows != 0 || !slices.Equal(m.Stages, []StageTotal{{"queue", 2, 20}}) {
		t.Fatalf("merged unnamed jobs: %+v", m)
	}
}

// unattendedRow is a fresh audited row whose whole history records no help.
func unattendedRow(key, request, jobID, digest string) Result {
	r := verifiedRow(key, request, jobID, digest)
	r.Producer, r.Interventions = string(job.ProducerDaemonFetch), []job.Intervention{}
	r.Measurement, r.EarlierUsage = &Measurement{StageMS: map[string]int64{"fetch": 5}}, &modelUsage{}
	return r
}

func TestSummarizeDelivery(t *testing.T) {
	const doi = "doi:10.5555/x"
	for _, tc := range []struct {
		name   string
		change func(*Result)
		want   OutcomeSummary
	}{
		{"receipt", func(r *Result) { r.ImportStatus, r.ZoteroReceipt = "applied", true }, OutcomeSummary{UnattendedWorks: 1, ZoteroDeliveredWorks: 1}},
		{"duplicate", func(r *Result) { r.ImportStatus = "duplicate" }, OutcomeSummary{UnattendedWorks: 1, ZoteroUnconfirmedWorks: 1}},
		{"import error", func(r *Result) { r.ImportStatus = "error" }, OutcomeSummary{UnattendedWorks: 1, ZoteroUnconfirmedWorks: 1}},
		{"import pending", func(r *Result) { r.ImportStatus = "pending" }, OutcomeSummary{UnattendedWorks: 1, ZoteroUnknownWorks: 1}},
		{"import off", func(r *Result) { r.AutoImport, r.ImportStatus = false, "opt_out" }, OutcomeSummary{UnattendedWorks: 1, ZoteroUnknownWorks: 1}},
		{"action record without a command", func(r *Result) { r.Outcome = AssistedReady }, OutcomeSummary{UnattendedWorks: 1, ZoteroUnknownWorks: 1}},
		{"command", func(r *Result) { r.Measurement.Actions = map[string]int{"handoff_open": 1} }, OutcomeSummary{HelpedWorks: 1}},
		{"sign-in return", func(r *Result) { r.AuthReturns = 1 }, OutcomeSummary{HelpedWorks: 1}},
		{"earlier sign-in", func(r *Result) { r.Measurement.StageMS["sign_in"] = 9 }, OutcomeSummary{AttendanceUnknownWorks: 1}},
		{"history gap", func(r *Result) { r.Measurement.Partial = true }, OutcomeSummary{AttendanceUnknownWorks: 1}},
		{"no history", func(r *Result) { r.Measurement = nil }, OutcomeSummary{AttendanceUnknownWorks: 1}},
		{"empty history", func(r *Result) { r.Measurement = &Measurement{} }, OutcomeSummary{AttendanceUnknownWorks: 1}},
		{"no producer record", func(r *Result) { r.Interventions = nil }, OutcomeSummary{AttendanceUnknownWorks: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := unattendedRow("a", doi, "job", "a")
			r.AutoImport = true
			tc.change(&r)
			s := Summarize([]Result{r})
			got := OutcomeSummary{
				UnattendedWorks: s.UnattendedWorks, HelpedWorks: s.HelpedWorks, AttendanceUnknownWorks: s.AttendanceUnknownWorks,
				ZoteroDeliveredWorks: s.ZoteroDeliveredWorks, ZoteroUnconfirmedWorks: s.ZoteroUnconfirmedWorks, ZoteroUnknownWorks: s.ZoteroUnknownWorks,
			}
			if s.FreshAuditedWorks != 1 || got != tc.want {
				t.Fatalf("got %+v\nwant %+v", s, tc.want)
			}
		})
	}
}

func TestSummarizeCountsOnce(t *testing.T) {
	// One paper in two jobs: the second is delivered.
	first := unattendedRow("a", "doi:10.5555/x", "job-1", "a")
	first.ElapsedSeconds, first.BrowserQueue.ModelDecisions = 10, 1
	first.EarlierUsage = &modelUsage{Requests: 2, Decisions: 2}
	second := unattendedRow("b", "doi:10.5555/X", "job-2", "a")
	second.ElapsedSeconds, second.AutoImport, second.ZoteroReceipt, second.ImportStatus = 20, true, true, "applied"

	// One job before and after its correction, and once by the corrected DOI.
	early := metricRow("c", "doi:10.5555/typo", "original", Unavailable)
	early.ElapsedSeconds, early.BrowserQueue.ModelDecisions, early.EarlierUsage = 30, 3, &modelUsage{}
	early.Measurement = &Measurement{StageMS: map[string]int64{"waiting": 1, "driving": 1}, Actions: map[string]int{"explicit_retry": 1}}
	corrected := verifiedRow("c", "doi:10.5555/typo", "original", "b")
	corrected.CorrectedJobID, corrected.CorrectedDOI = "replacement", "10.5555/right"
	corrected.ElapsedSeconds, corrected.EarlierUsage, corrected.PredecessorUsage = 40, &modelUsage{}, &modelUsage{Requests: 3, Decisions: 3}
	corrected.Measurement = &Measurement{StageMS: map[string]int64{"driving": 1}, Actions: map[string]int{"explicit_retry": 1}}
	direct := verifiedRow("d", "doi:10.5555/right", "replacement", "b")

	// A failed work still costs decisions, and its history is unknown.
	stopped := metricRow("e", "doi:10.5555/slow", "job-3", TimedOut)
	stopped.ElapsedSeconds, stopped.BrowserQueue.ModelDecisions = 900, 2
	// A title cannot be a distinct work, so its actions and decisions stay out.
	title := metricRow("f", "A synthetic title", "job-4", HumanBoundary)
	title.ElapsedSeconds, title.BrowserQueue.ModelDecisions = 50, 7
	title.Measurement = &Measurement{Actions: map[string]int{"handoff_open": 4}, Partial: true}
	interrupted := metricRow("g", "doi:10.5555/cut", "", TimedOut)

	rows := []Result{first, second, early, corrected, direct, stopped, title, interrupted}
	want := OutcomeSummary{
		// The direct row has no history, but the corrected row shows help.
		FreshAuditedWorks: 2, UnattendedWorks: 1, HelpedWorks: 1, ZoteroDeliveredWorks: 1,
		MeasuredWorks: 2, WorkActions: 1, ActionsPerWork: new(0.5),
		ElapsedJobs: 5, TimedOutJobs: 1, P50Seconds: new(int64(40)), P95Seconds: new(int64(900)),
		ModelDecisions: 8, DecisionsPerSuccess: new(4.0), NoDecisionHistoryJobs: 1,
		DrivenJobs: 1, WaitedUndrivenJobs: 1, NoBrowserJobs: 2, BrowserUnknownJobs: 1,
	}
	if got := Summarize(rows); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	slices.Reverse(rows)
	if got := Summarize(rows); !reflect.DeepEqual(got, want) {
		t.Fatalf("row order changed the summary: %+v", got)
	}

	report := Report{Results: rows}
	report.summarize()
	var text bytes.Buffer
	if err := report.Render(&text); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"unattended Zotero  delivered 1, unconfirmed 0, unknown 0",
		"actions per work   0.50",
		"p50=40 p95=900 in 5 jobs",
		"model decisions    at least 4.00 per fresh audited work",
		"waited without a drive 1, not required 2, unknown 1",
	} {
		if !strings.Contains(text.String(), line) {
			t.Errorf("missing %q in\n%s", line, text.String())
		}
	}
}

func TestSummarizeActionsNeedAHistory(t *testing.T) {
	history := func(jobID string, m *Measurement) Result {
		r := metricRow(jobID, "doi:10.5555/"+jobID, jobID, Unavailable)
		r.Measurement = m
		return r
	}
	whole := &Measurement{StageMS: map[string]int64{"fetch": 5}}
	acted := &Measurement{StageMS: map[string]int64{"driving": 5}, Actions: map[string]int{"handoff_open": 1}}
	cut := &Measurement{StageMS: map[string]int64{"driving": 5}, Partial: true}
	none := detail(job.StateUnavailable, "")
	none.Events = nil
	empty := measureJob(&none)
	again := history("again", nil)
	again.Request = "doi:10.5555/acted"
	lost := metricRow("lost", "doi:10.5555/acted", "", SubmitAmbiguous)
	for _, tc := range []struct {
		name                       string
		rows                       []Result
		measured, partial, actions int
		text                       string
	}{
		{"empty history", []Result{history("a", empty)}, 0, 0, 0, "n/a"},
		{"unknown labels", []Result{history("a", &Measurement{StageMS: map[string]int64{"later": 1}})}, 0, 0, 0, "n/a"},
		{"empty beside a full history", []Result{history("a", empty), history("acted", acted)}, 1, 0, 1, "1.00"},
		{"measured zero", []Result{history("a", whole)}, 1, 0, 0, "0.00"},
		{"partial zero", []Result{history("a", cut), history("b", whole)}, 2, 1, 0, "at least 0.00"},
		{"another job unread", []Result{history("acted", acted), again}, 1, 1, 1, "at least 1.00"},
		{"another job lost", []Result{history("acted", acted), lost}, 1, 1, 1, "at least 1.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Summarize(tc.rows)
			if s.MeasuredWorks != tc.measured || s.PartialWorks != tc.partial || s.WorkActions != tc.actions ||
				(s.ActionsPerWork == nil) != (tc.measured == 0) {
				t.Fatalf("%+v", s)
			}
			var text bytes.Buffer
			if err := s.Render(&text); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(text.String(), "actions per work   "+tc.text+"   ") {
				t.Fatalf("want %q in\n%s", tc.text, text.String())
			}
		})
	}
}

func TestSummarizeAmbiguousSubmissionHasNoHistory(t *testing.T) {
	lost := metricRow("lost", "doi:10.5555/lost", "", SubmitAmbiguous)
	refused := metricRow("refused", "doi:10.5555/refused", "", SubmitFailed)
	s := Summarize([]Result{unattendedRow("a", "doi:10.5555/x", "job", "a"), lost, refused})
	if s.NoDecisionHistoryJobs != 1 || s.ModelDecisions != 0 || s.ElapsedJobs != 1 || s.BrowserUnknownJobs != 0 {
		t.Fatalf("%+v", s)
	}
}

// The replacement's own row does not show what happened before the correction.
func TestSummarizeCorrectionNeedsBothHistories(t *testing.T) {
	corrected := unattendedRow("a", "doi:10.5555/typo", "original", "a")
	corrected.CorrectedJobID, corrected.CorrectedDOI = "replacement", "10.5555/right"
	corrected.Measurement.Partial = true
	direct := unattendedRow("b", "doi:10.5555/right", "replacement", "a")
	s := Summarize([]Result{corrected, direct})
	if s.AttendanceUnknownWorks != 1 || s.UnattendedWorks != 0 || s.PartialWorks != 1 || s.NoDecisionHistoryJobs != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestSummarizeKeepsUntimedDrive(t *testing.T) {
	untimed := eventAt(0, "browser.provider_drive_epoch_started", nil)
	delete(untimed, "at")
	for name, after := range map[string][]map[string]any{
		"still open": nil,
		"stopped":    {outcomeAt(300, "ui_changed")},
	} {
		t.Run(name, func(t *testing.T) {
			d := detail(job.StateAwaitingHuman, "")
			d.Events = parkedHistory(append([]map[string]any{untimed}, after...)...)
			r := metricRow("a", "doi:10.5555/x", "job", HumanBoundary)
			r.observeBrowser(&d)
			ms, driven := r.Measurement.StageMS["driving"]
			if !driven || ms != 0 || !r.Measurement.Partial {
				t.Fatalf("measurement: %+v", r.Measurement)
			}
			if s := Summarize([]Result{r}); s.DrivenJobs != 1 || s.WaitedUndrivenJobs != 0 {
				t.Fatalf("%+v", s)
			}
		})
	}
}

func TestSummarizeSeparatesWrongFromInconclusive(t *testing.T) {
	row := func(jobID string, change func(*Result)) Result {
		r := verifiedRow(jobID, "doi:10.5555/"+jobID, jobID, "a")
		change(&r)
		return r
	}
	inconclusive := func(r *Result) { r.Audit.Identity = AuditInconclusive }
	s := Summarize([]Result{
		row("match", func(*Result) {}),
		row("mismatch", func(r *Result) { r.Audit.Identity = AuditMismatch }),
		// Both facts hold for this job; it must count once, as wrong.
		row("expectation", func(r *Result) { r.Audit.Identity, r.Verdict = AuditInconclusive, VerdictWrongAccept }),
		row("inconclusive", inconclusive), row("inconclusive", inconclusive),
		row("corrupt", func(r *Result) { r.Audit = &PDFAudit{Bytes: AuditCorrupt, Identity: AuditInconclusive} }),
		row("unaudited", func(r *Result) { r.Audit = nil }),
		metricRow("stopped", "doi:10.5555/stopped", "stopped", Unavailable),
	})
	if s.WrongAcceptJobs != 2 || s.InconclusiveAuditJobs != 2 || s.NotAuditedJobs != 1 || s.FreshAuditedWorks != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestSummarizeBrowserUse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Result)
		want   OutcomeSummary
	}{
		{"daemon fetch", func(*Result) {}, OutcomeSummary{NoBrowserJobs: 1}},
		{"queued only", func(r *Result) { r.BrowserQueue.QueuedAccepts = 1 }, OutcomeSummary{WaitedUndrivenJobs: 1}},
		{"parked", func(r *Result) { r.Measurement = &Measurement{StageMS: map[string]int64{"waiting": 0}, Partial: true} }, OutcomeSummary{WaitedUndrivenJobs: 1}},
		{"driven now", func(r *Result) { r.BrowserQueue.DrivingAccepts = 1 }, OutcomeSummary{DrivenJobs: 1}},
		{"driven in an earlier attempt", func(r *Result) { r.Measurement.StageMS["driving"], r.BrowserQueue.QueuedOnly = 0, true }, OutcomeSummary{DrivenJobs: 1}},
		{"history gap", func(r *Result) { r.Measurement.Partial = true }, OutcomeSummary{BrowserUnknownJobs: 1}},
		{"no history", func(r *Result) { r.Measurement = nil }, OutcomeSummary{BrowserUnknownJobs: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := metricRow("a", "doi:10.5555/x", "job", Unavailable)
			r.Measurement = &Measurement{StageMS: map[string]int64{"fetch": 5}}
			tc.change(&r)
			s := Summarize([]Result{r})
			got := OutcomeSummary{DrivenJobs: s.DrivenJobs, WaitedUndrivenJobs: s.WaitedUndrivenJobs, NoBrowserJobs: s.NoBrowserJobs, BrowserUnknownJobs: s.BrowserUnknownJobs}
			if got != tc.want {
				t.Fatalf("got %+v\nwant %+v", s, tc.want)
			}
		})
	}
	// Nothing submitted is no sample, not a zero.
	if s := Summarize([]Result{metricRow("a", "doi:10.5555/x", "", SubmitFailed)}); !reflect.DeepEqual(s, OutcomeSummary{}) {
		t.Fatalf("measured an absent job: %+v", s)
	}
}

func TestMeasureRejectsOpenLabels(t *testing.T) {
	r := metricRow("private-key", "Private title", "private-job", Failed)
	r.StopDetail = "private-stop"
	r.Measurement = &Measurement{
		StageMS: map[string]int64{"private-host.example": 7, "queue": -1, "fetch": 3},
		Actions: map[string]int{"private-person": 1, "review_accept": -1},
	}
	m := Measure([]Result{r})
	if m.PartialRows != 1 || !slices.Equal(m.Stages, []StageTotal{{"fetch", 1, 3}}) || m.Actions != nil {
		t.Fatalf("%+v", m)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if err := m.Render(&text); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(data)+text.String()), "private") {
		t.Fatalf("leaked a name: %s\n%s", data, text.String())
	}
}
