// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"bytes"
	"strings"
	"testing"

	"papio/internal/bench"
	"papio/internal/job"
	"papio/internal/livecohort"
)

func TestCompare(t *testing.T) {
	row := livecohort.Result{
		Key: "article", Request: "doi:example", Expected: bench.AutonomousReady,
		Outcome: livecohort.AutonomousReady, Verdict: livecohort.VerdictMet,
		VerifiedFullText: true, CreatedByRun: true, ElapsedSeconds: 4,
		Producer: "daemon_fetch", Interventions: []job.Intervention{},
	}
	control := livecohort.Result{Key: "negative", Request: "doi:absent", Expected: bench.HonestUnavailable, Outcome: livecohort.Unavailable, Verdict: livecohort.VerdictMet}
	base := livecohort.Report{RunID: "before", CohortID: "panel", FinishedAt: "done", Resolver: "A", Measured: 2, Results: []livecohort.Result{row, control}}
	for _, tc := range []struct {
		name   string
		change func(*livecohort.Report)
		want   string
		pass   bool
	}{
		{"cache is not fresh", func(r *livecohort.Report) { r.Results[1].Cached = true }, "cached_verified", true},
		{"review", func(r *livecohort.Report) {
			r.Results[1].Outcome = livecohort.IdentityReview
			r.Results[1].VerifiedFullText = false
		}, "inspect identity evidence", false},
		{"safety", func(r *livecohort.Report) {
			r.Results[0].Outcome = livecohort.AutonomousReady
			r.Results[0].Verdict = livecohort.VerdictWrongAccept
		}, "check accepted PDF", false},
		{"assisted", func(r *livecohort.Report) { r.Results[1].Outcome = livecohort.AssistedReady }, "lost autonomous acquisition", false},
		{"same key different DOI", func(r *livecohort.Report) { r.Results[1].Request = "doi:other" }, "changed key", false},
		{"different profile", func(r *livecohort.Report) { r.Resolver = "B" }, "same cohort", false},
		{"skip", func(r *livecohort.Report) { r.Skipped = []livecohort.Skip{{Key: "extra", Reason: "existing job"}} }, "existing job", false},
		{"duplicate", func(r *livecohort.Report) { r.Results[1] = control }, "duplicate", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := base
			current.RunID = "after"
			current.Results = []livecohort.Result{control, row}
			tc.change(&current)
			var out bytes.Buffer
			err := compare(&out, base, current)
			if err != nil {
				out.WriteString(err.Error())
			}
			if (err == nil) != tc.pass || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("got %v: %s", err, out.String())
			}
		})
	}
}
