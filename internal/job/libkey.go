// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"

	"papio/internal/store"
)

// Persist only the route class. Third Iron article identifiers are ephemeral.
const (
	LibKeyHandoffDetail   = "Open the library's LibKey full text with 'papio actions open'."
	LibKeyLandingDetail   = "Open the library's LibKey article page with 'papio actions open'."
	LibKeyResolverDetail  = "Open the library's LibKey resolver with 'papio actions open'."
	OpenURLFallbackDetail = "LibKey did not deliver the paper. Open the library resolver with 'papio actions open'."
	LibKeyFallbackReason  = "libkey_fallback"
)

func IsLibKeyHandoff(detail string) bool {
	return detail == LibKeyHandoffDetail || detail == LibKeyLandingDetail || detail == LibKeyResolverDetail
}

// HandoffAccess leaves the blocker empty for unknown authentication.
func HandoffAccess(detail string) AccessClassification {
	if IsLibKeyHandoff(detail) {
		return Access(false, "")
	}
	return Access(true, "paywall")
}

// AdvanceLibKey switches the action and the materialization attempt together.
// A late outcome cannot replace a newer action or reopen a resolved job.
func (js *Store) AdvanceLibKey(ctx context.Context, action HumanAction, next, failure string) (bool, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := store.Now()
	result, err := tx.ExecContext(ctx, `UPDATE human_actions SET status='resolved', resolved_at=? WHERE id=? AND revision=? AND job_id=? AND kind='openurl_handoff' AND status='open' AND detail=?`, now, action.ID, action.Revision, action.JobID, action.Detail)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if _, err := js.OpenHumanActionTx(ctx, tx, action.JobID, "openurl_handoff", next, now, HandoffAccess(next)); err != nil {
		return false, err
	}
	if err := insertEventTx(ctx, tx, action.JobID, now, "job.retry_requested", map[string]any{"reason": LibKeyFallbackReason, "failure": failure}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
