// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"log"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
)

// reviewForget serves the inbox's Remove button. It acts only on the kinds of
// review that show a wrong paper, only while the review is open at the revision
// the inbox displayed, and never on a job that has settled since. Every
// refusal is a structured result, so it cannot end the browser session.
func (b *Bridge) reviewForget(ctx context.Context, request *protocol.ReviewForgetRequestPayload) ([]json.RawMessage, error) {
	outcome, detail := b.forgetReviewedJob(ctx, request)
	frame, err := b.frame(protocol.MsgReviewForgetResult, "", protocol.ReviewForgetResultPayload{
		RequestID: request.RequestID, Outcome: outcome, Detail: truncate(detail, 1000),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) forgetReviewedJob(ctx context.Context, request *protocol.ReviewForgetRequestPayload) (outcome, detail string) {
	if b.jobs == nil || b.svc == nil {
		return "error", "jobs are not configured"
	}
	actions, err := b.jobs.ListHumanActions(ctx, true)
	if err != nil {
		return "error", "the review could not be read; try again"
	}
	var action *job.HumanAction
	for i := range actions {
		if actions[i].ID == request.ActionID {
			action = &actions[i]
			break
		}
	}
	if action == nil || action.Revision != request.ExpectedRevision {
		return "conflict", ""
	}
	if action.Kind != "verify_identity" && action.Kind != "manual_download" {
		return "error", "this review cannot be removed from the inbox"
	}
	// Claim the displayed revision before cancellation. Another tab may have
	// resolved or replaced the review since the list was read.
	id, err := b.svc.DismissAction(ctx, action.ID, request.ExpectedRevision)
	if err == nil {
		_, err = b.svc.ForgetJob(ctx, id, job.ForgetOptions{OnlyUnfinished: true})
	}
	switch {
	case errors.Is(err, app.ErrCompensationIncomplete):
		log.Printf("papio: %v", err)
		return "error", "the job was cancelled but not removed, because its document-delivery request could not be released; resolve that request, then run papio jobs forget"
	case errors.Is(err, job.ErrConflict), errors.Is(err, job.ErrHumanActionNotFound):
		return "conflict", ""
	case err != nil:
		log.Printf("papio: removing reviewed job %s: %v", action.JobID, err)
		return "error", "the job could not be removed; try again"
	}
	if b.preview != nil {
		b.preview.Revoke(action.ID)
	}
	return "applied", ""
}
