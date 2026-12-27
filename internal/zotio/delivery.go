// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"papio/internal/job"
	"papio/internal/store"
)

// A passing supplement, another job's verdict for the same bytes, or an
// earlier main artifact is not permission to deliver the current PDF.
const verifiedMain = `j.acquisition_disposition = 'active'
	AND EXISTS (
		SELECT 1 FROM job_artifacts ja JOIN artifacts a ON a.sha256 = ja.artifact_sha256
		WHERE ja.job_id = j.id AND ja.artifact_sha256 = j.artifact_sha256
		  AND ja.role = 'main' AND ja.identity_result IN ('pass', 'user_confirmed')
		  AND a.mime = 'application/pdf' AND a.encrypted = 0 AND a.has_active_content = 0
	)
	AND NOT EXISTS (
		SELECT 1 FROM human_actions ha WHERE ha.job_id = j.id AND ha.status = 'open'
		  AND ha.kind IN ('verify_identity', 'unsafe_pdf')
	)`

const automaticDelivery = `j.state = 'ready' AND json_extract(j.policy_json, '$.auto_import') = 1 AND ` + verifiedMain

// ReadyAutoImportIDs reads only the requested queue. The ordering wraps so a
// full page of deferred or exhausted attempts cannot hide another job forever.
func ReadyAutoImportIDs(ctx context.Context, db *store.Store, after string, limit int) ([]string, error) {
	return importIDs(ctx, db, `SELECT j.id FROM jobs j WHERE `+automaticDelivery+`
		ORDER BY j.id <= ?, j.id LIMIT ?`, after, limit)
}

// WaitingAutoImportIDs covers the whole desktop episode, not just the current
// retry page. A stale wait must not outlive the desktop reopening.
func WaitingAutoImportIDs(ctx context.Context, db *store.Store, reason string) ([]string, error) {
	return importIDs(ctx, db, `SELECT j.id FROM jobs j JOIN events e ON e.seq = (
		SELECT MAX(seq) FROM events WHERE job_id = j.id AND kind = 'zotio.auto_import'
	) WHERE `+automaticDelivery+` AND json_extract(e.detail_json, '$.status') = 'waiting'
		AND (? = '' OR json_extract(e.detail_json, '$.reason') = ?)`, reason, reason)
}

func importIDs(ctx context.Context, db *store.Store, query string, args ...any) ([]string, error) {
	rows, err := db.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// AutoImportEligible rechecks consent and the artifact inside the job claim.
func AutoImportEligible(ctx context.Context, db *store.Store, jobID string) (bool, error) {
	var ok bool
	err := db.DB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs j WHERE j.id = ? AND `+automaticDelivery+`)`, jobID).Scan(&ok)
	return ok, err
}

// The explicit plan/apply path also allows a replay of an imported job. It
// has its own confirmation, not the job's automatic import preference.
func (s *Service) checkDelivery(ctx context.Context, id, sha string) error {
	var ok bool
	err := s.Store.DB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs j
		WHERE j.id = ? AND j.state IN ('ready', 'imported') AND j.artifact_sha256 = ? AND `+verifiedMain+`)`, id, sha).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: job %s has no eligible verified main PDF", job.ErrConflict, id)
	}
	return nil
}

// A restart can change the attachment mode and thus the plan cache key.
// Resume the exact outstanding apply before consulting today's routing or
// deduplication. This also finishes an apply recorded before a crash between
// the durable result and the job transition, without another connector save.
func (s *Service) priorDelivery(ctx context.Context, jobID string) (*Plan, error) {
	var id string
	err := s.Store.DB().QueryRowContext(ctx, `
		SELECT json_extract(p.result_json, '$.id')
		FROM jobs j JOIN exports p ON p.job_id = j.id AND p.kind = 'zotio_plan'
		JOIN exports a ON a.job_id = j.id AND a.kind = 'zotio_apply'
		  AND a.idempotency_key = 'zotio_apply:' || json_extract(p.result_json, '$.id') || ':' || json_extract(p.result_json, '$.confirmation_sha256')
		WHERE j.id = ? AND json_extract(p.result_json, '$.artifact_sha256') = j.artifact_sha256
		  AND (json_extract(a.result_json, '$.status') IN ('in_progress', 'ambiguous', 'applied', 'no_op', 'duplicate')
		    OR (json_extract(a.result_json, '$.status') = 'failed' AND json_extract(a.result_json, '$.zotio.result.summary.applied') > 0))
		ORDER BY a.created_at DESC LIMIT 1`, jobID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.LoadPlan(id)
}

// Each plan names exactly one PDF. A zero-operation envelope, a skipped
// entry, or keys collected from different items cannot prove a delivery.
// A no-op reports no write, so confirm that the parent actually has a PDF.
func (s *Service) confirmDelivery(ctx context.Context, plan *Plan, envelope *mutationEnvelope, result *ApplyResult) error {
	summary := envelope.Result.Summary
	items := envelope.Result.Items
	if len(items) != 1 {
		return fmt.Errorf("Zotio returned %d results for one PDF", len(items))
	}
	item := items[0]
	switch {
	case summary.Applied == 1 && summary.NoOp == 0 && item.Status == "applied":
		result.Status = "applied"
	case summary.NoOp == 1 && summary.Applied == 0 && item.Status == "no_op":
		result.Status = "no_op"
	default:
		return errors.New("Zotio did not confirm a single applied or already present PDF")
	}
	parent := stringField(item.Reason, "parent_key")
	if parent == "" {
		parent = item.Key
	}
	if parent != "" && plan.ExpectedParentKey != "" && parent != plan.ExpectedParentKey {
		return errors.New("Zotio reported a different parent from the confirmed plan")
	}
	if parent != "" {
		result.ParentKey = parent
	}
	if result.Status == "no_op" {
		status, key, err := s.planOwnership(ctx, plan)
		if err != nil {
			return err
		}
		if status != OwnershipOwnedWithPDF || key == "" || (result.ParentKey != "" && result.ParentKey != key) {
			return errors.New("Zotio no-op did not confirm a PDF on the expected parent")
		}
		result.ParentKey = key
		return nil
	}
	result.AttachmentKey = stringField(item.Reason, "attachment_key")
	if result.AttachmentKey == "" && plan.Route == "existing_item" {
		result.AttachmentKey = stringField(item.Reason, "item_key")
	}
	if !keyRE.MatchString(result.ParentKey) || !keyRE.MatchString(result.AttachmentKey) || result.AttachmentKey == result.ParentKey {
		return errors.New("Zotio apply did not return distinct parent and attachment keys")
	}
	return nil
}
