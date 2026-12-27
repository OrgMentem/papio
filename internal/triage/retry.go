// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package triage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"papio/internal/job"
)

// ActionRetrier decides which human actions offer "retry" and applies it. The
// rule and the mutation live together so the inbox never offers a retry the
// daemon would refuse on the same facts.
type ActionRetrier interface {
	CanRetryAction(ctx context.Context, action HumanAction) (bool, error)
	// RetryAction reports job.ErrConflict when the action changed or its job
	// cannot be retried now.
	RetryAction(ctx context.Context, action HumanAction) error
}

// offerRetry adds "retry" to the eligible human actions of one page. It runs
// after the snapshot transaction, which holds the store's only connection, and
// only for the page being returned, so a counts poll never pays for it. A
// failed check costs the button, not the inbox.
func (s *Service) offerRetry(ctx context.Context, items []Item) {
	if s.Retrier == nil {
		return
	}
	for index := range items {
		item := &items[index]
		if item.Kind != KindHumanAction || item.HumanAction == nil {
			continue
		}
		ok, err := s.Retrier.CanRetryAction(ctx, *item.HumanAction)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("papio: checking whether %s can be retried: %v", item.ID, err)
			continue
		}
		if ok {
			item.Ops = append(append([]string(nil), item.Ops...), string(DecisionRetry))
		}
	}
}

func (s *Service) retryAction(ctx context.Context, input DecisionInput) (DecisionResult, error) {
	invalid := func(detail string) (DecisionResult, error) {
		return DecisionResult{Outcome: DecisionInvalid, Detail: detail}, nil
	}
	number, isAction := strings.CutPrefix(input.ItemID, HumanActionIDPrefix)
	id, err := strconv.ParseInt(number, 10, 64)
	switch {
	case !isAction || err != nil || id <= 0:
		return invalid("only human actions support the retry operation")
	case input.ExpectedRevision <= 0:
		return invalid("retry requires the action's expected revision")
	case s.Retrier == nil:
		return invalid("retry is not configured")
	}
	action, err := s.openAction(ctx, id)
	if err != nil {
		return DecisionResult{}, err
	}
	if action == nil || action.Revision != input.ExpectedRevision {
		return DecisionResult{Outcome: DecisionConflict}, nil
	}
	if err := s.Retrier.RetryAction(ctx, *action); errors.Is(err, job.ErrConflict) {
		return DecisionResult{Outcome: DecisionConflict, Detail: job.ConflictDetail(err)}, nil
	} else if err != nil {
		return DecisionResult{}, fmt.Errorf("retrying action %d: %w", id, err)
	}
	return DecisionResult{Outcome: DecisionApplied, JobID: action.JobID}, nil
}

// openAction reads one open human action, or nil when it is gone.
func (s *Service) openAction(ctx context.Context, id int64) (*HumanAction, error) {
	rows, err := s.Store.DB().QueryContext(ctx, `
		SELECT a.id, a.job_id, a.kind, j.state, a.revision, a.created_at
		FROM human_actions a JOIN jobs j ON j.id = a.job_id
		WHERE a.id = ? AND a.status = 'open'`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var action *HumanAction
	if rows.Next() {
		action = &HumanAction{}
		if err := rows.Scan(&action.ActionID, &action.JobID, &action.ActionKind, &action.JobState, &action.Revision, &action.CreatedAt); err != nil {
			return nil, err
		}
	}
	return action, rows.Err()
}
