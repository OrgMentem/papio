// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"testing"

	"papio/internal/api"
	"papio/internal/bench"
	"papio/internal/job"
)

func correctionDaemon(childState string) *fakeDaemon {
	d := newFakeDaemon()
	original := detailFor("job_original", job.StateUnavailable, string(job.TerminalReasonInsufficientIdentityEvidence),
		job.HumanAction{Kind: "manual_download", Status: "cancelled"})
	original.Job.Work.DOI = "10.1000/original"
	original.Job.SpentUSD = 1
	original.Events = []map[string]any{cohortEvent("job.metadata_corrected", map[string]any{
		"existing": false, "source": "crossref_metadata", "evidence": "unique_title_authors_doi_echo",
		"original_doi": "10.1000/original", "corrected_doi": "10.1000/corrected", "new_job_id": "job_child",
	})}
	child := detailFor("job_child", childState, "")
	child.Job.Work.DOI = "10.1000/corrected"
	child.Job.SpentUSD = 2
	child.Events = []map[string]any{cohortEvent("job.created", map[string]any{"correction_of": "job_original", "work": "doi:10.1000/corrected"})}
	d.states["job_original"] = []api.JobDetailV3{original}
	d.states["job_child"] = []api.JobDetailV3{child}
	return d
}

func TestCohortFollowsOnlyOwnedCorrection(t *testing.T) {
	paper := work("original", bench.ReadyAfterHumanBoundary)
	paper.Request.DOI = "10.1000/original"
	run := func(d *fakeDaemon) Report {
		return runWith(t, d, cohortOf(paper), func(o *Options) { o.Cleanup = true })
	}
	d := correctionDaemon(job.StateReady)
	r := run(d)
	row := r.Results[0]
	if row.JobID != "job_original" || row.CorrectedJobID != "job_child" || row.CorrectedDOI != "10.1000/corrected" ||
		r.AssistedReady != 1 || r.TotalSpentUSD != 3 || r.Measured != 1 || r.Met != 1 || len(r.Kept) != 1 || r.Kept[0] != "job_child" {
		t.Fatalf("lost attribution or double-counted correction: %+v", r)
	}
	d = correctionDaemon(job.StateNeedsReview)
	r = run(d)
	if r.Parked != 1 || len(d.cancelled) != 1 || d.cancelled[0] != "job_child" {
		t.Fatalf("failed to clean up a confirmed child: %+v", r)
	}
	d = correctionDaemon(job.StateNeedsReview)
	late := &Result{JobID: "job_original", CreatedByRun: true, Outcome: HumanBoundary}
	cancelled, _ := cleanup(t.Context(), Options{Caller: d, Cleanup: true}, []*Result{late})
	if len(cancelled) != 1 || cancelled[0] != "job_child" || late.CorrectedJobID != "job_child" {
		t.Fatalf("cleanup lost a concurrent correction: %+v, %v", late, cancelled)
	}
	for _, existing := range []bool{true, false} {
		d = correctionDaemon(job.StateNeedsReview)
		if existing {
			d.states["job_original"][0].Events[0]["detail"].(map[string]any)["existing"] = true
		} else {
			d.states["job_child"][0].Events[0]["detail"].(map[string]any)["correction_of"] = "another_job"
		}
		r = run(d)
		if r.Results[0].CorrectedJobID != "" || r.Results[0].Outcome != Unavailable || len(d.cancelled) != 0 {
			t.Fatalf("claimed an unrelated child: %+v", r)
		}
	}
}

func TestCohortConsumerReconcilesOriginal(t *testing.T) {
	var original string
	const tag = "livecohort-run-corrected"
	dir := seedStore(t, func(ctx context.Context, js *job.Store) {
		who := job.Attribution{Consumer: tag}
		original = createInspectorJob(t, ctx, js, "wr-original", who, true)
		child := createInspectorJob(t, ctx, js, "wr-child", who, true)
		if err := js.RecordEvent(ctx, child, "job.created", map[string]any{"correction_of": original}); err != nil {
			t.Fatal(err)
		}
	})
	id, _, found, err := openInspector(t, dir).JobForConsumer(t.Context(), tag)
	if err != nil || !found || id != original {
		t.Fatalf("lost force response identified %q instead of %q: %v", id, original, err)
	}
}
