// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"testing"

	"papio/internal/work"
)

// A request_id names one work. Reused for another, it rewrote the identifiers
// the finished job reads, so that job claimed to be about the new paper.
func TestReusedRequestIDNamingAnotherWorkIsRefused(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		first, second work.Work
		same          bool
	}{
		"another DOI":                  {work.Work{DOI: "10.1000/a"}, work.Work{DOI: "10.1000/b"}, false},
		"another PMCID":                {work.Work{PMCID: "PMC1"}, work.Work{PMCID: "PMC2"}, false},
		"only another kind of id":      {work.Work{DOI: "10.1000/a"}, work.Work{PMID: "123"}, false},
		"another title":                {work.Work{Title: "A study", Year: 2020}, work.Work{Title: "A survey", Year: 2020}, false},
		"same title, another year":     {work.Work{Title: "Editorial", Year: 2020}, work.Work{Title: "Editorial", Year: 2021}, false},
		"same DOI":                     {work.Work{DOI: "10.1000/a"}, work.Work{DOI: "10.1000/a"}, true},
		"richer metadata":              {work.Work{DOI: "10.1000/a"}, work.Work{DOI: "10.1000/a", PMID: "123", Title: "A study", Year: 2020}, true},
		"a DOI added to a title":       {work.Work{Title: "A study"}, work.Work{Title: "a  Study", DOI: "10.1000/a", Year: 2020}, true},
		"less metadata":                {work.Work{DOI: "10.1000/a", Title: "A study"}, work.Work{DOI: "10.1000/a"}, true},
		"one of two identifiers given": {work.Work{DOI: "10.1000/a", PMID: "123"}, work.Work{PMID: "123"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			js := testStore(t)
			submit := func(w work.Work) (CreateResult, error) {
				return js.CreateRequestForWork(ctx, "wr_shared_id", w, "", "",
					Policy{AccessMode: "conservative", DesiredVersion: "any"}, nil, Attribution{}, false)
			}
			first, err := submit(tc.first)
			if err != nil {
				t.Fatal(err)
			}
			check := func(state string) {
				t.Helper()
				before, err := js.Get(ctx, first.JobID)
				if err != nil {
					t.Fatal(err)
				}
				_, err = submit(tc.second)
				if tc.same {
					if err != nil {
						t.Fatalf("resubmitting the same work (%s job): %v", state, err)
					}
					return
				}
				if !errors.Is(err, ErrRequestIDReused) || !errors.Is(err, ErrConflict) {
					t.Errorf("another work under a used id (%s job) = %v, want ErrRequestIDReused", state, err)
				}
				after, getErr := js.Get(ctx, first.JobID)
				if getErr != nil {
					t.Fatal(getErr)
				}
				if after.Work.Describe() != before.Work.Describe() || after.Work.PMID != before.Work.PMID {
					t.Errorf("the %s job changed from %s to %s", state, before.Work.Describe(), after.Work.Describe())
				}
			}
			check("live")
			if err := js.Cancel(ctx, first.JobID, TerminalReasonCancelledByUser); err != nil {
				t.Fatal(err)
			}
			check("finished")
		})
	}
}
