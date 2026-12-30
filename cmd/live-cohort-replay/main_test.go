// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"papio/internal/bench"
	"papio/internal/livecohort"
)

func TestMetricsOnlyAcrossCohorts(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, r livecohort.Report) string {
		t.Helper()
		r.Measured = len(r.Results)
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	row := func(run, key, request string, outcome livecohort.Outcome, digest string) livecohort.Result {
		r := livecohort.Result{
			Key: key, Request: request, Expected: bench.AutonomousReady, Outcome: outcome,
			JobID: run + "-job-" + key, RequestID: run + "-req-" + key, CreatedByRun: true,
		}
		r.Verdict = r.ExpectedVerdict()
		if digest != "" {
			r.VerifiedFullText, r.ArtifactSHA256 = true, strings.Repeat(digest, 64)
			r.Audit = &livecohort.PDFAudit{Bytes: livecohort.AuditIntact, Identity: livecohort.AuditMatch}
		}
		return r
	}
	first := func() livecohort.Report {
		return livecohort.Report{
			RunID: "run-a", CohortID: "alpha", StartedAt: "2026-02-01T00:00:00Z", FinishedAt: "2026-02-01T01:00:00Z",
			Results: []livecohort.Result{
				row("a", "p1", "doi:10.5555/shared", livecohort.AutonomousReady, "a"),
				row("a", "k", "doi:10.5555/one", livecohort.AutonomousReady, "b"),
				row("a", "untitled", "A synthetic title", livecohort.Unavailable, ""),
			},
		}
	}
	second := func() livecohort.Report {
		return livecohort.Report{
			RunID: "run-b", CohortID: "beta", StartedAt: "2026-02-02T00:00:00Z", FinishedAt: "2026-02-02T01:00:00Z",
			Results: []livecohort.Result{
				row("b", "q9", "doi:10.5555/shared", livecohort.AutonomousReady, "a"),
				row("b", "k", "doi:10.5555/two", livecohort.HumanBoundary, ""),
			},
		}
	}
	a, b := write("a", first()), write("b", second())
	var buf bytes.Buffer
	if err := run([]string{"-metrics-only", a, b}, &buf); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Matched  *bool `json:"matched_comparison"`
		Arms     []arm `json:"arms"`
		Combined livecohort.Metrics
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Matched == nil || *got.Matched || len(got.Arms) != 2 || got.Arms[0].CohortID != "alpha" || got.Arms[1].CohortID != "beta" {
		t.Fatalf("arms not described separately: %s", buf.String())
	}
	type counts struct{ rows, works, repeated, unidentified, verifiedRows, verifiedWorks, pdfs, fresh, human, unmeasured int }
	for _, tc := range []struct {
		name string
		m    livecohort.Metrics
		want counts
	}{
		{"alpha", got.Arms[0].Metrics, counts{3, 2, 0, 1, 2, 2, 2, 2, 0, 3}},
		{"beta", got.Arms[1].Metrics, counts{2, 2, 0, 0, 1, 1, 1, 1, 1, 2}},
		// p1 and q9 are one paper with one PDF; the two "k" rows are two papers.
		{"combined", got.Combined, counts{5, 3, 1, 1, 3, 2, 2, 2, 1, 5}},
	} {
		m := tc.m
		if c := (counts{m.Rows, m.RequestedWorks, m.RepeatedRows, m.UnidentifiedRows, m.VerifiedRows, m.VerifiedWorks, m.ExactPDFs, m.FreshAuditedWorks, m.HumanBoundaryRows, m.UnmeasuredRows}); c != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, c, tc.want)
		}
	}

	changed := func(name string, change func(*livecohort.Report)) string {
		r := second()
		change(&r)
		return write(name, r)
	}
	for name, args := range map[string][]string{
		"no reports":   {"-metrics-only"},
		"same report":  {"-metrics-only", a, a},
		"reused run":   {"-metrics-only", a, changed("run", func(r *livecohort.Report) { r.RunID = "run-a" })},
		"reused job":   {"-metrics-only", a, changed("job", func(r *livecohort.Report) { r.Results[0].JobID = "a-job-k" })},
		"repeated job": {"-metrics-only", changed("within", func(r *livecohort.Report) { r.Results[0].JobID = r.Results[1].JobID })},
		"reused corrected job": {"-metrics-only", a, changed("corrected", func(r *livecohort.Report) {
			r.Results[1].CorrectedJobID = "a-job-p1"
		})},
		"reused request": {"-metrics-only", a, changed("request", func(r *livecohort.Report) { r.Results[0].RequestID = "a-req-k" })},
		"invalid report": {"-metrics-only", a, changed("invalid", func(r *livecohort.Report) {
			r.Results[1].Verdict = livecohort.VerdictMet
			r.Results[1].Outcome = livecohort.Failed
		})},
		"panel flag":   {"-metrics-only", "-limit", "1", a, b},
		"cohort flag":  {"-metrics-only", "-cohort", a, b},
		"default mode": {a, b},
	} {
		buf.Reset()
		if err := run(args, &buf); err == nil || buf.Len() != 0 {
			t.Errorf("%s: accepted: %v %s", name, err, buf.String())
		}
	}
}

func TestReplayCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, value any) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	c := bench.Cohort{ID: "test", SchemaVersion: bench.CohortSchemaVersion}
	for _, k := range []string{"b", "a", "c"} {
		c.Works = append(c.Works, bench.Work{Key: k, Request: bench.Request{Title: k}, ExpectedClass: bench.AutonomousReady})
	}
	path := write("cohort", c)
	report := func(k, day string) string {
		s, err := livecohort.SelectPanel(c, nil, livecohort.PanelOptions{Keys: []string{k}})
		if err != nil {
			t.Fatal(err)
		}
		stamp := "2026-02-" + day + "T00:00:00Z"
		return write(k, livecohort.Report{CohortID: c.ID, PanelSHA256: s.PanelDigest, RunID: k, StartedAt: stamp, FinishedAt: stamp, Measured: 1, Results: []livecohort.Result{{Key: k, Request: k, JobID: "j" + k, Expected: bench.AutonomousReady, Outcome: livecohort.Failed, Verdict: livecohort.VerdictMissed, SpentUSD: 0.5}}})
	}
	a, b := report("a", "01"), report("b", "02")
	var buf bytes.Buffer
	if err := run([]string{"-cohort", path, "-resume", "-panel-only", b, a}, &buf); err != nil {
		t.Fatal(err)
	}
	panel, err := bench.DecodeCohort(&buf)
	if err != nil || len(panel.Works) != 1 || panel.Works[0].Key != "c" {
		t.Fatal(panel, err)
	}
	buf.Reset()
	if err := run([]string{"-cohort", path, "-outcome", "failed", b, a}, &buf); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Keys    []string         `json:"selected_keys"`
		Preview livecohort.Usage `json:"historical_cost_preview"`
		livecohort.Replay
	}
	if err := json.Unmarshal(buf.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Keys, []string{"b"}) || result.Preview.Spend != 0.5 || !slices.Equal(result.NeverSubmitted, []string{"c"}) || result.Timeline[0].RunID != "a" {
		t.Fatal(result)
	}
	for _, args := range [][]string{{"-resume", a}, {"-panel-only"}, {"-cohort", path, "-key", "unknown"}, {a, a}, {path}} {
		buf.Reset()
		if err := run(args, &buf); err == nil || buf.Len() != 0 {
			t.Fatalf("invalid %v: %v %s", args, err, buf.String())
		}
	}
}
