// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"papio/internal/batch"
	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/job"
)

const (
	// MaxEventsAfterLimit bounds one events.after_v1 page.
	MaxEventsAfterLimit = 500
	// RecentRowsLimit bounds one page of jobs.recent_v1, artifacts.recent_v1
	// and exports.recent_v1.
	RecentRowsLimit = 100

	// maxReadPageBytes bounds the encoded rows of one page, below the
	// transport's result cap with room for the envelope. A page that reaches it
	// ends early and reports truncated.
	maxReadPageBytes = ipc.MaxResultBytes - 64<<10
)

// EventCursor fixes the starting point for a follower before its first page.
type EventCursor struct {
	Seq     int64  `json:"seq"`
	BatchID string `json:"batch_id,omitempty"`
}

// EventsAfterParams selects one page of durable events. BatchID (or "latest")
// and JobID are exclusive scopes.
type EventsAfterParams struct {
	AfterSeq int64  `json:"after_seq,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	BatchID  string `json:"batch_id,omitempty"`
	JobID    string `json:"job_id,omitempty"`
}

// EventRow is one durable event. Seq is the events table's AUTOINCREMENT key:
// SQLite admits one writer at a time, so a reader never sees a higher seq commit
// before a lower one, and seq order is commit order.
//
// DetailJSON is the stored document as a string: the transport refuses a result
// with case-variant duplicate keys at any depth, and one such stored row must
// not make its whole page undeliverable.
type EventRow struct {
	Seq        int64  `json:"seq"`
	JobID      string `json:"job_id,omitempty"`
	At         string `json:"at"`
	Kind       string `json:"kind"`
	DetailJSON string `json:"detail_json,omitempty"`
}

// EventsAfterPage is one page, oldest first.
type EventsAfterPage struct {
	Events    []EventRow `json:"events"`
	Truncated bool       `json:"truncated"`
}

// RecentParams skips the newest Offset rows of a recent-rows read, to page past
// an earlier answer.
type RecentParams struct {
	Offset int `json:"offset,omitempty"`
}

// RecentJobsPage lists recent jobs, newest first.
type RecentJobsPage struct {
	Jobs      []job.Row `json:"jobs"`
	Truncated bool      `json:"truncated"`
}

// ArtifactsPage lists recent validated artifacts, newest first.
type ArtifactsPage struct {
	Artifacts []job.Artifact `json:"artifacts"`
	Truncated bool           `json:"truncated"`
}

// ExportsRecentParams filters exports.recent_v1 by kind; empty is every kind.
type ExportsRecentParams struct {
	Kind   string `json:"kind,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

// ExportRow is one export ledger record. ResultJSON is a string for the reason
// EventRow.DetailJSON is.
type ExportRow struct {
	ID             int64  `json:"id"`
	JobID          string `json:"job_id"`
	Kind           string `json:"kind"`
	IdempotencyKey string `json:"idempotency_key"`
	Path           string `json:"path,omitempty"`
	ResultJSON     string `json:"result_json,omitempty"`
	CreatedAt      string `json:"created_at"`
}

// ExportsPage lists recent export ledger records, newest first.
type ExportsPage struct {
	Exports   []ExportRow `json:"exports"`
	Truncated bool        `json:"truncated"`
}

// registerMCPReads adds the store reads behind papio_changes and the MCP read
// resources, which have no CLI command.
func registerMCPReads(methods map[string]ipc.MethodHandler, system *bootstrap.System) {
	methods["events.cursor_v1"] = func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		var params struct {
			Latest bool `json:"latest"`
		}
		if err := ipc.DecodeParams(raw, &params); err != nil {
			return badParams(err)
		}
		if system == nil || system.Store == nil {
			return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
		}
		var cursor EventCursor
		if params.Latest {
			manifest, rpcErr := eventBatch(system, "latest")
			if rpcErr != nil {
				return nil, rpcErr
			}
			cursor.BatchID = manifest.ID
		}
		if err := system.Store.DB().QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&cursor.Seq); err != nil {
			return failure(err)
		}
		return marshal(cursor)
	}
	methods["events.after_v1"] = func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		return eventsAfter(ctx, raw, system)
	}
	methods["jobs.recent_v1"] = func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		return recentJobs(ctx, raw, system)
	}
	methods["artifacts.recent_v1"] = func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		return recentArtifacts(ctx, raw, system)
	}
	methods["exports.recent_v1"] = func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		return recentExports(ctx, raw, system)
	}
}

// readPage collects rows within a row limit and the transport's byte cap.
type readPage[T any] struct {
	rows      []T
	limit     int
	bytes     int
	truncated bool
}

// add appends row and reports whether the page takes more. A row that alone
// passes the byte cap goes through shrink first, which drops its stored
// document: refusing it would pin a cursor behind it for good.
func (p *readPage[T]) add(row T, shrink func(*T, int)) (bool, error) {
	if len(p.rows) == p.limit {
		p.truncated = true
		return false, nil
	}
	data, err := json.Marshal(row)
	if err != nil {
		return false, err
	}
	// +1 is the separator, so a row that passes here fits an empty page.
	if len(data)+1 > maxReadPageBytes {
		shrink(&row, len(data))
		if data, err = json.Marshal(row); err != nil {
			return false, err
		}
	}
	if p.bytes+len(data)+1 > maxReadPageBytes {
		p.truncated = true
		return false, nil
	}
	p.bytes += len(data) + 1
	p.rows = append(p.rows, row)
	return true, nil
}

// omittedDocument stands in for a stored document too large to send.
func omittedDocument(size int) string {
	return fmt.Sprintf(`{"omitted":"too_large","bytes":%d}`, size)
}

func eventsAfter(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params EventsAfterParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.AfterSeq < 0 {
		return badParams(errors.New("after_seq must not be negative"))
	}
	if params.Limit < 1 || params.Limit > MaxEventsAfterLimit {
		return badParams(fmt.Errorf("limit must be 1 to %d", MaxEventsAfterLimit))
	}
	if params.BatchID != "" && params.JobID != "" {
		return badParams(errors.New("pass batch_id or job_id, not both"))
	}
	if system == nil || system.Store == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	jobIDs, scoped := []string{params.JobID}, params.JobID != ""
	if params.BatchID != "" {
		var rpcErr *ipc.RPCError
		if jobIDs, rpcErr = batchJobIDs(system, params.BatchID); rpcErr != nil {
			return nil, rpcErr
		}
		scoped = true
	}
	page, err := readEventsAfter(ctx, system, params.AfterSeq, params.Limit, scoped, jobIDs)
	if err != nil {
		return failure(err)
	}
	return marshal(page)
}

func eventBatch(system *bootstrap.System, batchID string) (*batch.Manifest, *ipc.RPCError) {
	manifest, err := batch.Load(system.Config.DataDir, batchID)
	switch {
	case errors.Is(err, batch.ErrManifestNotFound):
		return nil, &ipc.RPCError{Code: "not_found", Message: fmt.Sprintf("batch %q: %v", batchID, err)}
	case errors.Is(err, batch.ErrInvalidBatchID):
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: fmt.Sprintf("batch %q: %v", batchID, err)}
	case err != nil:
		_, rpcErr := failure(err)
		return nil, rpcErr
	}
	return manifest, nil
}

// batchJobIDs returns the jobs of one batch manifest.
func batchJobIDs(system *bootstrap.System, batchID string) ([]string, *ipc.RPCError) {
	manifest, rpcErr := eventBatch(system, batchID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	var jobIDs []string
	for i, w := range manifest.Works {
		if w.JobID != "" {
			jobIDs = append(jobIDs, w.JobID)
			continue
		}
		// A work still in submission has no job id yet, but its job may
		// already be writing events. Paging past them now and adding the
		// job later would skip those events for good.
		if w.Status != "skipped_owned" && w.Status != "submission_failed" {
			return nil, &ipc.RPCError{Code: "conflict", Message: fmt.Sprintf("batch %q work %d has no job yet (submission still running or interrupted); call again once papio_acquire_batch returns, or scope by job_id", manifest.ID, i+1)}
		}
	}
	return jobIDs, nil
}

// readEventsAfter pages the events table by seq. When scoped is true only events
// for jobIDs match; a scope with no jobs (a batch whose works were all skipped)
// matches nothing rather than everything.
func readEventsAfter(ctx context.Context, system *bootstrap.System, afterSeq int64, limit int, scoped bool, jobIDs []string) (EventsAfterPage, error) {
	if scoped && len(jobIDs) == 0 {
		return EventsAfterPage{Events: []EventRow{}}, nil
	}
	query := `SELECT seq, COALESCE(job_id, ''), at, kind, detail_json FROM events WHERE seq > ?`
	params := []any{afterSeq}
	if scoped {
		query += ` AND job_id IN (?` + strings.Repeat(`,?`, len(jobIDs)-1) + `)`
		for _, id := range jobIDs {
			params = append(params, id)
		}
	}
	query += ` ORDER BY seq LIMIT ?`
	params = append(params, limit+1)
	rows, err := system.Store.DB().QueryContext(ctx, query, params...)
	if err != nil {
		return EventsAfterPage{}, err
	}
	defer func() { _ = rows.Close() }()
	page := readPage[EventRow]{rows: []EventRow{}, limit: limit}
	for rows.Next() {
		var row EventRow
		if err := rows.Scan(&row.Seq, &row.JobID, &row.At, &row.Kind, &row.DetailJSON); err != nil {
			return EventsAfterPage{}, err
		}
		more, err := page.add(row, func(r *EventRow, size int) { r.DetailJSON = omittedDocument(size) })
		if err != nil {
			return EventsAfterPage{}, err
		}
		if !more {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return EventsAfterPage{}, err
	}
	return EventsAfterPage{Events: page.rows, Truncated: page.truncated}, nil
}

func recentJobs(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params RecentParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.Offset < 0 {
		return badParams(errors.New("offset must not be negative"))
	}
	if system == nil || system.Store == nil || system.Jobs == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	ids, err := recentKeys(ctx, system, `SELECT id FROM jobs ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`, params.Offset)
	if err != nil {
		return failure(err)
	}
	page := readPage[job.Row]{rows: []job.Row{}, limit: RecentRowsLimit}
	for _, id := range ids {
		row, err := system.Jobs.Get(ctx, id)
		if err != nil {
			return failure(err)
		}
		more, err := page.add(*row, func(r *job.Row, _ int) { r.Work.Authors = nil })
		if err != nil {
			return failure(err)
		}
		if !more {
			break
		}
	}
	return marshal(RecentJobsPage{Jobs: page.rows, Truncated: page.truncated})
}

func recentArtifacts(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params RecentParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.Offset < 0 {
		return badParams(errors.New("offset must not be negative"))
	}
	if system == nil || system.Store == nil || system.Jobs == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	hashes, err := recentKeys(ctx, system, `SELECT sha256 FROM artifacts ORDER BY created_at DESC, sha256 LIMIT ? OFFSET ?`, params.Offset)
	if err != nil {
		return failure(err)
	}
	page := ArtifactsPage{Artifacts: []job.Artifact{}}
	if len(hashes) > RecentRowsLimit {
		hashes, page.Truncated = hashes[:RecentRowsLimit], true
	}
	for _, sha := range hashes {
		artifact, err := system.Jobs.GetArtifact(ctx, sha)
		if err != nil {
			return failure(err)
		}
		if artifact != nil {
			page.Artifacts = append(page.Artifacts, *artifact)
		}
	}
	return marshal(page)
}

// recentKeys returns the keys of one page of query, and one more when rows
// follow it.
func recentKeys(ctx context.Context, system *bootstrap.System, query string, offset int) ([]string, error) {
	rows, err := system.Store.DB().QueryContext(ctx, query, RecentRowsLimit+1, offset)
	if err != nil {
		return nil, err
	}
	// Closed before the caller's next query: the store has one connection.
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func recentExports(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params ExportsRecentParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if !slices.Contains([]string{"", "bundle", "zotio_plan"}, params.Kind) {
		return badParams(errors.New("kind must be bundle or zotio_plan"))
	}
	if params.Offset < 0 {
		return badParams(errors.New("offset must not be negative"))
	}
	if system == nil || system.Store == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	page, err := readRecentExports(ctx, system, params.Kind, params.Offset)
	if err != nil {
		return failure(err)
	}
	return marshal(page)
}

func readRecentExports(ctx context.Context, system *bootstrap.System, kind string, offset int) (ExportsPage, error) {
	query := `SELECT id, job_id, kind, COALESCE(idempotency_key,''), COALESCE(path,''), COALESCE(result_json,''), created_at FROM exports`
	args := []any{}
	if kind != "" {
		query += ` WHERE kind = ?`
		args = append(args, kind)
	}
	query += ` ORDER BY id DESC LIMIT ? OFFSET ?`
	args = append(args, RecentRowsLimit+1, offset)
	rows, err := system.Store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return ExportsPage{}, err
	}
	defer func() { _ = rows.Close() }()
	page := readPage[ExportRow]{rows: []ExportRow{}, limit: RecentRowsLimit}
	for rows.Next() {
		var row ExportRow
		if err := rows.Scan(&row.ID, &row.JobID, &row.Kind, &row.IdempotencyKey, &row.Path, &row.ResultJSON, &row.CreatedAt); err != nil {
			return ExportsPage{}, err
		}
		more, err := page.add(row, func(r *ExportRow, size int) { r.ResultJSON = omittedDocument(size) })
		if err != nil {
			return ExportsPage{}, err
		}
		if !more {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return ExportsPage{}, err
	}
	return ExportsPage{Exports: page.rows, Truncated: page.truncated}, nil
}
