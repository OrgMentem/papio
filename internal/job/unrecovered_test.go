// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"testing"

	"papio/internal/work"
)

// A title-only work has no identifier to match; its re-check replacement shares
// its request id. A cancelled replacement hands the paper back.
func TestListUnrecoveredFollowsTheRecheckReplacement(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	create := func(request string) string {
		id, err := js.CreateRequest(ctx, request, work.Work{Title: "Only a title"}, "", "", Policy{}, nil, PrincipalUnknown)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	old := create("wr_unrecovered_old")
	for _, step := range [][2]string{{StateQueued, StateResolving}, {StateResolving, StateUnavailable}} {
		if err := js.Transition(ctx, old, step[0], step[1], map[string]any{"reason": "no_identifier"}); err != nil {
			t.Fatal(err)
		}
	}
	replacement := create("wr_unrecovered_old")
	if rows, total, err := js.ListUnrecovered(ctx, 0, 10); err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("with a live replacement: %v, %d, %v; want none", rows, total, err)
	}
	if err := js.Cancel(ctx, replacement, TerminalReasonBrowserCancelled); err != nil {
		t.Fatal(err)
	}
	if rows, total, err := js.ListUnrecovered(ctx, 0, 10); err != nil || total != 1 || rows[0].ID != old {
		t.Fatalf("with a cancelled replacement: %v, %d, %v; want %s", rows, total, err, old)
	}
}

// Two chapters can share the book's ISBN. The stronger identifier decides, so
// neither hides the other; two records with only the ISBN are one book.
func TestListUnrecoveredKeepsChaptersOfOneBookApart(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	settle := func(request string, w work.Work) string {
		id, err := js.CreateRequest(ctx, request, w, "", "", Policy{}, nil, PrincipalUnknown)
		if err != nil {
			t.Fatal(err)
		}
		for _, step := range [][2]string{{StateQueued, StateResolving}, {StateResolving, StateUnavailable}} {
			if err := js.Transition(ctx, id, step[0], step[1], nil); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	first := settle("wr_chapter_one", work.Work{DOI: "10.1000/ch1", ISBN: "9780306406157"})
	second := settle("wr_chapter_two", work.Work{DOI: "10.1000/ch2", ISBN: "9780306406157"})
	settle("wr_book_old", work.Work{ISBN: "9780306406157"})
	book := settle("wr_book_new", work.Work{ISBN: "9780306406157"})

	rows, total, err := js.ListUnrecovered(ctx, 0, 10)
	if err != nil || total != 3 || len(rows) != 3 || rows[0].ID != book || rows[1].ID != second || rows[2].ID != first {
		t.Fatalf("rows = %v, total %d, %v; want the book and both chapters", rows, total, err)
	}
}

// A PMCID given beside a DOI may be wrong, so it takes no other job's paper; one
// that is the only identifier names the paper.
func TestStoppedJobsShareAPaperOnlyByANamingPMCID(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	create := func(request string, w work.Work, last string) string {
		id, err := js.CreateRequest(ctx, request, w, "", "", Policy{}, nil, PrincipalUnknown)
		if err != nil {
			t.Fatal(err)
		}
		if err := js.Transition(ctx, id, StateQueued, StateResolving, nil); err != nil {
			t.Fatal(err)
		}
		if last != StateResolving {
			if err := js.Transition(ctx, id, StateResolving, last, nil); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	first := create("wr_first", work.Work{DOI: "10.1000/first", PMCID: "PMC1"}, StateUnavailable)
	second := create("wr_second", work.Work{DOI: "10.1000/second", PMCID: "PMC1"}, StateUnavailable)
	alone := create("wr_alone", work.Work{PMCID: "PMC2"}, StateUnavailable)
	live := create("wr_live", work.Work{PMCID: "PMC2"}, StateResolving)

	rows, total, err := js.ListUnrecovered(ctx, 0, 10)
	if err != nil || total != 2 || rows[0].ID != second || rows[1].ID != first {
		t.Fatalf("rows = %v, total %d, %v; want the two DOI jobs only", rows, total, err)
	}
	if holder, err := js.WorkHolder(ctx, first); err != nil || holder != nil {
		t.Fatalf("holder of the first DOI = %v, %v; want none", holder, err)
	}
	if holder, err := js.WorkHolder(ctx, alone); err != nil || holder == nil || holder.JobID != live {
		t.Fatalf("holder of the lone PMCID = %v, %v; want %s", holder, err, live)
	}
}
