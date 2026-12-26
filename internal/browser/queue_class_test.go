// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

func TestActivityPageDoesNotCountSchedulerSelections(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, hello())
	at := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	for range 2 {
		appendEventAt(t, jobs, "", "test.activity", map[string]any{}, at)
	}
	for range 20 {
		appendEventAt(t, jobs, "", job.EventSchedulerSelected, map[string]any{}, at)
	}
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgActivityPageRequest, "", protocol.ActivityPageRequestPayload{
		RequestID: "activity-hidden", Limit: 50, SeenThroughSeq: "1",
	}))
	page := firstOfType(msgs, protocol.MsgActivityPageResponse).Payload.(*protocol.ActivityPageResponsePayload)
	if page.NewCountSince == nil || *page.NewCountSince != 1 || page.LatestSeq != page.Entries[0].Seq {
		t.Fatalf("new_count_since = %v latest_seq = %d, want the one row shown after seq 1", page.NewCountSince, page.LatestSeq)
	}
}

func TestPageAcquireQueuesInteractively(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, hello())
	ctx := context.Background()
	bulk, err := jobs.CreateRequestForWork(ctx, "wr_campaign", work.Work{DOI: "10.1000/bulk.1"}, "", "",
		job.Policy{DesiredVersion: "any"}, nil, job.Attribution{QueueClass: job.QueueBackground}, false)
	if err != nil {
		t.Fatal(err)
	}
	for doi, existing := range map[string]string{"10.1000/fresh.1": "", "10.1000/bulk.1": bulk.JobID} {
		out, _ := runSync(t, b, inFrame(t, protocol.MsgPageAcquire, "", protocol.PageAcquirePayload{
			URL: "https://publisher.example.edu/article", DOI: doi,
		}))
		ack := firstOfType(out, protocol.MsgPageAcquireAck)
		if ack == nil {
			t.Fatalf("no acknowledgement for %s in %v", doi, out)
		}
		id := ack.Payload.(*protocol.PageAcquireAckPayload).JobID
		if existing != "" && id != existing {
			t.Fatalf("%s went to job %s, want the live job %s", doi, id, existing)
		}
		status, err := jobs.QueueStatus(ctx, id)
		if err != nil || status == nil || status.Class != job.QueueInteractive {
			t.Fatalf("queue status for %s = %+v, %v; want interactive", doi, status, err)
		}
	}
}
