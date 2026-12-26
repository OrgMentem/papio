// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
)

func TestReviewForgetRemovesOnlyTheReviewItShowed(t *testing.T) {
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	id := park(t, jobs, "wr_review_forget", handoffWork())
	handoffs, err := jobs.ListHumanActionsForJob(ctx, id)
	if err != nil || len(handoffs) == 0 {
		t.Fatalf("parked actions = %+v, %v", handoffs, err)
	}
	actionID, err := jobs.OpenHumanAction(ctx, id, "manual_download", "wrong paper", job.Access(false, ""))
	if err != nil {
		t.Fatal(err)
	}
	var revision int64
	if err := jobs.S.DB().QueryRowContext(ctx, `SELECT revision FROM human_actions WHERE id = ?`, actionID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	send := func(action, rev int64) string {
		t.Helper()
		frames, err := b.reviewForget(ctx, &protocol.ReviewForgetRequestPayload{RequestID: "forget-test-0001", ActionID: action, ExpectedRevision: rev})
		if err != nil || len(frames) != 1 {
			t.Fatalf("frames = %d, %v", len(frames), err)
		}
		msg, err := protocol.DecodeBrowserMessage(frames[0])
		if err != nil {
			t.Fatal(err)
		}
		return msg.Payload.(*protocol.ReviewForgetResultPayload).Outcome
	}
	if got := send(handoffs[0].Action.ID, handoffs[0].Action.Revision); got != "error" {
		t.Fatalf("removing a plain handoff = %s, want error", got)
	}
	if got := send(actionID, revision+1); got != "conflict" {
		t.Fatalf("stale revision = %s, want conflict", got)
	}
	if row, err := jobs.Get(ctx, id); err != nil || job.Terminal(row.State) {
		t.Fatalf("a refused removal changed the job: %+v, %v", row, err)
	}
	if got := send(actionID, revision); got != "applied" {
		t.Fatalf("removal = %s, want applied", got)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil || row.TerminalReason != string(job.TerminalReasonForgotten) || row.Work.DOI != "" {
		t.Fatalf("job after removal = %+v, %v", row, err)
	}
	if got := send(actionID, revision); got != "conflict" {
		t.Fatalf("repeated removal = %s, want conflict", got)
	}
}
