// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package batch

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"papio/internal/job"
)

func TestBuildReportCountsProvenanceForEveryWork(t *testing.T) {
	ready := func(id string) *job.Row { return &job.Row{ID: id, State: job.StateReady, ArtifactSHA256: "sha-" + id} }
	jobs := fakeJobs{
		rows: map[string]*job.Row{
			"job-oa": ready("job-oa"), "job-browser": ready("job-browser"), "job-lost": ready("job-lost"),
			"job-failed": {ID: "job-failed", State: job.StateUnavailable, TerminalReason: "no_identifier", ArtifactSHA256: "stale"},
		},
		candidates: map[string]*job.Candidate{
			"job-oa": {Source: "unpaywall", AccessBasis: "open_access", URLRedacted: "https://Repo.Example.org./a.pdf", LandingRedacted: "https://landing.example.com/a"},
			// A browser candidate's own URL is synthetic: its page host is the provider.
			"job-browser": {Source: "browser", AccessBasis: "institutional", URLRedacted: "browser://adopted-download", LandingRedacted: "https://journals.example.com"},
			// Never reported: the job has no validated PDF.
			"job-failed": {Source: "core", AccessBasis: "open_access", URLRedacted: "https://core.example.org/x"},
		},
	}
	manifest := &Manifest{Works: []ManifestWork{
		manifestWork("a", "job-oa", "submitted", "A"),
		manifestWork("b", "job-browser", "submitted", "B"),
		manifestWork("c", "job-lost", "submitted", "C"),
		manifestWork("d", "job-failed", "submitted", "D"),
		manifestWork("e", "", "skipped_owned", "E"),
		manifestWork("f", "", "submission_failed", "F"),
	}}
	report, err := BuildReport(context.Background(), manifest, jobs)
	if err != nil {
		t.Fatal(err)
	}
	unknown := Provenance{ProvenanceUnknown, ProvenanceUnknown, ProvenanceUnknown}
	for i, want := range []Provenance{
		{"unpaywall", "open_access", "repo.example.org"},
		{"browser", "institutional", "journals.example.com"},
		unknown, {}, {}, {},
	} {
		if got := report.Works[i].Provenance; got != want {
			t.Errorf("work %d provenance = %+v, want %+v", i, got, want)
		}
	}
	if want := map[string]int{"unpaywall": 1, "browser": 1, "unknown": 1, "none": 3}; !reflect.DeepEqual(report.Summary.BySource, want) {
		t.Errorf("by source = %v, want %v", report.Summary.BySource, want)
	}
	for name, counts := range map[string]map[string]int{"source": report.Summary.BySource, "access": report.Summary.ByAccessBasis, "reason": report.Summary.ByReason} {
		sum := 0
		for _, n := range counts {
			sum += n
		}
		if sum != report.Summary.Total {
			t.Errorf("by %s = %v sums to %d, want %d", name, counts, sum, report.Summary.Total)
		}
	}
	if report.Summary.ByReason["no_identifier"] != 1 || report.Summary.ByReason["submission"] != 1 {
		t.Errorf("by reason = %v", report.Summary.ByReason)
	}

	text := Markdown(report)
	for _, want := range []string{
		"- By source: 1 browser, 3 none, 1 unknown, 1 unpaywall\n", "source `browser`; access `institutional`; provider `journals.example.com`",
		"Records identified: 6", "Already owned: 1", "Not started or missing a job: 1",
		"Retrieval attempted: 4", "Retrieved: 3 (1 institutional, 1 open_access, 1 unknown)", "Not retrieved: 1 (1 no_identifier)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("markdown lacks %q:\n%s", want, text)
		}
	}
	if legacy := Markdown(report.WithoutProvenance()); strings.Contains(legacy, "By source") || strings.Contains(legacy, "provider") {
		t.Errorf("legacy report still shows provenance:\n%s", legacy)
	}
	if report.Works[0].Source != "unpaywall" {
		t.Error("WithoutProvenance changed the original report")
	}
}
