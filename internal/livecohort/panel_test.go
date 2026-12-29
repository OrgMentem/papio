// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"slices"
	"testing"

	"papio/internal/bench"
)

func panelFixture(keys ...string) bench.Cohort {
	c := bench.Cohort{SchemaVersion: bench.CohortSchemaVersion, ID: "synthetic"}
	for _, key := range keys {
		c.Works = append(c.Works, bench.Work{
			Key: key, ExpectedClass: bench.AutonomousReady, Source: "fixture",
			Request: bench.Request{Title: key, Year: 2026},
		})
	}
	return c
}

func panelReport(c bench.Cohort) Report {
	r := Report{CohortID: c.ID, PanelSHA256: panelDigest(c.Works), Measured: len(c.Works)}
	for _, w := range c.Works {
		r.Results = append(r.Results, Result{Key: w.Key, Request: w.Request.Title, Expected: w.ExpectedClass, Outcome: TimedOut})
	}
	return r
}

func TestSelectPanelRotation(t *testing.T) {
	source := panelFixture("c", "a", "b")
	opts := PanelOptions{Limit: 2, Offset: 3}
	for _, want := range [][]string{{"a", "b"}, {"c", "a"}, {"b", "c"}} {
		p, err := SelectPanel(source, nil, opts)
		if err != nil {
			t.Fatal(err)
		}
		if p.Eligible != 3 || p.Excluded != 0 || !slices.EqualFunc(p.Cohort.Works, want, func(w bench.Work, key string) bool { return w.Key == key }) {
			t.Fatalf("rotation: got %+v, want %v", p, want)
		}
		if p.PanelDigest != panelDigest(panelFixture(want...).Works) {
			t.Fatal("digest does not describe selected works")
		}
		opts.Offset = p.NextOffset
	}
	if source.Works[0].Key != "c" {
		t.Fatal("selection reordered the source")
	}
}

func TestSelectPanelResume(t *testing.T) {
	source := panelFixture("lost", "job", "unsubmitted", "uncertain", "skip", "new")
	r := panelReport(panelFixture("lost", "job", "unsubmitted", "uncertain", "skip"))
	r.Results = r.Results[:4]
	r.Measured = 4
	r.Skipped = []Skip{{Key: "skip", Reason: "unresolved prior submission"}}
	r.Results[0].Outcome = SubmitAmbiguous
	r.Results[1].JobID = "job-id"
	r.Results[1].StopDetail = "run cancelled before this work was submitted"
	r.Results[2].StopDetail = r.Results[1].StopDetail
	r.Results[3].StopDetail = r.Results[1].StopDetail + "?"
	p, err := SelectPanel(source, &r, PanelOptions{Resume: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if p.Excluded != 4 || p.Eligible != 2 || len(p.Cohort.Works) != 2 || p.Cohort.Works[0].Key != "new" || p.Cohort.Works[1].Key != "unsubmitted" {
		t.Fatalf("unsafe resume: %+v", p)
	}
	p, err = SelectPanel(source, &r, PanelOptions{Outcome: TimedOut, Keys: []string{"new", "uncertain", "lost", "skip"}})
	if err != nil || len(p.Cohort.Works) != 1 || p.Cohort.Works[0].Key != "uncertain" {
		t.Fatalf("target intersection: %+v, %v", p, err)
	}
}

func TestResumeDoesNotRepeatAJobWithMissingOriginalID(t *testing.T) {
	source := panelFixture("owned", "corrected", "unsubmitted")
	r := panelReport(source)
	for i := range r.Results {
		r.Results[i].StopDetail = "run cancelled before this work was submitted"
	}
	r.Results[0].CreatedByRun = true
	r.Results[1].CorrectedJobID = "replacement"
	p, err := SelectPanel(source, &r, PanelOptions{Resume: true})
	if err != nil || len(p.Cohort.Works) != 1 || p.Cohort.Works[0].Key != "unsubmitted" {
		t.Fatalf("unsafe resume: %+v, %v", p, err)
	}
}

func TestSelectPanelCumulativeResume(t *testing.T) {
	source := panelFixture("first", "second", "third", "fourth", "fifth")
	first := panelReport(panelFixture("first", "second", "third"))
	first.Results[0].Outcome = SubmitAmbiguous
	first.Results[1].StopDetail = "run cancelled before this work was submitted"
	first.Results = first.Results[:2]
	first.Measured = 2
	first.Skipped = []Skip{{Key: "third"}}
	second := panelReport(panelFixture("fourth"))
	last := panelReport(panelFixture("first", "fifth"))
	last.Results[0].StopDetail = first.Results[1].StopDetail
	opts := PanelOptions{Resume: true, Earlier: []Report{first, second}}
	p, err := SelectPanel(source, &last, opts)
	if err != nil || len(p.Cohort.Works) != 1 || p.Cohort.Works[0].Key != "second" {
		t.Fatalf("cumulative resume: %+v, %v", p, err)
	}
	opts.Earlier[1].PanelSHA256 = ""
	if _, err := SelectPanel(source, &last, opts); err == nil {
		t.Fatal("ignored invalid earlier panel")
	}
}

func TestSelectPanelInvalid(t *testing.T) {
	c := panelFixture("a", "b")
	for _, opts := range []PanelOptions{
		{Resume: true}, {Outcome: TimedOut}, {Offset: -1}, {Limit: -1},
		{Keys: []string{"a", "missing"}}, {Keys: []string{"a", "b", "a"}},
	} {
		if _, err := SelectPanel(c, nil, opts); err == nil {
			t.Errorf("accepted %+v", opts)
		}
	}
	r := panelReport(c)
	if _, err := SelectPanel(c, &r, PanelOptions{Resume: true}); err == nil {
		t.Fatal("resumed an exhausted panel")
	}
}

func TestValidatePanelBinding(t *testing.T) {
	for name, change := range map[string]func(bench.Cohort, *Report){
		"secondary field": func(c bench.Cohort, _ *Report) { c.Works[0].Request.Year++ },
		"provenance":      func(c bench.Cohort, _ *Report) { c.Works[1].Source = "changed" },
		"id":              func(_ bench.Cohort, r *Report) { r.CohortID = "other" },
		"display":         func(_ bench.Cohort, r *Report) { r.Results[0].Request = "other" },
		"expectation":     func(_ bench.Cohort, r *Report) { r.Results[0].Expected = bench.IdentityReview },
		"count":           func(_ bench.Cohort, r *Report) { r.Measured++ },
		"unknown":         func(_ bench.Cohort, r *Report) { r.Skipped[0].Key = "unknown" },
		"duplicate":       func(_ bench.Cohort, r *Report) { r.Skipped[0].Key = "a" },
		"missing skip":    func(_ bench.Cohort, r *Report) { r.Skipped = nil },
	} {
		t.Run(name, func(t *testing.T) {
			c := panelFixture("a", "b")
			r := panelReport(c)
			r.Results = r.Results[:1]
			r.Measured = 1
			r.Skipped = []Skip{{Key: "b"}}
			change(c, &r)
			if err := ValidatePanel(c, r); err == nil {
				t.Fatal("accepted mismatched panel")
			}
		})
	}
}
