// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"strings"
	"testing"
)

// A once-only request must never run twice, so its receipt keeps answering
// with the forgotten job.
func TestOnceReceiptConvergesOnTheTombstone(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	first, err := js.CreateOnceRequestForWork(ctx, "once-forgotten", testWork(), "", "", testPolicy(), nil, Attribution{})
	if err != nil {
		t.Fatal(err)
	}
	if err := js.Transition(ctx, first.JobID, StateQueued, StateCancelled, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ForgetJob(ctx, first.JobID, ForgetOptions{}); err != nil {
		t.Fatal(err)
	}
	again, err := js.CreateOnceRequestForWork(ctx, "once-forgotten", testWork(), "", "", testPolicy(), nil, Attribution{})
	if err != nil || !again.Existing || again.JobID != first.JobID {
		t.Fatalf("replay = %+v, %v", again, err)
	}
}

// No table may still name a forgotten work. The scan covers every text column,
// so a new table that stores a title or an identifier per job fails here.
func TestForgottenJobLeavesNoIdentityAnywhere(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	w := testWork()
	w.Title, w.DOI = "Unmistakable Zebra Title", "10.1002/unmistakable-zebra"
	created, err := js.CreateRequestForWork(ctx, "wr_zebra", w, "ZEBRAKEY", "ZEBRACOL", testPolicy(), nil, Attribution{}, false)
	if err != nil {
		t.Fatal(err)
	}
	id := created.JobID
	if err := js.RecordEvent(ctx, id, "note", map[string]any{"title": w.Title}); err != nil {
		t.Fatal(err)
	}
	if err := js.Transition(ctx, id, StateQueued, StateCancelled, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ForgetJob(ctx, id, ForgetOptions{}); err != nil {
		t.Fatal(err)
	}
	columns, err := queryStrings(ctx, js.S.DB(), `SELECT '"' || m.name || '"."' || c.name || '"' FROM sqlite_master m, pragma_table_info(m.name) c WHERE m.type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range columns {
		table, _, _ := strings.Cut(column, ".")
		var n int
		if err := js.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE lower(CAST(`+column+` AS TEXT)) LIKE '%zebra%' AND CAST(`+column+` AS TEXT) <> 'wr_zebra'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s still names the forgotten work", column)
		}
	}
}
