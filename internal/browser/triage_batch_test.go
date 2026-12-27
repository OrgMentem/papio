// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/review"
	"papio/internal/triage"
	"papio/internal/watch"
)

func seedBatchHits(t *testing.T, b *Bridge, count int) []string {
	t.Helper()
	ctx := context.Background()
	watched, err := b.watchRunner.Store.Create(ctx, watch.CreateInput{
		Query: "bulk triage", Filters: watch.Filters{YearFrom: 2020},
		Collection: "Reading", CadenceHours: 24, PerRunCap: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]watch.DigestEntry, 0, count)
	for i := range count {
		doi := fmt.Sprintf("10.1000/bulk-%02d", i)
		entries = append(entries, watch.DigestEntry{WorkKey: doi, DOI: doi, Title: "Bulk " + doi})
	}
	if _, err := b.watchRunner.Store.RecordDigest(ctx, watched.ID, b.now(), entries); err != nil {
		t.Fatal(err)
	}
	return pendingBatchHits(t, b)
}

func pendingBatchHits(t *testing.T, b *Bridge) []string {
	t.Helper()
	snapshot, err := b.triage.Snapshot(context.Background(), triage.SnapshotRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(snapshot.Items))
	for _, item := range snapshot.Items {
		if item.Kind == triage.KindWatchHit {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

func sendBatch(t *testing.T, b *Bridge, entries []protocol.TriageDecideBatchEntry) []protocol.TriageDecideBatchEntryResult {
	t.Helper()
	msgs, _ := runSync(t, b, hello(), inFrame(t, protocol.MsgTriageDecideBatch, "", protocol.TriageDecideBatchPayload{
		RequestID: "request-batch-01", Entries: entries,
	}))
	frame := firstOfType(msgs, protocol.MsgTriageDecideBatchResult)
	if frame == nil {
		t.Fatalf("no batch result: %v", msgs)
	}
	payload := frame.Payload.(*protocol.TriageDecideBatchResultPayload)
	if payload.RequestID != "request-batch-01" || len(payload.Results) != len(entries) {
		t.Fatalf("batch result = %+v, want %d correlated results", payload, len(entries))
	}
	for i, result := range payload.Results {
		if result.ItemID != entries[i].ItemID {
			t.Fatalf("result %d names %q, want %q", i, result.ItemID, entries[i].ItemID)
		}
	}
	return payload.Results
}

func TestTriageBatchDismissesOnlyTheNamedHits(t *testing.T) {
	b, _, _, _ := newBridge(t)
	ids := seedBatchHits(t, b, 50)
	if len(ids) != 50 {
		t.Fatalf("seeded %d hits, want 50", len(ids))
	}
	entries := make([]protocol.TriageDecideBatchEntry, 0, 40)
	for _, id := range ids[:40] {
		entries = append(entries, protocol.TriageDecideBatchEntry{ItemID: id, Op: "dismiss"})
	}
	for _, result := range sendBatch(t, b, entries) {
		if result.Outcome != "applied" {
			t.Fatalf("result = %+v, want applied", result)
		}
	}
	if left := pendingBatchHits(t, b); len(left) != 10 {
		t.Fatalf("%d hits still pending, want 10", len(left))
	}
	// The same batch again: every hit is gone, and each says so on its own.
	for _, result := range sendBatch(t, b, entries[:2]) {
		if result.Outcome != "conflict" {
			t.Fatalf("repeat result = %+v, want conflict", result)
		}
	}
}

func openBatchAction(t *testing.T, jobs *job.Store, requestID, kind string) job.HumanAction {
	t.Helper()
	ctx := context.Background()
	jobID := park(t, jobs, requestID, handoffWork())
	if _, err := jobs.OpenHumanAction(ctx, jobID, kind, "stale", job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	actions, err := jobs.ListHumanActions(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range actions {
		if action.JobID == jobID && action.Kind == kind {
			return action
		}
	}
	t.Fatalf("no open %s action on %s", kind, jobID)
	return job.HumanAction{}
}

func TestTriageBatchStaleRevisionFailsOnlyThatItem(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	hits := seedBatchHits(t, b, 1)
	stale := openBatchAction(t, jobs, "wr_batch_stale", "openurl_available")
	fresh := openBatchAction(t, jobs, "wr_batch_fresh", "openurl_available")
	staleRevision, freshRevision := stale.Revision+1, fresh.Revision
	results := sendBatch(t, b, []protocol.TriageDecideBatchEntry{
		{ItemID: fmt.Sprintf("action:%d", stale.ID), Op: "dismiss", ExpectedRevision: &staleRevision},
		{ItemID: fmt.Sprintf("action:%d", fresh.ID), Op: "dismiss", ExpectedRevision: &freshRevision},
		{ItemID: hits[0], Op: "dismiss"},
	})
	if results[0].Outcome != "conflict" || results[1].Outcome != "applied" || results[2].Outcome != "applied" {
		t.Fatalf("results = %+v, want conflict, applied, applied", results)
	}
	open, err := jobs.ListHumanActions(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	stillOpen := map[int64]bool{}
	for _, action := range open {
		stillOpen[action.ID] = true
	}
	if !stillOpen[stale.ID] || stillOpen[fresh.ID] {
		t.Fatalf("open actions = %v, want %d open and %d closed", stillOpen, stale.ID, fresh.ID)
	}
}

func TestReviewEvidenceRequiresSnapshotSix(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	ctx := context.Background()
	id := park(t, jobs, "wr_review_snapshot", handoffWork())
	evidence := &review.Evidence{Reason: "no_text", RequestedTitle: "River sediment", Text: "No readable text"}
	actionID, err := jobs.OpenHumanAction(ctx, id, "verify_identity", "check", job.Access(false, ""), job.WithHumanActionBinding(job.HumanActionBinding{
		CandidateID: 1, QuarantinePath: "review.pdf", QuarantineSHA256: strings.Repeat("a", 64), ReviewEvidence: evidence,
	}))
	if err != nil {
		t.Fatal(err)
	}
	runSync(t, b, hello())
	for _, schema := range []int64{5, 6} {
		msgs, _ := runSync(t, b, inFrame(t, protocol.MsgTriageSnapshotRequest, "", protocol.TriageSnapshotRequestPayload{
			RequestID: fmt.Sprintf("review-snapshot-%d", schema), SchemaVersions: []int64{schema}, Limit: 50,
		}))
		msg := firstOfType(msgs, protocol.MsgTriageSnapshotResponse)
		if msg == nil {
			t.Fatalf("missing snapshot %d: %+v", schema, msgs)
		}
		page := msg.Payload.(*protocol.TriageSnapshotResponsePayload)
		found := false
		for _, item := range page.Items {
			if item.ID != fmt.Sprintf("action:%d", actionID) {
				continue
			}
			found = true
			e := item.ReviewEvidence
			if page.Schema != schema || schema == 5 && e != nil || schema == 6 && (e == nil || *e != *evidence) {
				t.Fatalf("schema %d decoded %+v", schema, item)
			}
		}
		if !found {
			t.Fatalf("missing action in snapshot %d: %+v", schema, page)
		}
	}
}

func TestTriageBatchRetryChecksTheRenderedRevision(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	retrier := &recordingRetrier{}
	b.triage.Retrier = retrier
	stale := openBatchAction(t, jobs, "wr_retry_stale", "manual_download")
	fresh := openBatchAction(t, jobs, "wr_retry_fresh", "manual_download")
	stale.Revision++
	results := sendBatch(t, b, []protocol.TriageDecideBatchEntry{
		{ItemID: fmt.Sprintf("action:%d", stale.ID), Op: "retry", ExpectedRevision: &stale.Revision},
		{ItemID: fmt.Sprintf("action:%d", fresh.ID), Op: "retry", ExpectedRevision: &fresh.Revision},
	})
	if results[0].Outcome != "conflict" || results[1].Outcome != "applied" || len(retrier.retried) != 1 || retrier.retried[0].ActionID != fresh.ID {
		t.Fatalf("outcomes = %+v, retried = %+v", results, retrier.retried)
	}
}

func TestTriageBatchRejectsANonReviewWithAnOutcome(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	action := openBatchAction(t, jobs, "wr_batch_kind", "openurl_available")
	results := sendBatch(t, b, []protocol.TriageDecideBatchEntry{
		{ItemID: fmt.Sprintf("action:%d", action.ID), Op: "reject", ExpectedRevision: &action.Revision},
	})
	if results[0].Outcome != "error" || results[0].Detail == "" {
		t.Fatalf("result = %+v, want an explained error", results[0])
	}
}
