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
