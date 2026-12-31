// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package notify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"papio/internal/job"
	"papio/internal/store"
)

// This ledger namespace has no desktop leg, category preset, or coalescing
// window. One row represents one selected Activity sequence number.
const eventCategory Category = "webhook_event"

// Keep the activation boundary if the cursor write fails. Retrying with a
// fresh tail would discard transitions committed while the write was down.
type eventSync struct {
	tail sql.NullInt64
	err  error
}

func (r *Router) subscribed(kind string) bool {
	return r.webhook != nil && slices.Contains(r.policy.webhookEvents, kind)
}

// configureEvents runs at startup and on a committed routing change, before
// the next drain. Starting at the first drain instead would miss everything
// committed between enabling the webhook and that drain, including on restart.
// The caller holds routingMu or has not yet published the router.
func (r *Router) configureEvents(ctx context.Context) error {
	ledger, ok := r.ledger.(*StoreLedger)
	if !ok {
		if len(r.policy.webhookEvents) != 0 {
			return fmt.Errorf("webhook events require a durable notification ledger")
		}
		return nil
	}
	if err := ledger.check(); err != nil {
		return err
	}
	kinds := r.policy.webhookEvents
	if r.webhook == nil && !r.policy.webhookByRef {
		kinds = nil
	}
	// Never replay a previous receiver's backlog to a replacement URL. Keep
	// neither the endpoint nor its bearer in the cursor or notification log.
	var endpoint [sha256.Size]byte
	if w, ok := r.webhook.(*Webhook); ok {
		endpoint = sha256.Sum256([]byte(w.URL))
	}
	tx, err := ledger.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if r.webhook != nil && len(kinds) > 0 && !r.eventSync.tail.Valid {
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(seq), 0) FROM events`).Scan(&r.eventSync.tail); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT kind, endpoint_hash FROM webhook_event_cursors`)
	if err != nil {
		return err
	}
	var removed []string
	for rows.Next() {
		var kind string
		var hash []byte
		if err := rows.Scan(&kind, &hash); err != nil {
			rows.Close()
			return err
		}
		if !slices.Contains(kinds, kind) || (r.webhook != nil && !bytes.Equal(hash, endpoint[:])) {
			removed = append(removed, kind)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, kind := range removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM webhook_event_cursors WHERE kind = ?`, kind); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notification_intents SET webhook_state = 'skipped'
			WHERE category = ? AND event_kind = ? AND webhook_state = 'pending'`, eventCategory, kind); err != nil {
			return err
		}
	}
	// A temporarily unavailable credential is not an unsubscribe. Keep any
	// existing cursor and pending retries until we know the endpoint again.
	if r.webhook != nil {
		for _, kind := range kinds {
			if _, err := tx.ExecContext(ctx, `INSERT INTO webhook_event_cursors(kind, endpoint_hash, after_seq)
				VALUES (?, ?, ?) ON CONFLICT(kind) DO NOTHING`, kind, endpoint[:], r.eventSync.tail.Int64); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Queue a bounded page before the normal claim/send/settle drain. Never hold a
// transaction or a routing lock during HTTP. A failed setup is retried here,
// not allowed to block acquisition or route using a stale subscription.
func (r *Router) queueEvents(ctx context.Context, now time.Time) error {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.eventSync.err != nil {
		r.eventSync.err = r.configureEvents(ctx)
		if r.eventSync.err != nil {
			return r.eventSync.err
		}
	}
	if r.webhook == nil || len(r.policy.webhookEvents) == 0 {
		return nil
	}
	return r.ledger.(*StoreLedger).queueEvents(ctx, now)
}

func (l *StoreLedger) queueEvents(ctx context.Context, now time.Time) error {
	tx, err := l.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var tail, after int64
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT coalesce(max(seq), 0) FROM events),
		min(after_seq) FROM webhook_event_cursors`).Scan(&tail, &after); err != nil {
		return err
	}
	if tail <= after {
		return nil
	}
	const page = 100
	rows, err := tx.QueryContext(ctx, `SELECT seq, at, kind, coalesce(job_id, ''), detail_json FROM events e
		WHERE seq > ? AND seq > (SELECT after_seq FROM webhook_event_cursors WHERE kind = e.kind)
		ORDER BY seq LIMIT ?`, after, page)
	if err != nil {
		return err
	}
	defer rows.Close()
	available := store.FormatTime(now)
	var count int
	for rows.Next() {
		var at, kind, jobID string
		var raw []byte
		if err := rows.Scan(&after, &at, &kind, &jobID, &raw); err != nil {
			return err
		}
		payload, err := eventPayload(after, kind, jobID, raw)
		if err != nil {
			return fmt.Errorf("encoding webhook event %d: %w", after, err)
		}
		// Keep job_id on the row so forgetting the job removes its webhook
		// history and outstanding legs in the same transaction as its events.
		if _, err := tx.ExecContext(ctx, `INSERT INTO notification_intents
			(category, event_kind, aggregate_key, phase, window_start, job_id, payload_json,
			 first_at, last_at, count, available_at, desktop_state, webhook_state)
			VALUES (?, ?, ?, 'event', ?, ?, ?, ?, ?, 1, ?, 'platform_unavailable', 'pending')`,
			eventCategory, kind, fmt.Sprintf("event:%d", after), at, nullIfEmpty(jobID), string(payload), at, at, available); err != nil {
			return err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count < page {
		// Nothing else in this snapshot matched. Do not scan unrelated
		// activity (including the router's own audit events) a second time.
		after = tail
	}
	if _, err := tx.ExecContext(ctx, `UPDATE webhook_event_cursors SET after_seq = ? WHERE after_seq < ?`, after, after); err != nil {
		return err
	}
	return tx.Commit()
}

// Local Activity can include diagnoses, filenames, document-delivery data and
// free-form provider errors. Construct the smaller external payload explicitly;
// neither JSON nor the text formats get the original detail or job title.
func eventPayload(seq int64, kind, jobID string, raw []byte) ([]byte, error) {
	var source map[string]any
	if err := json.Unmarshal(raw, &source); err != nil {
		return nil, err
	}
	detail := map[string]any{"seq": seq}
	switch kind {
	case "job.transition":
		detail["job_id"] = jobID
		for _, field := range []string{"from", "to"} {
			if state, _ := source[field].(string); job.ValidState(state) {
				detail[field] = state
			}
		}
		reason, _ := source["reason"].(string)
		detail["reason"] = publicTransitionReason(reason)
	case "campaign.chunk_submitted", "campaign.completed":
		for _, field := range []string{"campaign_id", "batch_id", "chunk", "chunks", "chunk_works", "works", "jobs", "submitted_by", "submission_complete", "acquisition_complete"} {
			if value, ok := source[field]; ok {
				detail[field] = value
			}
		}
	default:
		return nil, fmt.Errorf("unsupported webhook event kind")
	}
	message := store.ActivityText(kind, detail)
	if jobID != "" {
		message = jobID + ": " + message
	}
	return json.Marshal(Event{Kind: kind, Message: message, Count: 1, Detail: detail})
}

// Reasons on nonterminal transitions are not a closed vocabulary in the job
// store. Only known classifications cross the webhook boundary.
func publicTransitionReason(reason string) string {
	switch reason {
	case "", "scheduler_dispatch", "resolver_temporarily_unavailable", "missing_live_candidate_after_recovery",
		"acquisition_inputs_temporarily_unavailable", "landing_page_only", "open_access_browser_handoff",
		"institutional_handoff", "institutional_session_live", "not opened in conservative mode",
		"manual_delivery_submit", "document_delivery_confirmed_absent", "document_delivery_confirmed_exists",
		job.RetryReasonDocumentDeliveryPending, "document_delivery_prefill", "document_delivery_reconciliation",
		"document_delivery_retrieval", "document_delivery_submission", "document_delivery_submission_conflict",
		"offered_delivery_recovery", "offered_delivery_recovery_hold", "adopted_download_rejected",
		"adopted_download_rejected_unquarantined", "adoption_validation_error", "conclusive_doi_mismatch",
		"conclusive_doi_mismatch_deferred", "conclusive_doi_mismatch_evidence_invalid", "encrypted_or_active_content",
		"semantic_or_identity_review_deferred", "semantic_or_identity_review_evidence_invalid",
		"invalid_pdf", "validation_error", "wrong_work", "human_identity_override", "review_accepted",
		"review_accepted_resume", "review_accepted_reuse", "import_reconciled", "crash_recovery", "stale_after_restart",
		"explicit_retry", "operator_redrive", "operator_supplied_pdf_failed", "operator_supplied_pdf_interrupted",
		"orphan_repair", "orphaned_handoff_repair", "stranded_handoff_repair", "supplied_pdf_rejected":
		return reason
	}
	return string(job.NormalizeTerminalReason(reason))
}
