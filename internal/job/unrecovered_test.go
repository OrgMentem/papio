// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"testing"

	"papio/internal/work"
)

// A title-only work has no identifier to match, so only its re-check event
// says another job took it over; a cancelled replacement hands it back.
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
	replacement := create("wr_unrecovered_new")
	if err := js.S.AppendEvent(ctx, old, "unavailable.recheck", map[string]any{"new_job_id": replacement}); err != nil {
		t.Fatal(err)
	}
	if rows, total, err := js.ListUnrecovered(ctx, 10); err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("with a live replacement: %v, %d, %v; want none", rows, total, err)
	}
	if err := js.Cancel(ctx, replacement, TerminalReasonBrowserCancelled); err != nil {
		t.Fatal(err)
	}
	if rows, total, err := js.ListUnrecovered(ctx, 10); err != nil || total != 1 || rows[0].ID != old {
		t.Fatalf("with a cancelled replacement: %v, %d, %v; want %s", rows, total, err, old)
	}
}
