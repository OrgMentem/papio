// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
//
// Package delivery owns the delivery_requests table (ADR-0017 Decision 1):
// the durable, idempotency-keyed record of a document-delivery/ILL request,
// the Decision 3A/3B compiled gate profile and per-request gate, and the
// provider-specific status-poll budget. It never touches HTTP itself —
// internal/illiad is the transport this service will drive in the CLI/daemon
// wiring layer — and it owns no job state; internal/job keeps that, exactly
// as ADR-0017 Decision 1 requires.
package delivery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"papio/internal/config"
	"papio/internal/store"
)

// State is a delivery_requests.state value, mirroring the migration's CHECK
// constraint exactly (ADR-0017 Decision 1).
type State string

const (
	StateOffered        State = "offered"
	StateSubmitted      State = "submitted"
	StatePending        State = "pending"
	StateFulfilled      State = "fulfilled"
	StateDeclined       State = "declined"
	StateCancelled      State = "cancelled"
	StateUnknownOutcome State = "unknown_outcome"
)

func validState(s State) bool {
	switch s {
	case StateOffered, StateSubmitted, StatePending, StateFulfilled, StateDeclined, StateCancelled, StateUnknownOutcome:
		return true
	}
	return false
}

// Request mirrors one delivery_requests row.
type Request struct {
	ID                 int64
	JobID              string
	InstitutionProfile string
	Provider           string
	RequestClass       string
	WorkIdentity       string
	IdempotencyKey     string
	State              State
	ProviderReference  string
	GateProfileDigest  string
	SubmittedAt        string // RFC3339Nano, "" when unset; on an offered row, the POST-attempt marker (see ReserveSubmissionAttempt)
	LastCheckedAt      string
	NextCheckAt        string
	CreatedAt          string
	UpdatedAt          string

	// Poll health bookkeeping (0024_delivery_poll_health.sql). See
	// poll.go's doc comment for the exact semantics of
	// ProviderDisplayStatus vs. ProviderStatusRaw.
	ProviderStatusRaw       string
	ProviderDisplayStatus   string
	LastPollAt              string
	LastSuccessfulPollAt    string
	ConsecutivePollFailures int
	LastPollErrorClass      string
	// NotFoundPropagationRetries counts the 404 propagation retries inside
	// ConsecutivePollFailures (0065_delivery_propagation_retries.sql). It
	// resets wherever that counter resets, so it never exceeds it.
	NotFoundPropagationRetries int
}

// Service is internal/delivery's store-backed entry point: request CRUD,
// the idempotency branch, live-acceptance bookkeeping, and gate events.
type Service struct {
	store *store.Store
	cfg   *config.Config
	// Credentials resolves institution-specific API keys without hydrating cfg.
	Credentials interface {
		InstitutionFor(string) (config.Institution, bool)
	}
	now func() time.Time
	// jitter overrides Poll's default backoff jitter (poll.go); nil uses
	// defaultJitter. Test-only seam, never set by New.
	jitter func(time.Duration) time.Duration
	// beforeRecordSubmissionCommit is a test-only fault-injection seam. It
	// runs after the conditional UPDATE but before Commit, proving rollback
	// cannot expose a partially recorded submission.
	beforeRecordSubmissionCommit func(*sql.Tx) error
	// beforeOrphanCAS is a test-only seam invoked in OrphanIfLive after
	// the initial GetByJobID read but before the guarded CAS write. It
	// lets a test settle the row to a terminal outcome in the window
	// between read and write, proving the CAS does not clobber it.
	beforeOrphanCAS func() error
	// beforeResumeCAS is a test-only seam invoked in Resume after the
	// liveness read but before the guarded bookkeeping write, so a test can
	// settle or orphan the row inside that window.
	beforeResumeCAS func() error
}

// New constructs a Service. now defaults to time.Now when nil.
func New(store *store.Store, cfg *config.Config, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{store: store, cfg: cfg, now: now}
}

// SetRecordSubmissionCommitHookForTest installs a fault hook invoked after
// RecordSubmission's conditional UPDATE and before its transaction commits.
// It exists solely for cross-package tests of rollback and must remain nil in
// production.
func (s *Service) SetRecordSubmissionCommitHookForTest(h func() error) {
	if h == nil {
		s.beforeRecordSubmissionCommit = nil
		return
	}
	s.beforeRecordSubmissionCommit = func(*sql.Tx) error { return h() }
}

// Test-only fault injection seams for per-injection-point atomicity tests.
var (
	beforeUpdateStateTxForTest func() error
	beforeRecordPollTxForTest  func() error
)

func SetBeforeUpdateStateTxForTest(h func() error) { beforeUpdateStateTxForTest = h }
func SetBeforeRecordPollTxForTest(h func() error)  { beforeRecordPollTxForTest = h }

func (s *Service) DB() *sql.DB { return s.store.DB() }

// SetBeforeOrphanCASForTest installs a hook invoked in OrphanIfLive after
// the GetByJobID snapshot but before the CAS UPDATE. Only tests set this.
func (s *Service) SetBeforeOrphanCASForTest(h func() error) {
	s.beforeOrphanCAS = h
}

// IdempotencyKey computes Decision 1's idempotency key: SHA-256 hex over
// institution profile + canonical work identity + provider + request class,
// NUL-separated so no field's content can ever bleed into an adjacent one.
func IdempotencyKey(institutionProfile, workIdentity, provider, requestClass string) string {
	h := sha256.New()
	h.Write([]byte(institutionProfile))
	h.Write([]byte{0})
	h.Write([]byte(workIdentity))
	h.Write([]byte{0})
	h.Write([]byte(provider))
	h.Write([]byte{0})
	h.Write([]byte(requestClass))
	return hex.EncodeToString(h.Sum(nil))
}

// ErrDuplicateRequest reports that Create found a live row already
// occupying the idempotency key. The caller receives that existing row
// alongside this error — Decision 1: "a resubmission attempt for the same
// key must resolve against the existing row, never open a second one."
var ErrDuplicateRequest = errors.New("delivery: a request already exists for this idempotency key")

// ErrRequestNotLive reports that Resume was asked to act on a request
// whose state is not submitted/pending — there is no live poll schedule
// to resume. The caller receives the unmodified row alongside this error
// so it can report the actual state without a second fetch.
var ErrRequestNotLive = errors.New("delivery: request is not live (submitted or pending)")

// CreateRequest is Create's input. State defaults to StateOffered when
// empty — the row a compiled-prefill route occupies before any live
// submission exists.
type CreateRequest struct {
	JobID              string
	InstitutionProfile string
	Provider           string
	RequestClass       string
	WorkIdentity       string
	State              State
	ProviderReference  string
	GateProfileDigest  string
}

// Create inserts a new delivery_requests row, keyed by IdempotencyKey. If a
// row already occupies that key, Create returns the existing row and
// ErrDuplicateRequest — never a second row. In either case it pins the
// calling job to the resolved request.
func (s *Service) Create(ctx context.Context, req CreateRequest) (*Request, error) {
	state := req.State
	if state == "" {
		state = StateOffered
	}
	if !validState(state) {
		return nil, fmt.Errorf("delivery: invalid initial state %q", state)
	}
	key := IdempotencyKey(req.InstitutionProfile, req.WorkIdentity, req.Provider, req.RequestClass)
	now := store.Now()
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO delivery_requests
			(job_id, institution_profile, provider, request_class, work_identity, idempotency_key,
			 state, provider_reference, gate_profile_digest, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.JobID, req.InstitutionProfile, req.Provider, req.RequestClass, req.WorkIdentity, key,
		string(state), req.ProviderReference, req.GateProfileDigest, now, now)
	if err != nil {
		return nil, fmt.Errorf("inserting delivery request: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	var request *Request
	if affected == 0 {
		request, err = scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestColumns+` FROM delivery_requests WHERE idempotency_key = ?`, key))
		if err != nil {
			return nil, fmt.Errorf("delivery: idempotency key %s reported a conflict but no row was found: %w", key, err)
		}
	} else {
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		request, err = scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestColumns+` FROM delivery_requests WHERE id = ?`, id))
		if err != nil {
			return nil, err
		}
	}
	if err := s.bindJobToRequestTx(ctx, tx, req.JobID, request.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if affected == 0 {
		return request, ErrDuplicateRequest
	}
	return request, nil
}

// scanner is satisfied by both *sql.Row and *sql.Rows, letting Lookup, Get,
// and any future list query share one row decoder.
type scanner interface {
	Scan(dest ...any) error
}

var requestColumns = `id, job_id, institution_profile, provider, request_class, work_identity, idempotency_key,
	state, provider_reference, gate_profile_digest, submitted_at, last_checked_at, next_check_at, created_at, updated_at,
	provider_status_raw, provider_display_status, last_poll_at, last_successful_poll_at, consecutive_poll_failures, last_poll_error_class,
	not_found_propagation_retries`

var joinedRequestColumns = `delivery_requests.id, delivery_requests.job_id, delivery_requests.institution_profile,
	delivery_requests.provider, delivery_requests.request_class, delivery_requests.work_identity, delivery_requests.idempotency_key,
	delivery_requests.state, delivery_requests.provider_reference, delivery_requests.gate_profile_digest,
	delivery_requests.submitted_at, delivery_requests.last_checked_at, delivery_requests.next_check_at,
	delivery_requests.created_at, delivery_requests.updated_at, delivery_requests.provider_status_raw,
	delivery_requests.provider_display_status, delivery_requests.last_poll_at, delivery_requests.last_successful_poll_at,
	delivery_requests.consecutive_poll_failures, delivery_requests.last_poll_error_class,
	delivery_requests.not_found_propagation_retries`

func scanRequest(row scanner) (*Request, error) {
	var r Request
	var state string
	var submittedAt, lastCheckedAt, nextCheckAt sql.NullString
	var providerStatusRaw, providerDisplayStatus, lastPollAt, lastSuccessfulPollAt, lastPollErrorClass sql.NullString
	if err := row.Scan(
		&r.ID, &r.JobID, &r.InstitutionProfile, &r.Provider, &r.RequestClass, &r.WorkIdentity, &r.IdempotencyKey,
		&state, &r.ProviderReference, &r.GateProfileDigest,
		&submittedAt, &lastCheckedAt, &nextCheckAt, &r.CreatedAt, &r.UpdatedAt,
		&providerStatusRaw, &providerDisplayStatus, &lastPollAt, &lastSuccessfulPollAt, &r.ConsecutivePollFailures, &lastPollErrorClass,
		&r.NotFoundPropagationRetries,
	); err != nil {
		return nil, err
	}
	r.State = State(state)
	r.SubmittedAt = submittedAt.String
	r.LastCheckedAt = lastCheckedAt.String
	r.NextCheckAt = nextCheckAt.String
	r.ProviderStatusRaw = providerStatusRaw.String
	r.ProviderDisplayStatus = providerDisplayStatus.String
	r.LastPollAt = lastPollAt.String
	r.LastSuccessfulPollAt = lastSuccessfulPollAt.String
	r.LastPollErrorClass = lastPollErrorClass.String
	return &r, nil
}

// Lookup returns the row for an idempotency key, or (nil, nil) when none
// exists.
func (s *Service) Lookup(ctx context.Context, idempotencyKey string) (*Request, error) {
	row := s.store.DB().QueryRowContext(ctx, `SELECT `+requestColumns+` FROM delivery_requests WHERE idempotency_key = ?`, idempotencyKey)
	r, err := scanRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Get returns the row by primary key, or (nil, nil) when none exists.
func (s *Service) Get(ctx context.Context, id int64) (*Request, error) {
	row := s.store.DB().QueryRowContext(ctx, `SELECT `+requestColumns+` FROM delivery_requests WHERE id = ?`, id)
	r, err := scanRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// GetByJobID resolves the request pinned by jobs.delivery_request_id. It does
// not search delivery_requests.job_id: that historical containment lookup
// would reintroduce mutable-identity fallback semantics.
func (s *Service) GetByJobID(ctx context.Context, jobID string) (*Request, error) {
	row := s.store.DB().QueryRowContext(ctx, `
		SELECT `+joinedRequestColumns+`
		FROM jobs
		JOIN delivery_requests ON delivery_requests.id = jobs.delivery_request_id
		WHERE jobs.id = ?`, jobID)
	r, err := scanRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// BindJobToRequest pins a job to a resolved delivery request. It changes no
// job state and exists so the app route can retain global-key deduplication
// for a newly routed job.
func (s *Service) BindJobToRequest(ctx context.Context, jobID string, requestID int64) error {
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.bindJobToRequestTx(ctx, tx, jobID, requestID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) bindJobToRequestTx(ctx context.Context, tx *sql.Tx, jobID string, requestID int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET delivery_request_id = ? WHERE id = ?`, requestID, jobID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("delivery: job %q not found while pinning request %d", jobID, requestID)
	}
	return nil
}

// ListRecoverable returns the first page of offered rows and live requests
// whose cancelled owner can no longer poll them.
func (s *Service) ListRecoverable(ctx context.Context, limit int) ([]*Request, error) {
	return s.ListRecoverableAfter(ctx, 0, limit)
}

// ListRecoverableAfter returns recoverable rows with IDs greater than afterID.
// The cursor lets maintenance page past held/capped rows instead of allowing
// an old row to occupy the leading page forever.
func (s *Service) ListRecoverableAfter(ctx context.Context, afterID int64, limit int) ([]*Request, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.store.DB().QueryContext(ctx,
		`SELECT `+requestColumns+`
		 FROM delivery_requests
		 WHERE id > ? AND (
		   (state = ? AND provider_reference = '')
		   OR (state IN ('submitted','pending') AND EXISTS (
		     SELECT 1 FROM jobs
		     WHERE jobs.id = delivery_requests.job_id AND jobs.state = 'cancelled'
		   ))
		 )
		 ORDER BY id ASC LIMIT ?`, afterID, string(StateOffered), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Request
	for rows.Next() {
		req, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// stampsSubmittedAt reports whether entering state makes the request live at
// the provider. Pending counts as well as submitted: confirm-exists adopts a
// request the operator saw at the institution straight into pending, and that
// request must count toward the monthly cap like any other.
func stampsSubmittedAt(state State) bool {
	return state == StateSubmitted || state == StatePending
}

// UpdateState transitions a row's state unconditionally. Entering a live
// state (submitted or pending) stamps submitted_at the first time only
// (COALESCE), so a later re-observation of the same live request never resets
// the cap-counting anchor.
//
// It is UNCONDITIONAL: the UPDATE is keyed by id alone. That makes it wrong
// for any transition decided from a prior read, because the row can move
// between the read and this write — a `papio delivery cancel` that read
// `offered` could overwrite the `submitted` state a concurrent
// submitToProvider had just committed for a live provider transaction. Use
// UpdateStateFrom for those. TestProductionUsesExpectedStateTransitions
// keeps production callers off this method.
func (s *Service) UpdateState(ctx context.Context, id int64, state State) error {
	if !validState(state) {
		return fmt.Errorf("delivery: invalid state %q", state)
	}
	now := store.FormatTime(s.now())
	if stampsSubmittedAt(state) {
		_, err := s.store.DB().ExecContext(ctx, `
			UPDATE delivery_requests
			SET state = ?, updated_at = ?, submitted_at = COALESCE(submitted_at, ?)
			WHERE id = ?`, string(state), now, now, id)
		return err
	}
	_, err := s.store.DB().ExecContext(ctx, `UPDATE delivery_requests SET state = ?, updated_at = ? WHERE id = ?`, string(state), now, id)
	return err
}

// UpdateStateFrom is UpdateState's compare-and-swap form: the UPDATE applies
// only while the row still holds `from`. applied=false means the row moved
// after the caller read it, and the caller MUST re-read and re-decide rather
// than assume its transition happened.
//
// This is the only safe transition for a decision made from an earlier read.
// The provider submission path is the reason: submitToProvider sends the
// irreversible provider request while the row is still `offered`, and only
// then CAS-records `submitted`. An unconditional cancel landing in that
// window reports success to the operator while the institution continues
// fulfilling a request papio has locally marked cancelled.
func (s *Service) UpdateStateFrom(ctx context.Context, id int64, from, to State) (bool, error) {
	if !validState(to) {
		return false, fmt.Errorf("delivery: invalid state %q", to)
	}
	if !validState(from) {
		return false, fmt.Errorf("delivery: invalid expected state %q", from)
	}
	now := store.FormatTime(s.now())
	query := `UPDATE delivery_requests SET state = ?, updated_at = ? WHERE id = ? AND state = ?`
	args := []any{string(to), now, id, string(from)}
	if stampsSubmittedAt(to) {
		query = `
			UPDATE delivery_requests
			SET state = ?, updated_at = ?, submitted_at = COALESCE(submitted_at, ?)
			WHERE id = ? AND state = ?`
		args = []any{string(to), now, now, id, string(from)}
	}
	res, err := s.store.DB().ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpdateStateTx and RecordPollTx are transaction-threaded variants that let
// a caller group several delivery row mutations with human-action and job
// transitions in one atomic commit. Callers MUST commit/rollback the tx
// themselves.
func (s *Service) _updateStateTxHook() error {
	if beforeUpdateStateTxForTest != nil {
		return beforeUpdateStateTxForTest()
	}
	return nil
}
func (s *Service) _recordPollTxHook() error {
	if beforeRecordPollTxForTest != nil {
		return beforeRecordPollTxForTest()
	}
	return nil
}

func (s *Service) UpdateStateTx(ctx context.Context, tx *sql.Tx, id int64, state State) error {
	if err := s._updateStateTxHook(); err != nil {
		return err
	}
	if !validState(state) {
		return fmt.Errorf("delivery: invalid state %q", state)
	}
	now := store.FormatTime(s.now())
	if stampsSubmittedAt(state) {
		_, err := tx.ExecContext(ctx, `
			UPDATE delivery_requests
			SET state = ?, updated_at = ?, submitted_at = COALESCE(submitted_at, ?)
			WHERE id = ?`, string(state), now, now, id)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE delivery_requests SET state = ?, updated_at = ? WHERE id = ?`, string(state), now, id)
	return err
}

func (s *Service) RecordPollTx(ctx context.Context, tx *sql.Tx, id int64, providerReference string, nextCheckAt time.Time) error {
	if err := s._recordPollTxHook(); err != nil {
		return err
	}
	now := store.Now()
	next := store.FormatTime(nextCheckAt)
	// A corrected reference must release its reconciliation park, including
	// an early wake before the next provider check can clear poll failures.
	_, err := tx.ExecContext(ctx, `
		UPDATE delivery_requests
		SET provider_reference = ?, last_checked_at = ?, next_check_at = ?, updated_at = ?,
		    consecutive_poll_failures = CASE WHEN last_poll_error_class = ? THEN 0 ELSE consecutive_poll_failures END,
		    not_found_propagation_retries = CASE WHEN last_poll_error_class = ? THEN 0 ELSE not_found_propagation_retries END,
		    last_poll_error_class = CASE WHEN last_poll_error_class = ? THEN '' ELSE last_poll_error_class END
		WHERE id = ?`, providerReference, now, next, now,
		PollErrorClassInvalidReference, PollErrorClassInvalidReference, PollErrorClassInvalidReference, id)
	return err
}

// RecordPoll updates a row's provider reference and poll bookkeeping after
// a status check: last_checked_at becomes now, next_check_at becomes the
// caller-supplied schedule (typically NextCheck's result).
func (s *Service) RecordPoll(ctx context.Context, id int64, providerReference string, nextCheckAt time.Time) error {
	now := store.Now()
	next := store.FormatTime(nextCheckAt)
	_, err := s.store.DB().ExecContext(ctx, `
		UPDATE delivery_requests
		SET provider_reference = ?, last_checked_at = ?, next_check_at = ?, updated_at = ?
		WHERE id = ?`, providerReference, now, next, now, id)
	return err
}

// RecordSubmission atomically commits the local representation of a successful
// provider submission. The compare-and-swap guard only permits the transition
// from an offered row with no provider reference; a zero-row match is returned
// without error because another writer already recorded or resolved the
// request. Callers holding a different provider reference must preserve it as
// a duplicate-submission conflict rather than treating the false result as
// an ordinary no-op.
//
// The boolean reports whether this call won the CAS and never overwrites the
// reference another writer recorded.
func (s *Service) RecordSubmission(ctx context.Context, id int64, providerReference string, nextCheckAt time.Time) (bool, error) {
	if providerReference == "" {
		return false, errors.New("delivery: provider reference is required")
	}
	now := store.FormatTime(s.now())
	next := store.FormatTime(nextCheckAt)
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Only resolving legitimately owns an in-flight submission; every other
	// job state is either not dispatchable or cannot guarantee a poll consumer.
	res, err := tx.ExecContext(ctx, `
		UPDATE delivery_requests
		SET state = ?, provider_reference = ?, submitted_at = COALESCE(submitted_at, ?),
		    last_checked_at = ?, next_check_at = ?, updated_at = ?
		WHERE id = ? AND state = ? AND provider_reference = ''
		  AND EXISTS (
			SELECT 1 FROM jobs
			WHERE jobs.id = delivery_requests.job_id
			  AND jobs.state = 'resolving'
		  )`,
		string(StateSubmitted), providerReference, now, now, next, now, id, string(StateOffered))
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		_ = tx.Rollback()
		log.Printf("papio: delivery submission row %d CAS did not match; another writer recorded or resolved it", id)
		return false, nil
	}

	if s.beforeRecordSubmissionCommit != nil {
		if err := s.beforeRecordSubmissionCommit(tx); err != nil {
			_ = tx.Rollback()
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// ReassignOfferedRequest atomically transfers ownership of an offered delivery
// request from its original job to the submitting job. It succeeds only when
// the row is still offered with an empty provider reference and still owned
// by oldJobID. The old job releases its pointer and the new job pins this row
// in the same transaction.
//
// The offered/empty-reference state alone does not prove the provider never
// received a POST: the old owner may have sent one whose response never
// arrived. The caller MUST consult the old owner's durable submission-failure
// classification before POSTing against the re-owned row and reconcile the
// shared idempotency token first unless the prior outcome is proven
// pre-send (or no attempt was ever recorded).
func (s *Service) ReassignOfferedRequest(ctx context.Context, id int64, newJobID, oldJobID string) (bool, error) {
	if newJobID == "" || oldJobID == "" {
		return false, errors.New("delivery: job ids required for reassignment")
	}
	if newJobID == oldJobID {
		row, err := s.Get(ctx, id)
		if err != nil {
			return false, err
		}
		if row == nil || row.State != StateOffered || row.ProviderReference != "" || row.JobID != oldJobID {
			return false, nil
		}
		return true, s.BindJobToRequest(ctx, newJobID, id)
	}
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.FormatTime(s.now())
	res, err := tx.ExecContext(ctx, `
		UPDATE delivery_requests
		SET job_id = ?, updated_at = ?
		WHERE id = ? AND state = ? AND provider_reference = '' AND job_id = ?`,
		newJobID, now, id, string(StateOffered), oldJobID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET delivery_request_id = NULL WHERE id = ? AND delivery_request_id = ?`, oldJobID, id); err != nil {
		return false, err
	}
	if err := s.bindJobToRequestTx(ctx, tx, newJobID, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// ReserveSubmissionAttempt durably records that a provider POST for row id is
// about to be sent, and is the gate that POST must pass. It stamps the
// submitted_at attempt marker only while it is unset, the row is still
// `offered` with no provider reference, and its owning job is still
// `resolving`. The caller MUST NOT POST when it returns false: another
// caller reserved the attempt, the request was cancelled or resolved, or
// it lost its resolving owner.
//
// The marker is what lets cancel and orphan checks treat an offered row as
// possibly live without reading the owning job's event stream, and what makes
// an attempt whose response never arrived count toward the monthly cap.
func (s *Service) ReserveSubmissionAttempt(ctx context.Context, id int64) (bool, error) {
	now := store.FormatTime(s.now())
	res, err := s.store.DB().ExecContext(ctx, `
		UPDATE delivery_requests
		SET submitted_at = ?, updated_at = ?
		WHERE id = ? AND state = ? AND provider_reference = '' AND submitted_at IS NULL
		  AND EXISTS (
			SELECT 1 FROM jobs
			WHERE jobs.id = delivery_requests.job_id
			  AND jobs.state = 'resolving'
		  )`, now, now, id, string(StateOffered))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ReleaseSubmissionAttempt clears the attempt marker after a failure proven to
// have happened before any byte of the POST left the process. Never call it
// for an ambiguous outcome. It only touches a row that is still offered with
// no provider reference.
func (s *Service) ReleaseSubmissionAttempt(ctx context.Context, id int64) error {
	_, err := s.store.DB().ExecContext(ctx, `
		UPDATE delivery_requests
		SET submitted_at = NULL, updated_at = ?
		WHERE id = ? AND state = ? AND provider_reference = ''`,
		store.FormatTime(s.now()), id, string(StateOffered))
	return err
}

// Resume clears a live (submitted/pending) request's poll-failure
// bookkeeping — consecutive_poll_failures, last_poll_error_class, and
// next_check_at — including a contract-drift park at
// pollDisabledDelay (internal/delivery/poll.go, effectively "until an
// operator intervenes"). It never changes state or any successful-poll
// column: only an actual provider response ever does that (the same
// invariant recordPollFailure's own discipline already protects).
//
// This alone does not force papio to poll again — Poll is a no-op until
// NextCheckAt is due, and the row's own next_check_at governs that, not
// the driving job's retry_at — so an operator combines this with
// `papio jobs retry <job-id>` (jobs.Retry) to actually wake the job and
// retry now. Splitting the two matters: `jobs retry` alone previously
// re-parked silently on the still-future next_check_at Poll no-op'd
// against, with no operator-visible recovery path at all for a
// contract-drift park (delivery.cancel refuses a live row, and
// confirm-exists/confirm-absent both require an open document_delivery
// human action a live submitted/pending row never has).
//
// Returns (row, ErrRequestNotLive) — never a bare error — when id names a
// row whose state is not live, so callers can report a structured refusal
// instead of propagating a raw error. Returns (nil, nil) when no row with
// this id exists.
//
// The write is a compare-and-swap on the live states, the same discipline
// OrphanIfLive follows: a row settled or orphaned between the read and the
// write is reported as not live rather than having its bookkeeping reset
// and being reported as resumed.
func (s *Service) Resume(ctx context.Context, id int64) (*Request, error) {
	for {
		row, err := s.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, nil
		}
		if row.State != StateSubmitted && row.State != StatePending {
			return row, ErrRequestNotLive
		}
		if s.beforeResumeCAS != nil {
			if err := s.beforeResumeCAS(); err != nil {
				return nil, err
			}
		}
		now := store.FormatTime(s.now())
		res, err := s.store.DB().ExecContext(ctx, `
			UPDATE delivery_requests
			SET consecutive_poll_failures = 0, not_found_propagation_retries = 0, last_poll_error_class = NULL,
			    next_check_at = ?, updated_at = ?
			WHERE id = ? AND state IN ('submitted','pending')`, now, now, id)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n > 0 {
			return s.Get(ctx, id)
		}
		// The row left the live states after the read; re-read so the
		// refusal names the state it is in now.
	}
}

// BranchDecision is the idempotency branch Decision 3B evaluates before the
// per-request gate: "no existing row → evaluate the gate; submitted/pending
// → join and poll; fulfilled → fetch, adopt, validate; unknown_outcome →
// reconcile; declined/cancelled → apply the explicit resubmission policy."
type BranchDecision string

const (
	BranchEvaluateGate       BranchDecision = "evaluate_gate"
	BranchJoinPoll           BranchDecision = "join_poll"
	BranchAdoptFulfilled     BranchDecision = "adopt_fulfilled"
	BranchReconcile          BranchDecision = "reconcile"
	BranchResubmissionPolicy BranchDecision = "resubmission_policy"
)

// Branch implements Decision 3B's idempotency branch for the given key,
// evaluated strictly before the per-request gate (the former condition 8,
// "not already submitted", was a state-machine bug, not a gate condition).
//
// Prefer BranchForJob wherever a job is in hand. A key alone cannot see a row
// the same job owns under a DIFFERENT key.
func (s *Service) Branch(ctx context.Context, key string) (BranchDecision, *Request, error) {
	row, err := s.Lookup(ctx, key)
	if err != nil {
		return "", nil, err
	}
	if row == nil {
		return BranchEvaluateGate, nil, nil
	}
	return branchForRow(row), row, nil
}

// BranchForJob resolves the branch from the request pinned on the job. It
// never accepts a recomputed key and never falls back through
// delivery_requests.job_id. That makes resolver promotion unable to change
// which request governs an already-routed job.
func (s *Service) BranchForJob(ctx context.Context, jobID string) (BranchDecision, *Request, error) {
	row, err := s.GetByJobID(ctx, jobID)
	if err != nil {
		return "", nil, err
	}
	if row == nil {
		return BranchEvaluateGate, nil, nil
	}
	return branchForRow(row), row, nil
}

// branchForRow maps an existing row's state onto its Decision 3B branch.
func branchForRow(row *Request) BranchDecision {
	switch row.State {
	case StateSubmitted, StatePending:
		return BranchJoinPoll
	case StateFulfilled:
		return BranchAdoptFulfilled
	case StateUnknownOutcome:
		return BranchReconcile
	case StateDeclined, StateCancelled:
		return BranchResubmissionPolicy
	default:
		// StateOffered: the row exists (occupying the idempotency key) but
		// no live submission was ever attempted — the gate previously
		// routed to prefill/enrich_then_prefill. The ADR's branch table
		// (Decision 3B) does not name this state explicitly; treating it
		// like "no existing row" for gating purposes is the only reading
		// consistent with the ADR ("no live subscription-provider request"
		// exists yet) while Create's duplicate-key rejection still stops a
		// second row: a caller re-evaluating gets a fresh verdict (an
		// acceptance recorded since the last offer, say), but any create it
		// attempts resolves onto this same row.
		return BranchEvaluateGate
	}
}

// SubmittedThisMonth counts requests this institution profile has actually
// submitted to provider within the current UTC month (Decision 3B
// condition 7's cap headroom check). It counts by submitted_at, not current
// state, so a request that later moved to fulfilled/declined/unknown_outcome
// still counts against the month it was submitted in. Both the lower bound
// (first of this month) and upper bound (first of next month) are applied
// so a row submitted in a later month never bleeds into an earlier month's
// count.
func (s *Service) SubmittedThisMonth(ctx context.Context, institutionProfile, provider string) (int, error) {
	now := s.now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, 0)
	var count int
	err := s.store.DB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM delivery_requests
		WHERE institution_profile = ? AND provider = ?
		  AND submitted_at IS NOT NULL AND submitted_at >= ? AND submitted_at < ?`,
		institutionProfile, provider,
		store.FormatTime(monthStart), store.FormatTime(monthEnd)).Scan(&count)
	return count, err
}

// ResolveGateProfile is the store-aware wrapper around the pure
// CompileGateProfile: it compiles the static profile, then folds in the
// real, store-backed live-acceptance fact CompileGateProfile can never
// itself observe.
func (s *Service) ResolveGateProfile(ctx context.Context, profileName string, inst config.Institution) (GateProfile, error) {
	profile := CompileGateProfile(inst, profileName)
	if profile.Provider == "" {
		return profile, nil
	}
	accepted, err := s.HasLiveAcceptance(ctx, profileName, profile.Provider)
	if err != nil {
		return GateProfile{}, err
	}
	return profile.WithLiveAcceptance(accepted), nil
}

// ResolveGateProfileFor is ResolveGateProfile's config-driven convenience:
// it resolves profileName through the Service's own configuration before
// folding in live acceptance, so callers that only have a profile name
// (the CLI, the poller) never need to thread an Institution through by hand.
func (s *Service) ResolveGateProfileFor(ctx context.Context, profileName string) (GateProfile, error) {
	inst, ok := s.cfg.InstitutionFor(profileName)
	if s.Credentials != nil {
		inst, ok = s.Credentials.InstitutionFor(profileName)
	}
	// InstitutionFor's ok-flag keys on the OpenURL base, but a document-
	// delivery route needs no OpenURL base to exist (the app reaches the
	// delivery path without one). A profile whose only institutional fact
	// is its document_delivery block is still a real profile here.
	if !ok && inst.DocumentDelivery == nil {
		return GateProfile{ProfileName: profileName, Class: GateClassInvalid, Blockers: []Blocker{{
			Code:     BlockerInstitutionPolicyUnknown,
			Evidence: "no institution profile named " + quote(profileName) + " is configured",
		}}}, nil
	}
	return s.ResolveGateProfile(ctx, profileName, inst)
}

// eventKindLiveAcceptance is the global (job-less) event kind
// RecordLiveAcceptance appends. ADR-0017 Decision 3C already names this
// concept as an event, not a row: "papio doctor ... never records
// live-accepted without the Decision 3A acceptance event."
//
// Persistence choice (Decision 3A): delivery_requests.job_id is NOT NULL
// REFERENCES jobs(id), so a live-acceptance marker — which has no
// associated job — cannot live there without fabricating a job row, which
// would be exactly the table abuse the ADR warns against. The schema (as of
// migrations 0001-0022) has no settings/meta/kv table either. events.job_id
// carries no NOT NULL or foreign-key constraint (0001_init.sql) and
// store.AppendEvent already accepts an empty jobID as a global event, so the
// existing append-only events table is the least-invasive durable home:
// exactly the "acceptance event" Decision 3C's own language names.
const eventKindLiveAcceptance = "delivery.live_acceptance_recorded"

type liveAcceptanceDetail struct {
	InstitutionProfile string `json:"institution_profile"`
	Provider           string `json:"provider"`
}

// RecordLiveAcceptance durably records that one supervised submit-and-
// reconcile against the real deployment completed under the institution's
// authority (Decision 3A's third hard rule). Wiring an operator-facing
// trigger for this call is Phase C's CLI/doctor concern; this is the
// storage primitive it will call.
func (s *Service) RecordLiveAcceptance(ctx context.Context, profileName, provider string) error {
	return s.store.AppendEvent(ctx, "", eventKindLiveAcceptance, map[string]any{
		"institution_profile": profileName,
		"provider":            provider,
	})
}

// HasLiveAcceptance reports whether RecordLiveAcceptance has ever fired for
// this institution profile + provider pair.
func (s *Service) HasLiveAcceptance(ctx context.Context, profileName, provider string) (bool, error) {
	rows, err := s.store.DB().QueryContext(ctx, `SELECT detail_json FROM events WHERE kind = ?`, eventKindLiveAcceptance)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var detail liveAcceptanceDetail
		if err := json.Unmarshal([]byte(raw), &detail); err != nil {
			continue
		}
		if detail.InstitutionProfile == profileName && detail.Provider == provider {
			return true, rows.Err()
		}
	}
	return false, rows.Err()
}

// GateEvaluated is the redaction-safe summary of one Decision 3B gate
// evaluation, persisted so `papio delivery get` and `jobs get_v3` can
// explain why a nominally auto-capable profile did or did not submit.
type GateEvaluated struct {
	ProfileClass  GateClass
	ProfileDigest string
	Decision      Decision
	// FulfillmentChannel snapshots GateProfile.FulfillmentChannel at
	// evaluation time (2026-08-07 ADR-0017 amendment): "" or
	// FulfillmentChannelPatronWeb. Recorded alongside the submission
	// verdict so `papio delivery get`/`jobs get_v3` can distinguish
	// submission-auto from end-to-end-auto without recomputing against a
	// since-edited profile.
	FulfillmentChannel string
}

const eventKindGateEvaluated = "delivery.gate_evaluated"

// AppendGateEvent writes one delivery.gate_evaluated event: profile class,
// profile digest, decision, and blockers — never patron_ref, api_key, or
// any other secret/redacted field (ADR-0017 Decision 3B).
func (s *Service) AppendGateEvent(ctx context.Context, jobID string, evt GateEvaluated) error {
	return s.store.AppendEvent(ctx, jobID, eventKindGateEvaluated, map[string]any{
		"profile_class":       string(evt.ProfileClass),
		"profile_digest":      evt.ProfileDigest,
		"decision":            string(evt.Decision.Action),
		"blockers":            evt.Decision.Blockers,
		"fulfillment_channel": evt.FulfillmentChannel,
	})
}

const eventKindOrphaned = "delivery.orphaned"

// MarkSubmissionAttempted stamps the attempt marker on an offered row without
// the resolving-owner predicate. It backfills rows an earlier daemon left with
// an ambiguous submission outcome but no marker, so the same cancel and orphan
// checks cover them.
func (s *Service) MarkSubmissionAttempted(ctx context.Context, id int64) error {
	now := store.FormatTime(s.now())
	_, err := s.store.DB().ExecContext(ctx, `
		UPDATE delivery_requests
		SET submitted_at = COALESCE(submitted_at, ?), updated_at = ?
		WHERE id = ? AND state = ? AND provider_reference = ''`,
		now, now, id, string(StateOffered))
	return err
}

// CancelUnattempted cancels an offered row only while no provider POST was
// ever reserved for it. applied=false means the row moved or carries the
// attempt marker; the caller MUST re-read and answer for the state it finds,
// never report a cancellation. Unlike UpdateStateFrom, the attempt-marker
// predicate shares the UPDATE, so it cannot overwrite a row whose POST
// reservation committed after the caller's read.
func (s *Service) CancelUnattempted(ctx context.Context, id int64) (bool, error) {
	res, err := s.store.DB().ExecContext(ctx, `
		UPDATE delivery_requests
		SET state = ?, updated_at = ?
		WHERE id = ? AND state = ? AND provider_reference = '' AND submitted_at IS NULL`,
		string(StateCancelled), store.FormatTime(s.now()), id, string(StateOffered))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SubmissionMayBeLive reports whether a provider POST may have been sent for
// an offered row that holds no provider reference.
func (r *Request) SubmissionMayBeLive() bool {
	return r != nil && r.State == StateOffered && r.ProviderReference == "" && r.SubmittedAt != ""
}

// OrphanIfLive reconciles jobID's delivery_requests row when the job that
// was driving it is cancelled, or its document_delivery action is
// dismissed: papio stops polling that job entirely, so a row still
// submitted/pending would otherwise look like it is still being watched
// when nothing will ever check on it again. Only a genuinely live row is
// touched — an offered row that never had a POST reserved (no vendor request
// exists yet), fulfilled, declined, cancelled, and already-unknown_outcome
// rows need no compensation, and a job with no delivery row at all is a
// no-op. An offered row carrying the submission-attempt marker is live for
// this purpose: its POST may have reached the provider with the response
// lost, so it becomes unknown_outcome like a submitted row. The request itself is
// untouched at the provider; this only marks papio's own record honestly,
// so reconciliation (`papio delivery get`/confirm-exists/confirm-absent)
// is the way an operator picks it back up, exactly as an automatic poll
// finding an unrecoverable outcome already uses unknown_outcome for.
//
// The orphan write is a compare-and-swap following the same discipline
// persistPollSuccess documents in poll.go ("the UPDATE only applies WHERE
// state/next_check_at still match what this call originally read"): the
// UPDATE requires the expected owner to remain terminal and the request to
// remain submitted, pending, or attempted offered. Reassignment, owner revival,
// or settlement between the read and write therefore leaves the request
// untouched. The orphaned event appends inside the same transaction, so a
// lost CAS leaves no duplicate event and returns nil as a successful no-op.
func (s *Service) OrphanIfLive(ctx context.Context, jobID, cause string) error {
	req, err := s.GetByJobID(ctx, jobID)
	if err != nil || req == nil {
		return err
	}
	if req.State != StateSubmitted && req.State != StatePending && !req.SubmissionMayBeLive() {
		return nil
	}
	if s.beforeOrphanCAS != nil {
		if err := s.beforeOrphanCAS(); err != nil {
			return err
		}
	}
	now := store.FormatTime(s.now())
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE delivery_requests SET state = ?, updated_at = ?
		 WHERE id = ? AND job_id = ?
		   AND (state IN ('submitted','pending')
		        OR (state = 'offered' AND provider_reference = '' AND submitted_at IS NOT NULL))
		   AND EXISTS (
		     SELECT 1 FROM jobs WHERE jobs.id = delivery_requests.job_id
		       AND jobs.state IN ('ready','imported','unavailable','failed','cancelled')
		   )`,
		string(StateUnknownOutcome), now, req.ID, jobID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// The request or its owner changed — nothing to orphan.
		return nil
	}
	data, err := json.Marshal(map[string]any{
		"delivery_request_id": req.ID,
		"cause":               cause,
	})
	if err != nil {
		return err
	}
	var job any
	if jobID != "" {
		job = jobID
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, ?, ?)`,
		job, now, eventKindOrphaned, string(data)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// LatestGateEvent returns the most recently recorded delivery.gate_evaluated
// verdict for jobID, or (nil, nil) when the job has never been gated. Reading
// the recorded event rather than recomputing EvaluateGate against current
// configuration is deliberate: `jobs.get_v3` and `delivery.get` explain the
// decision papio actually made, which a live recompute could silently
// disagree with after a profile edit.
func (s *Service) LatestGateEvent(ctx context.Context, jobID string) (*GateEvaluated, error) {
	var detailJSON string
	err := s.store.DB().QueryRowContext(ctx,
		`SELECT detail_json FROM events WHERE job_id = ? AND kind = ? ORDER BY seq DESC LIMIT 1`,
		jobID, eventKindGateEvaluated).Scan(&detailJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var detail struct {
		ProfileClass       string   `json:"profile_class"`
		ProfileDigest      string   `json:"profile_digest"`
		Decision           string   `json:"decision"`
		Blockers           []string `json:"blockers"`
		FulfillmentChannel string   `json:"fulfillment_channel"`
	}
	if err := json.Unmarshal([]byte(detailJSON), &detail); err != nil {
		return nil, fmt.Errorf("decoding gate event: %w", err)
	}
	return &GateEvaluated{
		ProfileClass:       GateClass(detail.ProfileClass),
		ProfileDigest:      detail.ProfileDigest,
		Decision:           Decision{Action: Action(detail.Decision), Blockers: detail.Blockers},
		FulfillmentChannel: detail.FulfillmentChannel,
	}, nil
}

// Digest is a stable, keyed fingerprint of the compiled profile, recorded as
// delivery_requests.gate_profile_digest so a later profile recompile never
// gets silently misattributed to an older decision (0021_delivery_requests.sql).
//
// The key is the credential fingerprint, not the credential itself. The
// unattended-submission path requires that high-entropy credential, so a
// credential rotation necessarily invalidates recorded consent. Profiles
// without a credential use a fixed domain key; they cannot compile
// auto_capable, so this weaker fallback is advisory rather than an
// authorization and never permits submission.
func (p GateProfile) Digest() string {
	key := []byte(p.CredentialFingerprint)
	if len(key) == 0 {
		key = []byte("papio:delivery:gate-profile:v2")
	}
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "v2\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%t\x00%t\x00%s\x00%d\x00%s",
		p.Class, p.Provider, p.ProviderEndpoint, p.ReferenceField,
		p.SubmitPolicy, p.PatronFeePolicy, p.PatronMappingFingerprint,
		p.MonthlyRequestCap, p.RequiresOperatorStep, p.LiveAccepted,
		p.CredentialFingerprint, p.StatusPollMinutes, p.FulfillmentChannel)
	configured := append([]string(nil), p.RequestClasses...)
	sort.Strings(configured)
	for _, c := range configured {
		fmt.Fprintf(h, "\x00configured:%s", c)
	}
	supported := make([]string, 0, len(p.SupportedRequestClasses))
	for c := range p.SupportedRequestClasses {
		supported = append(supported, c)
	}
	sort.Strings(supported)
	for _, c := range supported {
		fmt.Fprintf(h, "\x00supported:%s", c)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// defaultStatusPollMinutes is used when a profile's status_poll_minutes is
// 0 (config's documented default resolution).
const defaultStatusPollMinutes = 60

// maxPollInterval bounds NextCheck's backoff (Decision 4's separate poll
// budget, never the ordinary resolver/HTTP retry budget).
const maxPollInterval = 24 * time.Hour

// NextCheck computes the next scheduler-visible poll time for a pending
// delivery request: bounded exponential backoff (statusPollMinutes * 2^attempt,
// capped at maxPollInterval) on the provider's own status-poll budget
// (ADR-0017 Decision 1/4). attempt is the number of polls already made
// (0 for the first scheduled check).
func NextCheck(now time.Time, attempt int, statusPollMinutes int) time.Time {
	base := statusPollMinutes
	if base <= 0 {
		base = defaultStatusPollMinutes
	}
	if attempt < 0 {
		attempt = 0
	}
	shift := attempt
	if shift > 10 {
		// 60min << 10 is already ~42 days, far past the 24h cap; clamping
		// the shift avoids any risk of overflowing the time.Duration
		// multiplication for a pathologically large attempt count.
		shift = 10
	}
	backoff := time.Duration(base) * time.Minute * time.Duration(int64(1)<<shift)
	if backoff <= 0 || backoff > maxPollInterval {
		backoff = maxPollInterval
	}
	return now.Add(backoff)
}
