// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package campaign

import (
	"context"
	"errors"
	"strings"
	"testing"

	"papio/internal/batch"
	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

func campaignEventHarness(t *testing.T) (*harness, func()) {
	t.Helper()
	h := newHarness(t)
	h.cfg.DataDir = storetest.DataDir(t)
	h.disk = h.cfg
	restart := func() {
		t.Helper()
		if h.Store != nil {
			if err := h.Store.Close(); err != nil {
				t.Fatal(err)
			}
		}
		h.restart()
		db, err := store.Open(context.Background(), h.cfg.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		h.Store = db
	}
	restart()
	t.Cleanup(func() { _ = h.Store.Close() })
	return h, restart
}

func TestCampaignMilestonesRecoverAfterReceiptAndCompletionWriteFailures(t *testing.T) {
	h, restart := campaignEventHarness(t)
	ctx := context.Background()
	id := stage(t, h.cfg, "campaign_events", 2)
	h.start(id)
	failWrite := func(kind string) {
		t.Helper()
		// Temporary triggers disappear when the daemon closes its connection.
		if _, err := h.Store.DB().Exec(`CREATE TEMP TRIGGER fail_milestone BEFORE INSERT ON events
			WHEN NEW.kind = '` + kind + `' BEGIN SELECT RAISE(ABORT, 'milestone refused'); END`); err != nil {
			t.Fatal(err)
		}
		if err := h.RunDue(ctx); err == nil || !strings.Contains(err.Error(), "milestone refused") {
			t.Fatalf("recording %s: %v", kind, err)
		}
	}
	failWrite("campaign.chunk_submitted")
	if got := h.want(id, StateAllSubmitted, 2); got.LastError != "" || got.Acquisition.Complete {
		t.Fatalf("activity failure changed submission: %+v", got)
	}
	restart()
	h.daemon.jobs["job_1"], h.daemon.jobs["job_2"] = job.StateReady, job.StateNeedsReview
	h.pass()
	h.edit(id, func(m *Manifest) { m.AutoAdvance, m.Paused = nil, true })
	h.daemon.jobs["job_2"] = job.StateAwaitingHuman
	h.pass()
	h.daemon.jobs["job_2"] = job.StateRetryWait
	h.pass()
	rows, err := h.Store.RecentEvents(10, 0)
	if err != nil || len(rows) != 1 || rows[0].Kind != "campaign.chunk_submitted" || rows[0].JobID != "" {
		t.Fatalf("while waiting: %+v, %v", rows, err)
	}
	chunk := rows[0].Detail
	if chunk["campaign_id"] != id || chunk["submitted_by"] != "scheduler" || chunk["submission_complete"] != true || chunk["chunk"] != float64(1) || chunk["chunk_works"] != float64(2) {
		t.Fatalf("chunk: %v", chunk)
	}
	h.daemon.jobs["job_2"] = job.StateUnavailable
	h.daemon.statesErr = errors.New("cannot read jobs")
	if err := h.RunDue(ctx); err == nil {
		t.Fatal("a failed job read must not prove completion")
	}
	h.daemon.statesErr = nil
	failWrite("campaign.completed")
	restart()
	h.Paused = func(context.Context) bool { return true }
	h.pass()
	restart()
	h.daemon.statesErr = errors.New("do not recheck a completed campaign")
	h.pass()
	rows, err = h.Store.RecentEvents(10, 0)
	if err != nil || len(rows) != 2 || rows[1].Kind != "campaign.chunk_submitted" || rows[0].Kind != "campaign.completed" || h.daemon.submits != 2 {
		t.Fatalf("after restart: %+v, %v; submissions = %d", rows, err, h.daemon.submits)
	}
	if detail := rows[0].Detail; detail["campaign_id"] != id || detail["acquisition_complete"] != true || detail["jobs"] != float64(2) {
		t.Fatalf("acquisition completion: %v", detail)
	}
}

func TestCampaignCompletionRequiresReceiptsEvenWithoutJobs(t *testing.T) {
	h, _ := campaignEventHarness(t)
	id := stage(t, h.cfg, "campaign_owned", 1)
	var receipt *batch.Manifest
	h.edit(id, func(m *Manifest) {
		m.Chunks[0].State, m.Chunks[0].SubmittedBy = ChunkAcknowledged, "manual"
		receipt = batch.NewManifest(m.Works, m.ID, "", h.clock)
		receipt.ID = m.Chunks[0].BatchID
	})
	if err := batch.Write(h.cfg.DataDir, receipt); err != nil {
		t.Fatal(err)
	}
	if err := h.RunDue(context.Background()); err == nil || !strings.Contains(err.Error(), "missing a submission receipt") {
		t.Fatalf("a jobless intent is not a completed campaign: %v", err)
	}
	receipt.Works[0].Status = "skipped_owned"
	if err := batch.Write(h.cfg.DataDir, receipt); err != nil {
		t.Fatal(err)
	}
	h.pass()
	rows, err := h.Store.RecentEvents(10, 0)
	if err != nil || len(rows) != 2 || rows[0].Kind != "campaign.completed" || rows[0].Detail["jobs"] != float64(0) || rows[0].Detail["works"] != float64(1) {
		t.Fatalf("all owned: %+v, %v", rows, err)
	}
}

func TestCampaignMilestonesObserveManualAndAutomaticReceiptsInOrder(t *testing.T) {
	h, restart := campaignEventHarness(t)
	ctx := context.Background()
	id := stage(t, h.cfg, "campaign_mixed", 51)
	path, _ := Path(h.cfg.DataDir, id)
	m, err := Load(path, id)
	if err != nil {
		t.Fatal(err)
	}
	h.daemon.failAfter = 2
	step, err := SubmitNext(ctx, h.daemon, h.cfg, m)
	if err != nil || step.SubmitErr == nil {
		t.Fatalf("partial manual submission: %+v, %v", step, err)
	}
	h.pass()
	if rows, err := h.Store.RecentEvents(10, 0); err != nil || len(rows) != 0 {
		t.Fatalf("inflight chunk produced activity: %+v, %v", rows, err)
	}
	h.daemon.failAfter = 0
	step, err = SubmitNext(ctx, h.daemon, h.cfg, m)
	if err != nil || step.Err() != nil {
		t.Fatalf("manual acknowledgement: %+v, %v", step, err)
	}
	h.daemon.finish(50)
	h.start(id)
	restart()
	h.pass()
	h.daemon.finish(1)
	h.pass()
	rows, err := h.Store.RecentEvents(10, 0)
	if err != nil || len(rows) != 3 || rows[0].Kind != "campaign.completed" || rows[0].Detail["jobs"] != float64(51) {
		t.Fatalf("activity after mixed submission = %+v, %v", rows, err)
	}
	for i, actor := range []string{"manual", "scheduler"} {
		row := rows[2-i]
		if row.Kind != "campaign.chunk_submitted" || row.Detail["submitted_by"] != actor || row.Detail["submission_complete"] != (i == 1) || row.Detail["batch_id"] != m.Chunks[i].BatchID {
			t.Fatalf("chunk %d: %+v", i+1, row)
		}
	}
}
