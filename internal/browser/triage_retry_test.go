// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/triage"
	"papio/internal/work"
)

type recordingRetrier struct{ retried []triage.HumanAction }

func (r *recordingRetrier) CanRetryAction(context.Context, triage.HumanAction) (bool, error) {
	return true, nil
}

func (r *recordingRetrier) RetryAction(_ context.Context, action triage.HumanAction) error {
	r.retried = append(r.retried, action)
	return nil
}

func TestTriageRetryCarriesTheRenderedRevision(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	ctx := context.Background()
	id, err := jobs.CreateRequest(ctx, "wr_bridge_retry", work.Work{DOI: "10.1000/bridge-retry"}, "", "",
		job.Policy{AccessMode: "delegated", DesiredVersion: "any"}, nil, job.PrincipalCLI)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman,
		"manual_download", "download it by hand", nil, job.Access(false, "landing_page")); err != nil {
		t.Fatal(err)
	}
	retrier := &recordingRetrier{}
	b.triage.Retrier = retrier
	snapshot, err := b.triage.Snapshot(ctx, triage.SnapshotRequest{Limit: 10})
	if err != nil || len(snapshot.Items) != 1 || snapshot.Items[0].HumanAction == nil {
		t.Fatalf("snapshot = %+v, %v", snapshot, err)
	}
	item := snapshot.Items[0]
	for _, test := range []struct {
		revision int64
		want     string
		retried  int
	}{{item.HumanAction.Revision + 1, "conflict", 0}, {item.HumanAction.Revision, "applied", 1}} {
		msgs, _ := runSync(t, b, hello(), inFrame(t, protocol.MsgTriageDecide, "", protocol.TriageDecidePayload{
			RequestID: "request-retry-001", ItemID: item.ID, Op: "retry", ExpectedRevision: test.revision,
		}))
		result := firstOfType(msgs, protocol.MsgTriageDecideResult)
		if result == nil {
			t.Fatalf("no decision result: %v", msgs)
		}
		if payload := result.Payload.(*protocol.TriageDecideResultPayload); payload.Outcome != test.want || len(retrier.retried) != test.retried {
			t.Fatalf("revision %d: payload = %+v, retried = %+v", test.revision, payload, retrier.retried)
		}
	}
	if got := retrier.retried[0]; got.JobID != id || got.JobState != job.StateAwaitingHuman {
		t.Fatalf("retried = %+v, want job %s", got, id)
	}
}
