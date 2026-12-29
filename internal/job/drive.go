// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// EventRecord is one decoded row of the append-only event stream. JobID is
// empty for a system event.
type EventRecord struct {
	Seq    int64
	JobID  string
	At     time.Time
	Kind   string
	Detail map[string]any
}

// EventsOfKind returns the newest events of one kind across every job and the
// system stream, newest first, at most limit rows. It is the paced drive's read
// model for its own opens and for provider cooldowns: both are small streams,
// and the events table is scanned rather than indexed by kind because it has
// no kind index and one pass a minute costs milliseconds.
func (js *Store) EventsOfKind(ctx context.Context, kind string, limit int) ([]EventRecord, error) {
	if kind == "" || limit <= 0 {
		return nil, errors.New("event kind and a positive limit are required")
	}
	return js.queryEvents(ctx, `SELECT seq, COALESCE(job_id,''), at, kind, detail_json FROM events
		WHERE kind = ? ORDER BY seq DESC LIMIT ?`, kind, limit)
}

// PacingHistory keeps the recent stream for hourly accounting and shared
// sign-in evidence. Older turns still determine the queue position of open
// actions, even when the backlog exceeds the recent window.
func (js *Store) PacingHistory(ctx context.Context, kind string) ([]EventRecord, error) {
	return js.queryEvents(ctx, `
		WITH recent AS (SELECT seq FROM events WHERE kind = ? ORDER BY seq DESC LIMIT 1000)
		SELECT seq, COALESCE(job_id,''), at, kind, detail_json FROM events
		WHERE seq IN (
			SELECT seq FROM recent
			UNION
			SELECT (SELECT e.seq FROM events e WHERE e.job_id = a.job_id AND e.kind = ?
			        ORDER BY e.seq DESC LIMIT 1)
			  FROM human_actions a WHERE a.status = 'open' AND (SELECT COUNT(*) FROM recent) = 1000
		) ORDER BY seq DESC`, kind, kind)
}

// PacedHandoffState checks the job and the exact surface in one snapshot.
// The wait must not depend on decoding a past job's policy or metadata.
// Older redrives did not record a successor, so only those still match any
// open handoff on the job.
func (js *Store) PacedHandoffState(ctx context.Context, jobID string, actionID int64, manual bool) (awaiting, open bool, err error) {
	err = js.S.DB().QueryRowContext(ctx, `
		SELECT j.state = 'awaiting_human', EXISTS (
			SELECT 1 FROM human_actions a
			WHERE a.job_id = j.id AND a.kind = 'openurl_handoff' AND a.status = 'open'
			  AND (? = 0 OR a.id = CASE WHEN ? THEN (
				SELECT COALESCE(json_extract(e.detail_json,'$.handoff_action_id'), a.id)
				FROM events e WHERE e.job_id = j.id AND e.kind = 'job.retry_requested'
				  AND json_extract(e.detail_json,'$.reason') = 'operator_redrive'
				  AND json_extract(e.detail_json,'$.action_id') = ?
				ORDER BY e.seq DESC LIMIT 1
			  ) ELSE ? END)
		) FROM jobs j WHERE j.id = ?`, actionID, manual, actionID, actionID, jobID).Scan(&awaiting, &open)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return awaiting, open, err
}

// LatestSystemEvent returns the newest jobless event whose kind is one of
// kinds. The system rows are reached through the job_id index's NULL prefix.
func (js *Store) LatestSystemEvent(ctx context.Context, kinds ...string) (EventRecord, bool, error) {
	if len(kinds) == 0 {
		return EventRecord{}, false, errors.New("at least one event kind is required")
	}
	args := make([]any, 0, len(kinds))
	for _, kind := range kinds {
		args = append(args, kind)
	}
	rows, err := js.queryEvents(ctx, `SELECT seq, '', at, kind, detail_json FROM events
		WHERE job_id IS NULL AND kind IN (?`+strings.Repeat(",?", len(kinds)-1)+`) ORDER BY seq DESC LIMIT 1`, args...)
	if err != nil || len(rows) == 0 {
		return EventRecord{}, false, err
	}
	return rows[0], true, nil
}

// JobEventsAfter returns one job's events with a sequence above afterSeq, in
// order.
func (js *Store) JobEventsAfter(ctx context.Context, jobID string, afterSeq int64) ([]EventRecord, error) {
	return js.queryEvents(ctx, `SELECT seq, COALESCE(job_id,''), at, kind, detail_json FROM events
		WHERE job_id = ? AND seq > ? ORDER BY seq ASC`, jobID, afterSeq)
}

// JobsWithEventHost returns every job with at least one event whose detail
// names host, compared case-insensitively. Provider outcomes, page captures and
// cooldowns record the lowercase host they observed; nothing else is matched.
func (js *Store) JobsWithEventHost(ctx context.Context, host string) ([]string, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return nil, nil
	}
	rows, err := js.S.DB().QueryContext(ctx, `SELECT DISTINCT job_id FROM events
		WHERE job_id IS NOT NULL AND lower(json_extract(detail_json,'$.host')) = ?`, host)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SharedLoginGateDetail marks an observation identity minted without a login.
const SharedLoginGateDetail = `{"source":"shared_sign_in"}`

// LoginGateIdle checks the current entry and any subsequent wall in one
// snapshot. A shared grant can later encounter a real sign-in without
// changing its occurrence ID. A release only speaks for its own surface.
func (js *Store) LoginGateIdle(ctx context.Context, gate HumanGateObservation, releasedOwner string) (bool, error) {
	members, err := json.Marshal(gate.ClaimMemberJobIDs)
	if err != nil {
		return false, err
	}
	var idle bool
	err = js.S.DB().QueryRowContext(ctx, `
		SELECT NOT EXISTS (
			SELECT 1 FROM authentication_entry_leases
			WHERE authentication_claim_id=? AND
			  (state<>'expired' OR COALESCE(owner_binding_id,'')<>'' OR lease_until IS NOT NULL)
		) AND NOT EXISTS (
			SELECT 1 FROM events e
			WHERE e.job_id IN (SELECT value FROM json_each(?))
			  AND e.job_id<>? AND e.at>=?
			  AND (e.kind='browser.auth_pending' OR
			       (e.kind='browser.provider_outcome' AND json_extract(e.detail_json,'$.outcome')='human_auth_required'))
		)`, gate.ScopeKey, string(members), releasedOwner, gate.UpdatedAt).Scan(&idle)
	return idle, err
}

// ReleasedLoginOwner identifies the last owner, not the dependent jobs
// copied into a shared gate. Do not expire a lease during a status query.
func (js *Store) ReleasedLoginOwner(ctx context.Context, claimID string) (string, error) {
	var owner string
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT COALESCE(NULLIF(human_owner_id,''), owner_id)
		FROM authentication_entry_leases
		WHERE authentication_claim_id=? AND state='expired'
		  AND COALESCE(owner_binding_id,'')='' AND lease_until IS NULL`, claimID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return owner, err
}

// LiveBrowserWork counts what is driving the operator's browser right now: a
// materialization claim in a live phase whose lease has not lapsed (an expired
// lease is reconciliation's to abandon, and must not strand a caller that
// waits on it), and every effect permit not yet settled. A permit in
// unknown_completion counts because papio cannot prove its provider action
// ended.
func (js *Store) LiveBrowserWork(ctx context.Context, now time.Time) (liveClaims, unsettledPermits int, err error) {
	rows, err := js.S.DB().QueryContext(ctx, `SELECT COALESCE(lease_until,'') FROM materialization_claims
		WHERE phase IN ('claimed','bound','route_issued','navigated')`)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var lease string
		if err := rows.Scan(&lease); err != nil {
			_ = rows.Close()
			return 0, 0, err
		}
		until, parseErr := time.Parse(time.RFC3339Nano, lease)
		if lease == "" || parseErr != nil || until.After(now) {
			liveClaims++
		}
	}
	if err := rows.Close(); err != nil {
		return 0, 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	err = js.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM effect_permits WHERE status IN ('held','unknown_completion')`).Scan(&unsettledPermits)
	return liveClaims, unsettledPermits, err
}

func (js *Store) queryEvents(ctx context.Context, query string, args ...any) ([]EventRecord, error) {
	rows, err := js.S.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []EventRecord
	for rows.Next() {
		var record EventRecord
		var at, detail string
		if err := rows.Scan(&record.Seq, &record.JobID, &at, &record.Kind, &detail); err != nil {
			return nil, err
		}
		parsed, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, fmt.Errorf("event %d has an unreadable time %q: %w", record.Seq, at, err)
		}
		record.At = parsed
		if err := json.Unmarshal([]byte(detail), &record.Detail); err != nil {
			return nil, fmt.Errorf("event %d has an unreadable detail: %w", record.Seq, err)
		}
		out = append(out, record)
	}
	return out, rows.Err()
}
