// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package job owns the durable acquisition state machine. Every transition is
// a compare-and-swap UPDATE plus an append-only event in one transaction;
// running work holds a lease; crash recovery expires leases and rewinds
// mid-flight stages to their last durable boundary (bearer URLs live only in
// the attempt's memory, so fetching/validating rewind to resolving).
package job

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"papio/internal/artifact"
	"papio/internal/review"
	"papio/internal/store"
	"papio/internal/work"
)

// Job states (stack plan "Job states").
const (
	StateQueued        = "queued"
	StateResolving     = "resolving"
	StateFetching      = "fetching"
	StateValidating    = "validating"
	StateReady         = "ready"
	StateImported      = "imported"
	StateAwaitingHuman = "awaiting_human"
	StateRetryWait     = "retry_wait"
	StateNeedsReview   = "needs_review"
	StateUnavailable   = "unavailable"
	StateFailed        = "failed"
	StateCancelled     = "cancelled"
)

// States lists every job state, in lifecycle order.
var States = []string{
	StateQueued, StateResolving, StateFetching, StateValidating, StateReady, StateImported,
	StateAwaitingHuman, StateRetryWait, StateNeedsReview, StateUnavailable, StateFailed, StateCancelled,
}

// ValidState reports whether state is one of States.
func ValidState(state string) bool {
	return slices.Contains(States, state)
}

// RetryReason names a StateRetryWait reason that other packages must
// recognise by identity rather than by matching an ad hoc event-detail
// string. Ordinary resolver retry waits remain free-form reason strings
// recorded only in event detail (e.g. "resolver_temporarily_unavailable");
// a reason earns a constant here only when the wait is externally driven and
// another package needs to test for it.
const (
	// RetryReasonDocumentDeliveryPending marks StateRetryWait while
	// internal/delivery polls a submitted, not-yet-resolved provider request
	// (ADR-0017 Decision 4). Delivery polling draws on its own budget, never
	// the ordinary resolver/HTTP retry budget.
	RetryReasonDocumentDeliveryPending = "document_delivery_pending"
)

// ActionKind names a human_actions.kind value that other packages must
// recognise by identity. The kinds that predate this vocabulary
// (openurl_handoff, manual_download, openurl_available, verify_identity)
// remain free-form literals; ActionKindDocumentDelivery is named because
// internal/delivery and the CLI need to test for it without restating the
// string.
const (
	// ActionKindDocumentDelivery marks the human action opened only after
	// internal/delivery exhausts deterministic reconciliation for a lodged
	// delivery request (ADR-0017 Decision 4). Its three allowed operations
	// (open_request_history, confirm_request_exists, confirm_request_absent)
	// are validated by internal/delivery; it never offers retry_submission.
	ActionKindDocumentDelivery = "document_delivery"
	// ActionKindDownloadsAccessRequired marks the human action opened when a
	// completed browser download's adoption is deferred while the bridge's
	// adoption-scan latch is unhealthy (internal/browser's
	// adoptionScanSuspended — the macOS TCC consent-wall signature AGENTS.md
	// documents), rather than on an ordinary transient defer. Its detail
	// carries the adoption root path. It is deliberately absent from
	// dismissalCancelsParkedJob's awaiting_human list: the download itself is
	// fine, only the folder grant is missing, so dismissing it must never
	// cancel the job. It resolves the same way any other non-advisory action
	// does — the job's next terminal transition (see (*Store).transition).
	ActionKindDownloadsAccessRequired = "downloads_access_required"
)

// Candidate statuses. Only CandidateAccepted asserts that these bytes were
// fetched AND validated for the job that selected it, so it is the only status
// provenance may be read from (ADR-0007).
const (
	CandidatePending   = "pending"
	CandidateFetching  = "fetching"
	CandidateRetryable = "retryable"
	CandidateSkipped   = "skipped"
	CandidateInvalid   = "invalid"
	CandidateAccepted  = "accepted"
)

// TerminalReason is the closed, durable vocabulary for terminal acquisition
// outcomes. Persisted values are intentionally stable: use the constants rather
// than changing their text.
type TerminalReason string

const (
	TerminalReasonUnknown                               TerminalReason = "unknown"
	TerminalReasonNoLegalCandidates                     TerminalReason = "no legal candidates"
	TerminalReasonTemporarySourceFailuresDidNotClear    TerminalReason = "temporary source failures did not clear"
	TerminalReasonTemporaryCandidateFailuresDidNotClear TerminalReason = "temporary candidate failures did not clear"
	TerminalReasonCandidatesExhausted                   TerminalReason = "all candidates exhausted"
	TerminalReasonNoIdentifier                          TerminalReason = "no_identifier"
	TerminalReasonDOINotRegistered                      TerminalReason = "doi_not_registered"
	TerminalReasonNoEntitlement                         TerminalReason = "no_entitlement"
	TerminalReasonBrowserRejected                       TerminalReason = "browser_rejected"
	TerminalReasonDocumentDeliveryAvailable             TerminalReason = "document_delivery_available"
	TerminalReasonCancelledByUser                       TerminalReason = "cancelled by user"
	TerminalReasonBrowserCancelled                      TerminalReason = "browser_cancelled"
	TerminalReasonUserDismissed                         TerminalReason = "user_dismissed"
	TerminalReasonReviewRejected                        TerminalReason = "review_rejected"
	TerminalReasonInsufficientIdentityEvidence          TerminalReason = "insufficient_identity_evidence"
	// TerminalReasonForgotten marks a tombstone: the operator (or the
	// retention policy) removed the job's acquisition history.
	TerminalReasonForgotten TerminalReason = "forgotten"
)

// NormalizeTerminalReason converts a stored terminal reason to the durable
// vocabulary. Unknown values remain in old databases but are exposed as
// TerminalReasonUnknown rather than being re-persisted.
func NormalizeTerminalReason(reason string) TerminalReason {
	switch TerminalReason(reason) {
	case TerminalReasonNoLegalCandidates,
		TerminalReasonTemporarySourceFailuresDidNotClear,
		TerminalReasonTemporaryCandidateFailuresDidNotClear,
		TerminalReasonCandidatesExhausted,
		TerminalReasonNoIdentifier,
		TerminalReasonDOINotRegistered,
		TerminalReasonNoEntitlement,
		TerminalReasonBrowserRejected,
		TerminalReasonDocumentDeliveryAvailable,
		TerminalReasonCancelledByUser,
		TerminalReasonBrowserCancelled,
		TerminalReasonUserDismissed,
		TerminalReasonReviewRejected,
		TerminalReasonInsufficientIdentityEvidence,
		TerminalReasonForgotten:
		return TerminalReason(reason)
	default:
		return TerminalReasonUnknown
	}
}

// RecheckExempt reports whether replaying the unchanged work request cannot
// change its terminal outcome. Metadata correction or a new explicit request
// is required for identity gaps and cancellations remain deliberate terminal
// choices. Acquisition, access, and candidate outcomes are not exempt because
// sources, holdings, and provider routes can change after the original attempt.
func RecheckExempt(reason string) bool {
	switch TerminalReason(reason) {
	case TerminalReasonNoIdentifier,
		TerminalReasonDOINotRegistered,
		TerminalReasonInsufficientIdentityEvidence,
		TerminalReasonCancelledByUser,
		TerminalReasonBrowserCancelled,
		// Written by the bridge for an empty browser job_reject until
		// 2026-09-23; `papio jobs redrive` reopens those rows.
		TerminalReasonBrowserRejected,
		TerminalReasonUserDismissed,
		TerminalReasonReviewRejected,
		TerminalReasonForgotten:
		return true
	default:
		return false
	}
}

// Provenance records how an identifier entered durable storage.
type Provenance string

const (
	ProvenanceUnattested Provenance = "unattested"
	ProvenanceSubmitted  Provenance = "submitted"
	ProvenanceVerified   Provenance = "verified"
	ProvenanceAdopted    Provenance = "adopted"
)

// Identifier is one durable kind/value pair for a work request.
type Identifier struct {
	Kind       string
	Value      string
	Raw        string
	Provenance Provenance
}

// SubmittedIdentity is the durable immutable anchor: what the requester actually
// attested at submit. Attested is false for legacy rows whose field origins were
// never recorded; such rows must not anchor a canonical-identity comparison.
type SubmittedIdentity struct {
	Work        work.Work
	Attested    bool
	Fields      map[string]bool
	Identifiers []Identifier
}

// Principal is the durable source whose entitlement initiated an acquisition.
// It is intentionally an opaque string: user identities and browser session
// identifiers are not available as durable, non-secret values.
type Principal string

const (
	PrincipalUnknown Principal = "unknown"
	PrincipalCLI     Principal = "cli"
	PrincipalMCP     Principal = "mcp"
)

// Attribution records who asked for an acquisition. Principal is the transport
// papio observed for itself; Consumer is the optional name a caller supplied
// for its own accounting, and is empty whenever none was given — a shared
// daemon partitions its totals by Consumer, never by Principal, which only
// distinguishes the socket from the in-process agent surface.
type Attribution struct {
	Principal Principal
	Consumer  string
	// QueueClass is the daemon's scheduling class for the submission, never a
	// caller's claim. Empty means QueueNormal.
	QueueClass QueueClass
}

// Terminal reports whether a state ends the acquisition attempt. ready is the
// acquisition terminal; imported additionally records a completed Zotero
// export; other exports remain separate idempotent records.
func Terminal(state string) bool {
	switch state {
	case StateReady, StateImported, StateUnavailable, StateFailed, StateCancelled:
		return true
	}
	return false
}

func releasesLease(state string) bool {
	return Terminal(state) || state == StateRetryWait || state == StateAwaitingHuman || state == StateNeedsReview
}

// allowed maps from-state -> to-states. Recovery rewinds (fetching/validating
// -> resolving) are legal because candidates re-rank deterministically and the
// artifact store is content-addressed (no duplicates on re-fetch).
var allowed = map[string]map[string]bool{
	StateQueued: {StateResolving: true, StateCancelled: true},
	StateResolving: {
		StateFetching: true, StateReady: true, StateAwaitingHuman: true, StateRetryWait: true,
		StateNeedsReview: true, StateUnavailable: true, StateFailed: true, StateCancelled: true,
	},
	StateFetching: {
		StateValidating: true, StateResolving: true, StateRetryWait: true,
		StateAwaitingHuman: true, StateNeedsReview: true, StateUnavailable: true,
		StateFailed: true, StateCancelled: true,
	},
	StateValidating: {
		StateReady: true, StateFetching: true, StateResolving: true,
		StateNeedsReview: true, StateFailed: true, StateCancelled: true,
		// A deferred publication parks here while the filesystem is
		// unreadable, so the worker does not hot-loop reclaiming it.
		StateRetryWait: true,
		// Adoption re-parks here on a transient validation/store error so the
		// supplied download is preserved for the directory sweep to retry,
		// rather than being rewound to resolving and replaced by an OA fetch.
		StateAwaitingHuman: true,
	},
	StateAwaitingHuman: {
		StateResolving: true, StateFetching: true, StateCancelled: true, StateFailed: true,
		// Phase 2 browser bridge resumes a parked handoff directly: the extension's
		// terminal observations map to unavailable/needs_review/retry_wait, and an
		// adopted download re-enters validation. The adopting caller holds a lease so
		// the scheduler and RecoverStale cannot rewind the job mid-adoption.
		StateValidating: true, StateUnavailable: true, StateNeedsReview: true, StateRetryWait: true,
	},
	StateRetryWait:   {StateResolving: true, StateFetching: true, StateCancelled: true, StateFailed: true},
	StateNeedsReview: {StateResolving: true, StateFetching: true, StateAwaitingHuman: true, StateCancelled: true},
	// A successful zotio apply files the artifact in Zotero; imported is the
	// only edge out of ready and is itself fully terminal.
	StateReady: {StateImported: true},
}

// ErrConflict is returned when a CAS transition loses (state changed or the
// transition is not allowed).
var ErrConflict = errors.New("job state conflict")

// ErrRequestIDReused refuses a submission whose request_id already names a
// different work.
var ErrRequestIDReused = fmt.Errorf("%w: request_id already names a different work", ErrConflict)

// ErrInvalidReviewInput marks a review resolution the caller's own input
// refused, as opposed to a storage failure.
var ErrInvalidReviewInput = errors.New("invalid review input")

// ErrLeaseLost marks a processor context canceled because its lease moved on
// while it was still working: another worker holds the job now, or the job was
// cancelled out from under it. Unlike an ordinary cancellation it tells
// WithoutCancel cleanup paths to stand down rather than settle the attempt
// against the winner's job.
var ErrLeaseLost = errors.New("job lease lost")

// ErrHumanActionNotFound reports a human action id that names no row. It is a
// missing record, not a job-state conflict.
var ErrHumanActionNotFound = errors.New("no such review action")

// ErrDismissNotCancelled reports a dismissal whose action close committed but
// whose follow-up cancellation of the parked job failed. Retrying the dismiss
// cannot help (the action is already closed); the job needs `papio jobs cancel`.
type ErrDismissNotCancelled struct {
	ActionID int64
	JobID    string
	Cause    error
}

func (e *ErrDismissNotCancelled) Error() string {
	return fmt.Sprintf("action %d is dismissed, but job %s was not cancelled; run `papio jobs cancel %s`", e.ActionID, e.JobID, e.JobID)
}

func (e *ErrDismissNotCancelled) Unwrap() error { return e.Cause }

// ErrHumanActionKind reports an action that cannot be resolved by the requested
// human workflow.
type ErrHumanActionKind struct {
	ActionID int64
	Kind     string
}

func (e *ErrHumanActionKind) Error() string {
	return fmt.Sprintf("human action %d has unsupported kind %q", e.ActionID, e.Kind)
}

// ErrCostExceeded means reserving a paid attempt would cross the job's
// explicit maximum. The reservation is atomic across daemon workers/restarts.
type ErrCostExceeded struct {
	JobID, Source    string
	Spent, Cost, Max float64
}

func (e *ErrCostExceeded) Error() string {
	return fmt.Sprintf("job %s cost limit exceeded for %s: $%.2f + $%.2f > $%.2f",
		e.JobID, e.Source, e.Spent, e.Cost, e.Max)
}

// Policy is the per-job policy snapshot stored in jobs.policy_json.
type Policy struct {
	AccessMode     string `json:"access_mode"`
	DesiredVersion string `json:"desired_version"`
	Resolver       string `json:"resolver,omitempty"`
	// ResolverChoices includes the active profile. A missing list pins the
	// snapshot, including jobs created before automatic routing.
	ResolverChoices []string `json:"-"`
	MaxCostUSD      *float64 `json:"max_cost_usd,omitempty"`
	SourcesAllow    []string `json:"sources_allow,omitempty"`
	SourcesDeny     []string `json:"sources_deny,omitempty"`
	FetchMaxBytes   int64    `json:"fetch_max_bytes"`
	AutoImport      bool     `json:"auto_import,omitempty"`
	Collection      string   `json:"collection,omitempty"`
	// ImportTags are the user-chosen Zotero tags the import puts on the
	// paper's item. policy_json stores them (see storedPolicy); the wire shape
	// of a job row does not carry them.
	ImportTags []string `json:"-"`
}

// SourceAllowed applies the allow/deny lists (deny wins; empty allow = all).
func (p Policy) SourceAllowed(name string) bool {
	for _, d := range p.SourcesDeny {
		if d == name {
			return false
		}
	}
	if len(p.SourcesAllow) == 0 {
		return true
	}
	for _, a := range p.SourcesAllow {
		if a == name {
			return true
		}
	}
	return false
}

// Row is one job with its request context.
type Row struct {
	ID                  string    `json:"id"`
	WorkRequestID       string    `json:"work_request_id"`
	State               string    `json:"state"`
	Policy              Policy    `json:"policy"`
	ArtifactSHA256      string    `json:"artifact_sha256,omitempty"`
	SelectedCandidateID int64     `json:"selected_candidate_id,omitempty"`
	SpentUSD            float64   `json:"spent_usd"`
	TerminalReason      string    `json:"terminal_reason,omitempty"`
	RetryAt             string    `json:"retry_at,omitempty"`
	CreatedAt           string    `json:"created_at"`
	UpdatedAt           string    `json:"updated_at"`
	Work                work.Work `json:"work"`
	ZotioItemKey        string    `json:"zotio_item_key,omitempty"`
	LeaseOwner          string    `json:"-"`
	LeaseExpiresAt      string    `json:"-"`
}

// Principal returns the acquiring principal recorded for a job's work request.
//
// Deliberately NOT a field on Row: Row is the result body of jobs.get, and the
// IPC envelope is decoded with DisallowUnknownFields, so widening it would make
// every older papio reject a newer daemon's response. New facts reach consumers
// through new methods (ADR-0007).
func (js *Store) Principal(ctx context.Context, jobID string) (Principal, error) {
	var principal sql.NullString
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT wr.requester FROM jobs j
		JOIN work_requests wr ON wr.id = j.work_request_id
		WHERE j.id = ?`, jobID).Scan(&principal)
	if err != nil {
		return "", err
	}
	if principal.String == "" {
		return PrincipalUnknown, nil
	}
	return Principal(principal.String), nil
}

// AttemptedTiers reports which access bases this job actually reached, in
// candidate-rank order and deduplicated. It reads append-only attempt evidence,
// rather than mutable candidate status, because ResetCandidates changes fetching
// and retryable candidates back to pending and would otherwise erase a tier from
// the lifetime record. Accepted candidates are also included: acceptance proves
// their tier was reached even if an older path recorded no candidate attempt.
func (js *Store) AttemptedTiers(ctx context.Context, jobID string) ([]string, error) {
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT c.access_basis
		FROM candidates c
		WHERE c.job_id = ?
		  AND (
			c.status = 'accepted'
			OR EXISTS (
				SELECT 1
				FROM attempts a
				WHERE a.job_id = c.job_id AND a.candidate_id = c.id
			)
		  )
		ORDER BY c.rank ASC, c.id ASC`, jobID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	seen := map[string]bool{}
	for rows.Next() {
		var basis string
		if err := rows.Scan(&basis); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !seen[basis] {
			seen[basis] = true
			out = append(out, basis)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, rows.Err()
}

// Candidate is one ranked acquisition option. URL is never stored; only the
// redacted form persists, so a crash discards bearer URLs by construction.
type Candidate struct {
	ID                 int64   `json:"id"`
	JobID              string  `json:"job_id"`
	Source             string  `json:"source"`
	URLRedacted        string  `json:"url_redacted"`
	URLKey             string  `json:"url_key"`
	LandingRedacted    string  `json:"landing_redacted,omitempty"`
	BrowserRoute       string  `json:"browser_route,omitempty"`
	SessionEvidence    string  `json:"session_evidence,omitempty"`
	Version            string  `json:"version"`
	AccessBasis        string  `json:"access_basis"`
	ReuseLicense       string  `json:"reuse_license"`
	ExpectedMIME       string  `json:"expected_mime,omitempty"`
	CostUSD            float64 `json:"cost_usd"`
	Direct             bool    `json:"direct"`
	IdentityConfidence float64 `json:"identity_confidence"`
	RankEvidence       string  `json:"rank_evidence,omitempty"`
	Rank               int     `json:"rank"`
	Status             string  `json:"status"`
	ReviewOverride     bool    `json:"review_override"`
}

// Store layers job semantics over the shared SQLite store.
type Store struct {
	S *store.Store

	oldestMu      sync.Mutex
	oldestCursors map[string]oldestListCursor

	// held tracks the job IDs this process has leased and not yet
	// released, by lease owner. A wall-clock jump (laptop sleep, NTP
	// step) can make a live holder's lease read as expired while its
	// heartbeat ticker is still parked: without this set a second local
	// worker would steal the job and run it twice. ClaimNext and Claim
	// never hand a held job to another owner regardless of lease text.
	heldMu sync.Mutex
	held   map[string]string
	// fairness bounds how long a queue class can be passed over; it shares
	// heldMu because only a claim reads or moves it.
	fairness queueFairness

	// cancelHooks holds the in-process subscribers to a job's move to
	// cancelled. See OnCancelled.
	cancelHooks cancelHooks
}

type oldestListCursor struct {
	createdAt string
	id        string
}

// NewID returns a 26-hex-char random identifier with a type prefix.
func NewID(prefix string) string {
	var b [13]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

// CreateResult preserves convergence information so callers can distinguish
// a reused live job from a new queue entry.
type CreateResult struct {
	JobID    string
	Existing bool
}

// CreateRequest inserts a work request, its identifiers, and a queued job in
// one transaction. Resubmitting the same requestID returns its existing live
// job; terminal attempts permit a new job.
func (js *Store) CreateRequest(ctx context.Context, requestID string, w work.Work, zotioKey, collection string, pol Policy, rawIDs map[string]string, principal Principal) (string, error) {
	result, err := js.createRequest(ctx, requestID, w, zotioKey, collection, pol, rawIDs, Attribution{Principal: principal}, false, false, "", 0, false)
	if err != nil {
		return "", err
	}
	return result.JobID, nil
}

// CreateRequestForWork creates a job or returns a live job with the same
// work.Work.Describe identity. It deliberately excludes title-only matching:
// titles describe works rather than assert identity, so merging on one could
// silently discard a distinct acquisition.
//
// It takes the full Attribution because it is the production submit path, the
// only place a caller-supplied consumer can be recorded. A reused live job
// keeps the attribution it was queued with: the second submitter did not create
// this acquisition, and rewriting the row would hand one consumer another's
// work.
func (js *Store) CreateRequestForWork(ctx context.Context, requestID string, w work.Work, zotioKey, collection string, pol Policy, rawIDs map[string]string, who Attribution, force bool) (CreateResult, error) {
	return js.createRequest(ctx, requestID, w, zotioKey, collection, pol, rawIDs, who, force, true, "", 0, false)
}

// CreateRecheckRequestForWork creates a replacement job, cancels the old job's
// advisory, and records its re-check event in the same transaction. The event
// is the durable idempotency key, so neither write can survive without the other.
func (js *Store) CreateRecheckRequestForWork(ctx context.Context, requestID string, w work.Work, zotioKey, collection string, pol Policy, rawIDs map[string]string, who Attribution, recheckOf string, windowDays int) (CreateResult, error) {
	return js.createRequest(ctx, requestID, w, zotioKey, collection, pol, rawIDs, who, false, true, recheckOf, windowDays, false)
}

func (js *Store) createRequest(ctx context.Context, requestID string, w work.Work, zotioKey, collection string, pol Policy, rawIDs map[string]string, who Attribution, force, deduplicateWork bool, recheckOf string, recheckWindowDays int, once bool) (CreateResult, error) {
	if who.Principal == "" {
		who.Principal = PrincipalUnknown
	}
	if who.QueueClass == "" {
		who.QueueClass = QueueNormal
	}
	if who.QueueClass.rank() < 0 {
		return CreateResult{}, fmt.Errorf("unknown queue class %q", who.QueueClass)
	}
	if requestID == "" || force {
		// A force request needs its own work_request row so the live-job
		// invariant cannot collapse the explicitly requested fresh attempt.
		requestID = NewID("wr")
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return CreateResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Reserve the writer before reading the receipt or choosing a live job. A
	// submission that joins a live job may raise its class, and `papio mcp`
	// writes this database beside the daemon: SQLite refuses a read transaction
	// that upgrades after another process committed, without waiting.
	if _, err := tx.ExecContext(ctx, `UPDATE submission_receipts SET fingerprint=fingerprint WHERE request_id=?`, requestID); err != nil {
		return CreateResult{}, err
	}
	fingerprint := ""
	if once {
		fingerprint = onceFingerprint(w, pol, zotioKey, collection)
		var existing, storedFingerprint string
		err := tx.QueryRowContext(ctx, `SELECT job_id,fingerprint FROM submission_receipts WHERE request_id=?`, requestID).Scan(&existing, &storedFingerprint)
		if err == nil {
			if storedFingerprint != fingerprint {
				return CreateResult{}, fmt.Errorf("%w: once-only request identity or filing intent changed", ErrOnceConflict)
			}
			return CreateResult{JobID: existing, Existing: true}, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return CreateResult{}, err
		}
	}

	if err := CheckRequestIdentity(ctx, tx, requestID, w); err != nil {
		return CreateResult{}, err
	}

	if recheckOf != "" {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM jobs WHERE id = ?`, recheckOf).Scan(&state); err != nil {
			return CreateResult{}, err
		}
		if state != StateUnavailable {
			return CreateResult{}, ErrConflict
		}
		// The marker names the replacement job it was committed with, so a
		// replay returns that job as its handle, like every other reuse.
		var replacement string
		err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(json_extract(detail_json, '$.new_job_id'), '') FROM events
			 WHERE job_id = ? AND kind = 'unavailable.recheck'
			 ORDER BY seq LIMIT 1`, recheckOf).Scan(&replacement)
		if err == nil {
			return CreateResult{JobID: replacement, Existing: true}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return CreateResult{}, err
		}
	}

	if !force {
		existing, err := liveJobForRequest(ctx, tx, requestID)
		if err != nil {
			return CreateResult{}, err
		}
		if existing != "" {
			if once {
				compatible, err := compatibleOncePolicy(ctx, tx, existing, pol, zotioKey, collection)
				if err != nil {
					return CreateResult{}, err
				}
				if !compatible {
					return CreateResult{}, fmt.Errorf("%w: once-only request conflicts with existing live job %s", ErrOnceConflict, existing)
				}
				if err := raiseQueueClassTx(ctx, tx, existing, who.QueueClass); err != nil {
					return CreateResult{}, err
				}
				return commitOnceReceipt(ctx, tx, requestID, fingerprint, existing, true)
			}
			return joinLiveJob(ctx, tx, existing, who.QueueClass)
		}
		if deduplicateWork {
			if once {
				existing, err = liveJobForOnceWork(ctx, tx, w, pol, zotioKey, collection)
			} else {
				existing, err = liveJobForCanonicalWorkExcept(ctx, tx, w, "")
			}
			if err != nil {
				return CreateResult{}, err
			}
			if once && existing != "" {
				if err := raiseQueueClassTx(ctx, tx, existing, who.QueueClass); err != nil {
					return CreateResult{}, err
				}
				return commitOnceReceipt(ctx, tx, requestID, fingerprint, existing, true)
			}
			if existing != "" {
				return joinLiveJob(ctx, tx, existing, who.QueueClass)
			}
		}
	}

	if err := detachForgottenRequestTx(ctx, tx, requestID); err != nil {
		return CreateResult{}, err
	}
	polJSON, err := encodePolicy(pol)
	if err != nil {
		return CreateResult{}, err
	}
	authorsJSON, _ := json.Marshal(w.Authors)
	now := store.Now()
	jobID := NewID("job")
	submittedParts := make([]string, 0, 3)
	if strings.TrimSpace(w.Title) != "" {
		submittedParts = append(submittedParts, "title")
	}
	if w.Year != 0 {
		submittedParts = append(submittedParts, "year")
	}
	if len(w.Authors) > 0 {
		submittedParts = append(submittedParts, "authors")
	}
	submittedFields := strings.Join(submittedParts, ",")
	var submittedFieldsVal any = submittedFields
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO work_requests (id, created_at, requester, zotio_item_key, collection_key, title, authors_json, year, desired_version, max_cost_usd, submitted_fields)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		requestID, now, who.Principal, nullable(zotioKey), nullable(collection), nullable(w.Title), string(authorsJSON), nullableInt(w.Year), pol.DesiredVersion, pol.MaxCostUSD, submittedFieldsVal); err != nil {
		return CreateResult{}, fmt.Errorf("inserting work request: %w", err)
	}
	for kind, value := range map[string]string{"doi": w.DOI, "pmid": w.PMID, "pmcid": w.PMCID, "arxiv": w.ArXiv, "isbn": w.ISBN, "openalex": w.OpenAlex} {
		if value == "" {
			continue
		}
		raw := rawIDs[kind]
		if raw == "" {
			raw = value
		}
		// A recheck reuses the request. Replaying its verified correction
		// must not turn that DOI into a submission and lose the byline check.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO identifiers (work_request_id, kind, value, raw, provenance) VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(work_request_id, kind) DO UPDATE SET value=excluded.value, raw=excluded.raw, provenance=excluded.provenance
			 WHERE NOT (identifiers.kind='doi' AND identifiers.provenance='verified')`,
			requestID, kind, value, raw, string(ProvenanceSubmitted)); err != nil {
			return CreateResult{}, fmt.Errorf("inserting identifier %s: %w", kind, err)
		}
	}
	// consumer is written here, on the job, rather than on the work_request the
	// INSERT OR IGNORE above may have reused: the submitter asked for THIS
	// acquisition. A resubmitted request id whose earlier jobs are terminal
	// creates a new job, and it must carry the name of whoever resubmitted it
	// rather than inheriting the first submitter's.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO jobs (id, work_request_id, state, policy_json, consumer, queue_class, enqueued_at, created_at, updated_at)
		 VALUES (?, ?, 'queued', ?, ?, ?, ?, ?, ?)`,
		jobID, requestID, string(polJSON), nullable(who.Consumer), who.QueueClass, now, now, now); err != nil {
		return CreateResult{}, fmt.Errorf("inserting job: %w", err)
	}
	// Event detail is real JSON, built with encoding/json like RecordEvent:
	// Go %q quoting emits \x escapes for non-printable bytes, which JSON
	// rejects, so a hand-built detail can store invalid JSON.
	created := map[string]any{"request_id": requestID, "work": w.Describe()}
	if len(pol.ImportTags) != 0 {
		created["import_tags"] = pol.ImportTags
	}
	createdJSON, err := json.Marshal(created)
	if err != nil {
		return CreateResult{}, fmt.Errorf("encoding job.created detail: %w", err)
	}
	createdDetail := string(createdJSON)
	if recheckOf != "" {
		created["recheck_of"] = recheckOf
		createdJSON, err = json.Marshal(created)
		if err != nil {
			return CreateResult{}, fmt.Errorf("encoding job.created detail: %w", err)
		}
		createdDetail = string(createdJSON)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.created', ?)`,
		jobID, now, createdDetail); err != nil {
		return CreateResult{}, err
	}
	if recheckOf != "" {
		recheckJSON, err := json.Marshal(map[string]any{"new_job_id": jobID, "window_days": recheckWindowDays})
		if err != nil {
			return CreateResult{}, fmt.Errorf("encoding unavailable.recheck detail: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'unavailable.recheck', ?)`,
			recheckOf, now, string(recheckJSON)); err != nil {
			return CreateResult{}, err
		}
	}
	if deduplicateWork && (force || recheckOf != "") {
		// A force submission or maintenance recheck withdraws a verdict this
		// work already received. Retry out of unavailable cancels the conservative
		// advisory for the same reason (see Retry): left open it outlives its
		// own remedy and keeps advising an action that has now been taken —
		// here on a fresh job rather than the same one. Without this, every
		// resubmission double-counts the work's institutional opportunity
		// against a job that no longer represents it.
		superseded := []string{recheckOf}
		if force {
			superseded, err = supersededJobsForCanonicalWork(ctx, tx, w)
			if err != nil {
				return CreateResult{}, err
			}
		}
		for _, oldID := range superseded {
			if _, err := tx.ExecContext(ctx,
				`UPDATE human_actions SET status = 'cancelled', resolved_at = ?
				  WHERE job_id = ? AND kind = ? AND status = 'open'`,
				now, oldID, InformationalActionKind); err != nil {
				return CreateResult{}, err
			}
			// The durable trace that this verdict was withdrawn, and by what.
			// A terminal papio record is not necessarily final, and a consumer
			// that cached the old outcome has no other way to learn that.
			// Event detail is real JSON, built with encoding/json like
			// RecordEvent: Go %q quoting emits \x escapes for non-printable
			// bytes, which JSON rejects.
			supersededJSON, err := json.Marshal(map[string]any{"superseded_by": jobID, "work": w.Describe()})
			if err != nil {
				return CreateResult{}, fmt.Errorf("encoding job.superseded detail: %w", err)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.superseded', ?)`,
				oldID, now, string(supersededJSON)); err != nil {
				return CreateResult{}, err
			}
		}
	}
	if once {
		return commitOnceReceipt(ctx, tx, requestID, fingerprint, jobID, false)
	}
	if err := tx.Commit(); err != nil {
		return CreateResult{}, err
	}
	return CreateResult{JobID: jobID}, nil
}

// CheckRequestIdentity refuses w under a request_id that already names other
// work. The work_request row and its identifiers are shared by every job under
// that id, so writing another work into them changes what finished jobs say they
// acquired, and reusing them gives the new job the old paper.
func CheckRequestIdentity(ctx context.Context, tx *sql.Tx, requestID string, w work.Work) error {
	var stored work.Work
	var title sql.NullString
	var year sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT title, year FROM work_requests WHERE id = ?`, requestID).Scan(&title, &year)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	stored.Title, stored.Year = title.String, int(year.Int64)
	rows, err := tx.QueryContext(ctx, `SELECT kind, value FROM identifiers WHERE work_request_id = ?`, requestID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, value string
		if err := rows.Scan(&kind, &value); err != nil {
			return err
		}
		switch kind {
		case "doi":
			stored.DOI = value
		case "arxiv":
			stored.ArXiv = value
		case "pmid":
			stored.PMID = value
		case "pmcid":
			stored.PMCID = value
		case "isbn":
			stored.ISBN = value
		case "openalex":
			stored.OpenAlex = value
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !sameRequestedWork(stored, w) {
		return fmt.Errorf("%w: %q is %s; submit this work under a new request_id", ErrRequestIDReused, requestID, stored.Describe())
	}
	return nil
}

// sameRequestedWork reports whether next can be the work stored describes. The
// strongest identifier both carry decides, in the order batch request ids are
// derived from them. Without one, only an equal title shows that it is the same
// work: a submission that adds or drops metadata keeps matching.
func sameRequestedWork(stored, next work.Work) bool {
	for _, pair := range [...][2]string{
		{stored.DOI, next.DOI}, {stored.ArXiv, next.ArXiv}, {stored.PMID, next.PMID},
		{stored.ISBN, next.ISBN}, {stored.OpenAlex, next.OpenAlex}, {stored.PMCID, next.PMCID},
	} {
		if pair[0] != "" && pair[1] != "" {
			return pair[0] == pair[1]
		}
	}
	if stored.DOI+stored.ArXiv+stored.PMID+stored.ISBN+stored.OpenAlex+stored.PMCID+stored.Title == "" {
		return true // nothing is recorded that next could contradict
	}
	return stored.Title != "" &&
		strings.EqualFold(strings.Join(strings.Fields(stored.Title), " "), strings.Join(strings.Fields(next.Title), " ")) &&
		(stored.Year == 0 || next.Year == 0 || stored.Year == next.Year)
}

// joinLiveJob answers a submission with the live job that already covers it. The
// job keeps its attribution, but moves up when the newcomer's class is higher.
func joinLiveJob(ctx context.Context, tx *sql.Tx, jobID string, class QueueClass) (CreateResult, error) {
	if err := raiseQueueClassTx(ctx, tx, jobID, class); err != nil {
		return CreateResult{}, err
	}
	return CreateResult{JobID: jobID, Existing: true}, tx.Commit()
}

func liveJobForRequest(ctx context.Context, tx *sql.Tx, requestID string) (string, error) {
	return firstLiveJob(ctx, tx,
		`SELECT id, state FROM jobs WHERE work_request_id = ? ORDER BY created_at DESC`, requestID)
}

// IdentifierNamesWork is the SQL condition, on identifiers alias i, that a row
// may name its job's work to another request. papio does not check a caller's
// PMCID against the DOI or PMID beside it, and a wrong one would hand that job
// to a request for another paper. A PMCID therefore counts only when a record
// confirmed it, or when the caller submitted no other identifier.
const IdentifierNamesWork = `(i.kind != 'pmcid' OR i.provenance != 'submitted' OR NOT EXISTS (
	SELECT 1 FROM identifiers o
	WHERE o.work_request_id = i.work_request_id AND o.kind != 'pmcid' AND o.provenance = 'submitted'))`

// VerifyPMCID records that a source record carries the job's PMCID together
// with the DOI or PMID the job already holds.
func (js *Store) VerifyPMCID(ctx context.Context, jobID, pmcid string) error {
	_, err := js.S.DB().ExecContext(ctx, `
		UPDATE identifiers SET provenance = ?
		WHERE kind = 'pmcid' AND value = ? AND provenance = ?
		  AND work_request_id = (SELECT work_request_id FROM jobs WHERE id = ?)`,
		string(ProvenanceVerified), pmcid, string(ProvenanceSubmitted), jobID)
	return err
}

func canonicalWorkKey(w work.Work) (string, string) {
	kind, value, ok := strings.Cut(w.Describe(), ":")
	if ok {
		switch kind {
		case "doi", "pmid", "pmcid", "arxiv", "isbn", "openalex":
			return kind, value
		}
	}
	return "", ""
}

// RecordDuplicateWork notes that jobID now provably names the same work as
// another job that is still live, and returns that job's id ("" if none).
//
// It records; it does not converge. papio deduplicates at submit, where a
// title-only request correctly matches nothing because canonicalWorkKey
// keys on strong identifiers. Enrichment can discover a DOI much later, and at
// that instant the duplication becomes knowable — but the handle was already
// issued. ADR-0010 promises a consumer that `existing: true` answers a question
// asked at submit, and consumers persist the returned job_id on that basis;
// merging afterwards would redefine a handle they are already polling.
//
// The asymmetry decides it, the same one ADR-0007 and ADR-0008 turn on. A
// duplicate costs one wasted fetch and, because artifacts are content
// addressed, one stored file either way. A false merge breaks a live handle.
// So the relationship is written down and left for a consumer to act on
// knowingly, rather than acted on by papio behind their back.
func (js *Store) RecordDuplicateWork(ctx context.Context, jobID string, w work.Work) (string, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	other, err := liveJobForCanonicalWorkExcept(ctx, tx, w, jobID)
	if err != nil || other == "" {
		return "", err
	}
	duplicateJSON, err := json.Marshal(map[string]any{"duplicate_of": other, "work": w.Describe()})
	if err != nil {
		return "", fmt.Errorf("encoding job.duplicate_work_detected detail: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.duplicate_work_detected', ?)`,
		jobID, store.Now(), string(duplicateJSON)); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return other, nil
}

func liveJobForCanonicalWorkExcept(ctx context.Context, tx *sql.Tx, w work.Work, exclude string) (string, error) {
	kind, value := canonicalWorkKey(w)
	if kind == "" {
		return "", nil
	}
	return firstLiveJob(ctx, tx, `
		SELECT j.id, j.state FROM jobs j
		JOIN identifiers i ON i.work_request_id = j.work_request_id
		WHERE i.kind = ? AND i.value = ? AND j.id != ? AND `+IdentifierNamesWork+`
		ORDER BY j.created_at DESC`, kind, value, exclude)
}

// supersededJobsForCanonicalWork lists terminal jobs that already answered this
// work. A force submission is a deliberate second opinion on a verdict those
// jobs published, so their advisories must not outlive it.
//
// Unlike canonicalWorkKey this matches on EVERY strong identifier the
// request carries, not just Describe's highest-priority one. A request may
// supply several, so an older PMID-only job is invisible to a DOI-keyed lookup
// when the replacement supplies both — and it would keep its advisory open with
// no supersession recorded, which is the exact leak this function exists to
// close. The breadth is safe here and not in the live-dedup path because the
// stakes differ: merging two LIVE acquisitions can discard work in flight,
// whereas this only retires an advisory on a job that already settled. Title is
// still excluded — it describes a work rather than asserting its identity.
func supersededJobsForCanonicalWork(ctx context.Context, tx *sql.Tx, w work.Work) ([]string, error) {
	identifiers := map[string]string{
		"doi": w.DOI, "pmid": w.PMID, "pmcid": w.PMCID, "arxiv": w.ArXiv, "isbn": w.ISBN, "openalex": w.OpenAlex,
	}
	seen := make(map[string]bool)
	var ids []string
	for kind, value := range identifiers {
		if value == "" {
			continue
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT j.id, j.state FROM jobs j
			JOIN identifiers i ON i.work_request_id = j.work_request_id
			WHERE i.kind = ? AND i.value = ? AND `+IdentifierNamesWork+`
			ORDER BY j.created_at DESC`, kind, value)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, state string
			if err := rows.Scan(&id, &state); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if Terminal(state) && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func firstLiveJob(ctx context.Context, tx *sql.Tx, query string, args ...any) (string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			return "", err
		}
		if !Terminal(state) {
			return id, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", nil
}

// FillWorkMetadata fills fields absent from the original request using
// resolver-observed metadata. Request values remain authoritative; conflicting
// identifiers fail closed rather than silently changing the requested work.
func (js *Store) FillWorkMetadata(ctx context.Context, jobID string, discovered work.Work) (*Row, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var requestID string
	var title, authorsJSON sql.NullString
	var year sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT w.id, w.title, w.authors_json, w.year
		FROM jobs j JOIN work_requests w ON w.id = j.work_request_id
		WHERE j.id = ?`, jobID).Scan(&requestID, &title, &authorsJSON, &year); err != nil {
		return nil, err
	}
	var authors []string
	if authorsJSON.Valid && authorsJSON.String != "" {
		if err := json.Unmarshal([]byte(authorsJSON.String), &authors); err != nil {
			return nil, fmt.Errorf("request %s authors: %w", requestID, err)
		}
	}
	if !title.Valid || title.String == "" {
		title.String, title.Valid = discovered.Title, discovered.Title != ""
	}
	if len(authors) == 0 && len(discovered.Authors) > 0 {
		authors = append([]string(nil), discovered.Authors...)
	}
	if !year.Valid || year.Int64 == 0 {
		year.Int64, year.Valid = int64(discovered.Year), discovered.Year != 0
	}
	encodedAuthors, err := json.Marshal(authors)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE work_requests SET title = ?, authors_json = ?, year = ? WHERE id = ?`,
		nullable(title.String), string(encodedAuthors), nullableInt(int(year.Int64)), requestID); err != nil {
		return nil, err
	}

	observed := map[string]string{
		"doi": discovered.DOI, "pmid": discovered.PMID, "pmcid": discovered.PMCID, "arxiv": discovered.ArXiv,
		"isbn": discovered.ISBN, "openalex": discovered.OpenAlex,
	}
	for kind, value := range observed {
		if value == "" {
			continue
		}
		var existing string
		err := tx.QueryRowContext(ctx,
			`SELECT value FROM identifiers WHERE work_request_id = ? AND kind = ?`, requestID, kind).Scan(&existing)
		switch {
		case err == nil && existing != value:
			return nil, fmt.Errorf("resolver metadata conflicts with requested %s: %q != %q", kind, value, existing)
		case err == nil:
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO identifiers(work_request_id, kind, value, raw, provenance) VALUES(?, ?, ?, ?, ?)`,
			requestID, kind, value, value, string(ProvenanceAdopted)); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, 'job.metadata_enriched', ?)`,
		jobID, store.Now(), `{"source":"resolver","policy":"fill_missing_only"}`); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return js.Get(ctx, jobID)
}

// NarrowPolicyAccessMode durably lowers a job's automation ceiling. It is
// monotone: an existing conservative or assisted policy is never widened, and
// an unset policy may only be set to the requested ceiling. The update is
// persisted before an action is opened so a restarted bridge cannot advertise
// the former, wider mode.
func (js *Store) NarrowPolicyAccessMode(ctx context.Context, jobID, ceiling string) error {
	rank := map[string]int{"conservative": 0, "assisted": 1, "delegated": 2}
	targetRank, ok := rank[ceiling]
	if !ok {
		return fmt.Errorf("invalid access mode ceiling %q", ceiling)
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var current string
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(json_extract(policy_json, '$.access_mode'), '') FROM jobs WHERE id = ?`,
		jobID).Scan(&current); err != nil {
		return err
	}
	current = strings.TrimSpace(current)
	if current != "" {
		currentRank, known := rank[current]
		if !known {
			return fmt.Errorf("job %s has invalid access mode %q", jobID, current)
		}
		if currentRank <= targetRank {
			return tx.Commit()
		}
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE jobs SET policy_json = json_set(policy_json, '$.access_mode', ?), updated_at = ? WHERE id = ?`,
		ceiling, store.Now(), jobID)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed != 1 {
		return ErrConflict
	}
	return tx.Commit()
}

// ReserveCost atomically charges one paid source attempt to a job. A nil limit
// tracks spend without imposing a ceiling. Zero-cost calls are not recorded.
func (js *Store) ReserveCost(ctx context.Context, jobID, source string, cost float64, limit *float64) error {
	if cost < 0 {
		return fmt.Errorf("negative job cost %.4f", cost)
	}
	if cost == 0 {
		return nil
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var spent float64
	if err := tx.QueryRowContext(ctx, `SELECT spent_usd FROM jobs WHERE id = ?`, jobID).Scan(&spent); err != nil {
		return err
	}
	if limit != nil && spent+cost > *limit+1e-9 {
		return &ErrCostExceeded{JobID: jobID, Source: source, Spent: spent, Cost: cost, Max: *limit}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE jobs SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?`,
		cost, store.Now(), jobID); err != nil {
		return err
	}
	detail, _ := json.Marshal(map[string]any{"source": source, "cost_usd": cost})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, 'job.cost_reserved', ?)`,
		jobID, store.Now(), string(detail)); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseReservedCost reverses a reservation when the paid source call did not
// start (for example, its durable monthly budget closed between checks).
func (js *Store) ReleaseReservedCost(ctx context.Context, jobID, source string, cost float64) error {
	if cost <= 0 {
		return nil
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`UPDATE jobs SET spent_usd = spent_usd - ?, updated_at = ?
		 WHERE id = ? AND spent_usd + 1e-9 >= ?`,
		cost, store.Now(), jobID, cost)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("cannot release unreserved job cost %.4f for %s", cost, jobID)
	}
	detail, _ := json.Marshal(map[string]any{"source": source, "cost_usd": cost})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, 'job.cost_released', ?)`,
		jobID, store.Now(), string(detail)); err != nil {
		return err
	}
	return tx.Commit()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

// Transition CAS-moves a job from -> to, appending an event in the same
// transaction. detail must be pre-redacted. retryAt applies to retry_wait;
// terminalReason applies to terminal states. Reaching any terminal state
// closes the job's open human actions ('resolved' on ready, 'cancelled'
// otherwise) so a finished job never strands an open action.
func (js *Store) Transition(ctx context.Context, jobID, from, to string, detail map[string]any, opts ...TransitionOpt) error {
	return js.transition(ctx, jobID, from, to, detail, opts...)
}

func (js *Store) transition(ctx context.Context, jobID, from, to string, detail map[string]any, opts ...TransitionOpt) error {
	if !allowed[from][to] {
		return fmt.Errorf("%w: %s -> %s not allowed", ErrConflict, from, to)
	}
	var cfg transitionCfg
	for _, o := range opts {
		o(&cfg)
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["from"], detail["to"] = from, to
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	now := store.Now()
	// A parked or terminal job is owned by nobody: release the lease so the
	// scheduler can re-claim it when it becomes runnable again.
	releaseLease := releasesLease(to) || cfg.staleBefore != ""

	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Whoever holds the durable lease now is the only hold this transition
	// may release: a claimant that registers between commit and unhold must
	// keep its entry.
	var txOwner sql.NullString
	if releaseLease {
		if err := tx.QueryRowContext(ctx, `SELECT lease_owner FROM jobs WHERE id = ?`, jobID).Scan(&txOwner); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE jobs SET state = ?, updated_at = ?,
		        retry_at = ?,
		        terminal_reason = COALESCE(?, terminal_reason),
		        artifact_sha256 = COALESCE(?, artifact_sha256),
		        selected_candidate_id = COALESCE(?, selected_candidate_id),
		        lease_owner = CASE WHEN ? THEN NULL ELSE lease_owner END,
		        lease_expires_at = CASE WHEN ? THEN NULL ELSE lease_expires_at END
		 WHERE id = ? AND state = ? AND acquisition_disposition = 'active' AND (? = '' OR updated_at = ?)
		   AND (? = '' OR lease_expires_at IS NULL OR lease_expires_at < ?)`,
		to, now, nullable(cfg.retryAt), nullable(cfg.terminalReason), nullable(cfg.artifactSHA), cfg.candidateID,
		releaseLease, releaseLease, jobID, from, cfg.revision, cfg.revision, cfg.staleBefore, cfg.staleBefore)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("%w: job %s not in state %s", ErrConflict, jobID, from)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)`,
		jobID, now, string(detailJSON)); err != nil {
		return err
	}
	// Record the acquisition edge whenever this transition attaches an artifact.
	// Inside the same transaction, and reading identity_result here rather than
	// from a caller argument, because artifacts.identity_result was just written
	// by THIS job's validation: capturing it now is what stops a later
	// acquisition of the same bytes from silently rewriting this job's finding
	// (ADR-0007). role is 'main' — components other than the main file are
	// recorded by AddComponent.
	if cfg.artifactSHA != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO job_artifacts (job_id, artifact_sha256, role, candidate_id, identity_result, created_at)
			SELECT ?, ?, 'main', j.selected_candidate_id, a.identity_result, ?
			  FROM jobs j JOIN artifacts a ON a.sha256 = ?
			 WHERE j.id = ?
			ON CONFLICT(job_id, role, artifact_sha256) DO UPDATE SET
			        candidate_id = excluded.candidate_id,
			        identity_result = excluded.identity_result`,
			jobID, cfg.artifactSHA, now, cfg.artifactSHA, jobID); err != nil {
			return err
		}
	}
	if Terminal(to) {
		if err := closeTerminalHumanActions(ctx, tx, jobID, to, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if releaseLease && txOwner.Valid {
		js.unholdJobIfHolder(jobID, txOwner.String)
	}
	if to == StateCancelled {
		js.notifyCancelled(jobID)
	}
	return nil
}

// closeTerminalHumanActions is the one transaction-local closure used by all
// terminal transitions. openurl_available is advisory and intentionally
// survives; every other open action belongs to the completed job and closes
// with it.
func closeTerminalHumanActions(ctx context.Context, tx *sql.Tx, jobID, to, now string) error {
	actionStatus := "cancelled"
	if to == StateReady || to == StateImported {
		actionStatus = "resolved"
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE human_actions SET status = ?, resolved_at = ?
		 WHERE job_id = ? AND status = 'open' AND kind != ?`,
		actionStatus, now, jobID, InformationalActionKind)
	return err
}

var (
	beforeTransitionTxForTest func() error
	beforeRepairTxForTest     func() error
)

func SetBeforeTransitionTxForTest(h func() error) { beforeTransitionTxForTest = h }
func SetBeforeRepairTxForTest(h func() error)     { beforeRepairTxForTest = h }

type TransitionTxConfig struct {
	RetryAt string
}

func (js *Store) TransitionTx(ctx context.Context, tx *sql.Tx, jobID, from, to string, detailJSON string, cfg TransitionTxConfig, now string) error {
	if beforeTransitionTxForTest != nil {
		if err := beforeTransitionTxForTest(); err != nil {
			return err
		}
	}
	if !allowed[from][to] {
		return fmt.Errorf("%w: %s -> %s not allowed", ErrConflict, from, to)
	}
	releaseLease := releasesLease(to)
	res, err := tx.ExecContext(ctx,
		"UPDATE jobs SET state = ?, updated_at = ?, retry_at = ?, terminal_reason = COALESCE(?, terminal_reason), artifact_sha256 = COALESCE(?, artifact_sha256), selected_candidate_id = COALESCE(?, selected_candidate_id), lease_owner = CASE WHEN ? THEN NULL ELSE lease_owner END, lease_expires_at = CASE WHEN ? THEN NULL ELSE lease_expires_at END WHERE id = ? AND state = ?",
		to, now, nullable(cfg.RetryAt), nil, nil, nil, releaseLease, releaseLease, jobID, from)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return fmt.Errorf("%w: job %s not in state %s", ErrConflict, jobID, from)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)", jobID, now, detailJSON); err != nil {
		return err
	}
	if Terminal(to) {
		if err := closeTerminalHumanActions(ctx, tx, jobID, to, now); err != nil {
			return err
		}
	}
	return nil
}

func (js *Store) RepairAwaitingHumanTx(ctx context.Context, tx *sql.Tx, jobID string, actionIDs []int64, detailJSON string, now string) error {
	if beforeRepairTxForTest != nil {
		if err := beforeRepairTxForTest(); err != nil {
			return err
		}
	}
	expected := make(map[int64]struct{}, len(actionIDs))
	for _, actionID := range actionIDs {
		if _, dup := expected[actionID]; dup {
			return fmt.Errorf("%w: duplicate human action %d", ErrConflict, actionID)
		}
		expected[actionID] = struct{}{}
	}
	res, err := tx.ExecContext(ctx, "UPDATE jobs SET state = ?, updated_at = ?, retry_at = NULL, lease_owner = NULL, lease_expires_at = NULL WHERE id = ? AND state = ? AND (lease_owner IS NULL OR lease_expires_at < ?)", StateResolving, now, jobID, StateAwaitingHuman, now)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed != 1 {
		return fmt.Errorf("%w: job %s is not an unleased awaiting_human job", ErrConflict, jobID)
	}
	openRows, err := tx.QueryContext(ctx, "SELECT id FROM human_actions WHERE job_id = ? AND status = 'open'", jobID)
	if err != nil {
		return err
	}
	open := make(map[int64]struct{}, len(expected))
	for openRows.Next() {
		var aid int64
		if err := openRows.Scan(&aid); err != nil {
			_ = openRows.Close()
			return err
		}
		if _, ok := expected[aid]; !ok {
			_ = openRows.Close()
			return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
		}
		open[aid] = struct{}{}
	}
	if err := openRows.Err(); err != nil {
		_ = openRows.Close()
		return err
	}
	if err := openRows.Close(); err != nil {
		return err
	}
	if len(open) != len(expected) {
		return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
	}
	if len(actionIDs) != 0 {
		placeholders := ""
		for i := range actionIDs {
			if i > 0 {
				placeholders += ","
			}
			placeholders += "?"
		}
		args := make([]any, 0, len(actionIDs)+2)
		args = append(args, now, jobID)
		for _, aid := range actionIDs {
			args = append(args, aid)
		}
		res, err = tx.ExecContext(ctx, "UPDATE human_actions SET status = 'resolved', resolved_at = ? WHERE job_id = ? AND status = 'open' AND id IN ("+placeholders+")", args...)
		if err != nil {
			return err
		}
		if changed, _ := res.RowsAffected(); changed != int64(len(actionIDs)) {
			return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)", jobID, now, detailJSON); err != nil {
		return err
	}
	return nil
}

// RepairAwaitingHuman atomically resolves a repair snapshot's open actions and
// returns an unleased parked job to resolving. The lease predicate must share
// this transaction: adoption can acquire its awaiting_human lease after
// maintenance read the page, and closing that handoff would lose the browser
// download that lease protects.
func (js *Store) RepairAwaitingHuman(ctx context.Context, jobID string, actionIDs []int64, detail map[string]any) error {
	expected := make(map[int64]struct{}, len(actionIDs))
	for _, actionID := range actionIDs {
		if _, duplicate := expected[actionID]; duplicate {
			return fmt.Errorf("%w: duplicate human action %d", ErrConflict, actionID)
		}
		expected[actionID] = struct{}{}
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["from"], detail["to"] = StateAwaitingHuman, StateResolving
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	now := store.Now()
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Whoever holds the durable lease now is the only hold this repair may
	// release (see transition).
	var txOwner sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT lease_owner FROM jobs WHERE id = ?`, jobID).Scan(&txOwner); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE jobs SET state = ?, updated_at = ?, retry_at = NULL,
		        lease_owner = NULL, lease_expires_at = NULL
		 WHERE id = ? AND state = ?
		   AND (lease_owner IS NULL OR lease_expires_at < ?)`,
		StateResolving, now, jobID, StateAwaitingHuman, now)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed != 1 {
		return fmt.Errorf("%w: job %s is not an unleased awaiting_human job", ErrConflict, jobID)
	}

	openRows, err := tx.QueryContext(ctx,
		`SELECT id FROM human_actions WHERE job_id = ? AND status = 'open'`, jobID)
	if err != nil {
		return err
	}
	open := make(map[int64]struct{}, len(expected))
	for openRows.Next() {
		var actionID int64
		if err := openRows.Scan(&actionID); err != nil {
			_ = openRows.Close()
			return err
		}
		if _, expectedAction := expected[actionID]; !expectedAction {
			_ = openRows.Close()
			return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
		}
		open[actionID] = struct{}{}
	}
	if err := openRows.Err(); err != nil {
		_ = openRows.Close()
		return err
	}
	if err := openRows.Close(); err != nil {
		return err
	}
	if len(open) != len(expected) {
		return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
	}

	if len(actionIDs) != 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(actionIDs)), ",")
		args := make([]any, 0, len(actionIDs)+2)
		args = append(args, now, jobID)
		for _, actionID := range actionIDs {
			args = append(args, actionID)
		}
		res, err = tx.ExecContext(ctx,
			`UPDATE human_actions SET status = 'resolved', resolved_at = ?
			 WHERE job_id = ? AND status = 'open' AND id IN (`+placeholders+`)`,
			args...)
		if err != nil {
			return err
		}
		if changed, _ := res.RowsAffected(); changed != int64(len(actionIDs)) {
			return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)`,
		jobID, now, string(detailJSON)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if txOwner.Valid {
		js.unholdJobIfHolder(jobID, txOwner.String)
	}
	return nil
}

// ParkWithHumanAction is RepairAwaitingHuman's inverse: it opens (or
// refreshes) the prompt a human must answer and performs the parking
// transition in ONE transaction, so the two halves of a park cannot disagree.
// Split across two commits, a failed transition leaves a stale open prompt on
// a job nobody is waiting on, and a failed open leaves a parked job with
// nothing for a human to act on; only the scheduler re-driving the unleased
// job papered over the first outcome.
//
// The transition uses ordinary Transition semantics — the caller holds the
// lease it is parking — rather than RepairAwaitingHuman's unleased predicate,
// which exists for maintenance acting on a job it does not own.
func (js *Store) ParkWithHumanAction(ctx context.Context, jobID, from, to, actionKind, actionDetail string,
	detail map[string]any, access AccessClassification, opts ...OpenHumanActionOption,
) error {
	return js.parkWithHumanAction(ctx, jobID, from, to, actionKind, actionDetail, detail, access, nil, opts...)
}

// parkWithHumanAction is ParkWithHumanAction with an optional step that runs
// first in the same transaction. before must use tx only.
func (js *Store) parkWithHumanAction(ctx context.Context, jobID, from, to, actionKind, actionDetail string,
	detail map[string]any, access AccessClassification, before func(tx *sql.Tx, now string) error, opts ...OpenHumanActionOption,
) error {
	if !allowed[from][to] {
		return fmt.Errorf("%w: %s -> %s not allowed", ErrConflict, from, to)
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["from"], detail["to"] = from, to
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	now := store.Now()
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if before != nil {
		if err := before(tx, now); err != nil {
			return err
		}
	}
	if _, err := js.OpenHumanActionTx(ctx, tx, jobID, actionKind, actionDetail, now, access, opts...); err != nil {
		return err
	}
	if err := js.TransitionTx(ctx, tx, jobID, from, to, string(detailJSON), TransitionTxConfig{}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RepairParkWithAction atomically moves an unleased human park only when its
// open actions still match the maintenance snapshot, then opens the replacement
// human action. The lease and action predicates share one transaction so a
// browser adopter that wins after maintenance reads cannot lose its download.
func (js *Store) RepairParkWithAction(ctx context.Context, jobID, from, to string, actionIDs []int64,
	actionKind, actionDetail string, detail map[string]any, access AccessClassification, opts ...OpenHumanActionOption,
) error {
	if !allowed[from][to] {
		return fmt.Errorf("%w: %s -> %s not allowed", ErrConflict, from, to)
	}
	var options openHumanActionOptions
	if err := access.apply(&options); err != nil {
		return err
	}
	for _, option := range opts {
		if option == nil {
			continue
		}
		if err := option(&options); err != nil {
			return err
		}
	}
	if options.binding != nil && actionKind != "verify_identity" && actionKind != "unsafe_pdf" {
		return errors.New("human action binding is only valid for verify_identity or unsafe_pdf")
	}
	expected := make(map[int64]struct{}, len(actionIDs))
	for _, actionID := range actionIDs {
		if _, duplicate := expected[actionID]; duplicate {
			return fmt.Errorf("%w: duplicate human action %d", ErrConflict, actionID)
		}
		expected[actionID] = struct{}{}
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["from"], detail["to"] = from, to
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	now := store.Now()
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Whoever holds the durable lease now is the only hold this repair may
	// release (see transition).
	var txOwner sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT lease_owner FROM jobs WHERE id = ?`, jobID).Scan(&txOwner); err != nil {
		return err
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE jobs SET state = ?, updated_at = ?, retry_at = NULL,
		        lease_owner = NULL, lease_expires_at = NULL
		 WHERE id = ? AND state = ?
		   AND (lease_owner IS NULL OR lease_expires_at < ?)`,
		to, now, jobID, from, now)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed != 1 {
		return fmt.Errorf("%w: job %s is not an unleased %s job", ErrConflict, jobID, from)
	}

	openRows, err := tx.QueryContext(ctx,
		`SELECT id FROM human_actions WHERE job_id = ? AND status = 'open'`, jobID)
	if err != nil {
		return err
	}
	open := make(map[int64]struct{}, len(expected))
	for openRows.Next() {
		var actionID int64
		if err := openRows.Scan(&actionID); err != nil {
			_ = openRows.Close()
			return err
		}
		if _, expectedAction := expected[actionID]; !expectedAction {
			_ = openRows.Close()
			return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
		}
		open[actionID] = struct{}{}
	}
	if err := openRows.Err(); err != nil {
		_ = openRows.Close()
		return err
	}
	if err := openRows.Close(); err != nil {
		return err
	}
	if len(open) != len(expected) {
		return fmt.Errorf("%w: open actions changed for job %s", ErrConflict, jobID)
	}

	if options.inheritResolvedHandoffAuth {
		err = tx.QueryRowContext(ctx, `
			SELECT requires_auth FROM human_actions
			 WHERE job_id = ? AND kind = 'openurl_handoff' AND status = 'resolved'
			 ORDER BY resolved_at DESC, id DESC
			 LIMIT 1`, jobID).Scan(&options.requiresAuth)
		switch {
		case err == nil:
		case errors.Is(err, sql.ErrNoRows):
			// A missing handoff cannot prove the work is open access, so do not
			// send a user toward a provider page with false no-login guidance.
			options.requiresAuth = true
		default:
			return err
		}
	}

	var actionID int64
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM human_actions
		 WHERE job_id = ? AND kind = ? AND status = 'open'
		 ORDER BY id ASC LIMIT 1`, jobID, actionKind).Scan(&actionID)
	switch {
	case err == nil:
		if options.binding == nil {
			_, err = tx.ExecContext(ctx,
				`UPDATE human_actions SET detail = ?, requires_auth = ?, blocked_by = ?, diagnosis = ?, revision = revision + 1 WHERE id = ?`,
				nullable(actionDetail), options.requiresAuth, options.blockedBy, nullable(options.diagnosis), actionID)
		} else {
			_, err = tx.ExecContext(ctx, `
				UPDATE human_actions
				SET detail = ?, requires_auth = ?, blocked_by = ?, diagnosis = ?, candidate_id = ?, quarantine_path = ?, quarantine_sha256 = ?, review_evidence = ?,
					revision = revision + 1
				WHERE id = ?`,
				nullable(actionDetail), options.requiresAuth, options.blockedBy, nullable(options.diagnosis), options.binding.CandidateID, options.binding.QuarantinePath,
				options.binding.QuarantineSHA256, nullable(options.reviewEvidence), actionID)
		}
	case errors.Is(err, sql.ErrNoRows):
		binding := options.binding
		candidateID, path, sha := any(nil), "", ""
		if binding != nil {
			candidateID, path, sha = binding.CandidateID, binding.QuarantinePath, binding.QuarantineSHA256
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO human_actions
				(job_id, kind, status, detail, requires_auth, blocked_by, diagnosis, candidate_id, quarantine_path, quarantine_sha256, review_evidence, revision, created_at)
			VALUES (?, ?, 'open', ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			jobID, actionKind, nullable(actionDetail), options.requiresAuth, options.blockedBy, nullable(options.diagnosis), candidateID, path, sha, nullable(options.reviewEvidence), now)
	default:
		return err
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)`,
		jobID, now, string(detailJSON)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if txOwner.Valid {
		js.unholdJobIfHolder(jobID, txOwner.String)
	}
	return nil
}

type transitionCfg struct {
	retryAt        string
	terminalReason string
	artifactSHA    string
	candidateID    any
	// revision, when set, is the updated_at the job must still have.
	revision string
	// Recovery must not rewind a lease renewed since the startup scan.
	staleBefore string
}

// TransitionOpt customizes a transition.
type TransitionOpt func(*transitionCfg)

// WithRetryAt schedules the next attempt for a retry_wait transition.
func WithRetryAt(t time.Time) TransitionOpt {
	return func(c *transitionCfg) { c.retryAt = store.FormatTime(t) }
}

// WithTerminalReason records why a job ended.
func WithTerminalReason(reason TerminalReason) TransitionOpt {
	return func(c *transitionCfg) { c.terminalReason = string(reason) }
}

// WithArtifact links the accepted artifact.
func WithArtifact(sha string) TransitionOpt {
	return func(c *transitionCfg) { c.artifactSHA = sha }
}

// WithCandidate records the selected candidate.
func WithCandidate(id int64) TransitionOpt {
	return func(c *transitionCfg) { c.candidateID = id }
}

// ClaimNext leases the next runnable job: queued always; retry_wait when due.
// Mid-flight stages are claimable when unowned (the durable result of
// RecoverStale) or when their prior lease expired. Queue classes and their
// fairness bounds choose among the runnable jobs (see selectRunnable). A job
// this process holds for a live worker is never re-handed to another owner:
// after a wall-clock jump its durable lease text can read as expired while the
// holder is still alive. The hold check consults the durable owner too, so a
// hold left behind by a completed attempt (its transition cleared the lease)
// never blocks the job's next claim.
func (js *Store) ClaimNext(ctx context.Context, owner string, lease time.Duration) (*Row, error) {
	// One local claimant at a time from select through register: two workers
	// must not act on one expired-looking row, and the timestamps below are
	// computed after any stall, not before it.
	js.heldMu.Lock()
	defer js.heldMu.Unlock()

	selection, err := js.selectRunnable(ctx, owner)
	if err != nil || selection == nil {
		return nil, err
	}
	id := selection.id
	if claimNextBeforeUpdateForTest != nil {
		claimNextBeforeUpdateForTest(id)
	}
	n, err := js.leaseRunnable(ctx, id, owner, lease)
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, nil // lost the race; caller loops
	}
	row, err := js.claimedRow(ctx, id, owner)
	if err != nil || row == nil {
		return nil, err // a lease that moved on is no claim and leaves no hold
	}
	if js.held == nil {
		js.held = make(map[string]string)
	}
	js.held[id] = owner
	js.fairness.served(selection.class, selection.offered)
	if len(selection.offered) > 1 {
		js.recordSelection(ctx, selection)
	}
	return row, nil
}

// unholdLease forgets a local hold when its owner releases or loses it. Only
// the recorded owner clears the entry, so a steal by another worker (local or
// remote) never resurrects the loser as a holder.
func (js *Store) unholdLease(jobID, owner string) {
	js.heldMu.Lock()
	defer js.heldMu.Unlock()
	if cur, ok := js.held[jobID]; ok && cur == owner {
		delete(js.held, jobID)
	}
}

// unholdJobIfHolder forgets the local hold on jobID, but only if holder is
// still the recorded owner. A transition that cleared the durable lease
// reads the owner inside its own transaction and passes it here after
// commit: a claimant that registered between commit and this call keeps its
// entry, since the recorded owner no longer matches.
func (js *Store) unholdJobIfHolder(jobID, holder string) {
	js.heldMu.Lock()
	defer js.heldMu.Unlock()
	if cur, ok := js.held[jobID]; ok && cur == holder {
		delete(js.held, jobID)
	}
}

// Claim leases one specific runnable job using the same durable lease
// predicate as ClaimNext. Maintenance callers use this when a secondary
// durable table points at a job and must not accidentally claim another job.
// A job this process holds for a live worker is never re-handed to another
// owner; a hold left behind by a completed attempt (its transition cleared
// the lease) never blocks the next claim.
func (js *Store) Claim(ctx context.Context, jobID, owner string, lease time.Duration) (*Row, error) {
	db := js.S.DB()
	// One local claimant at a time from check through register, as in
	// ClaimNext.
	js.heldMu.Lock()
	defer js.heldMu.Unlock()
	if holder, ok := js.held[jobID]; ok && holder != owner {
		var dbOwner sql.NullString
		serr := db.QueryRowContext(ctx, `SELECT lease_owner FROM jobs WHERE id = ?`, jobID).Scan(&dbOwner)
		if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
			return nil, serr
		}
		if serr == nil && dbOwner.Valid && dbOwner.String == holder {
			return nil, nil // held by a live local worker; never steal it
		}
	}
	n, err := js.leaseRunnable(ctx, jobID, owner, lease)
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, nil
	}
	row, err := js.claimedRow(ctx, jobID, owner)
	if err != nil || row == nil {
		return nil, err // a lease that moved on is no claim and leaves no hold
	}
	if js.held == nil {
		js.held = make(map[string]string)
	}
	js.held[jobID] = owner
	return row, nil
}

// claimNextBeforeUpdateForTest runs between ClaimNext's candidate select and
// its decisive lease update, with heldMu held, so a test can commit a
// concurrent transition in that window.
var claimNextBeforeUpdateForTest func(jobID string)

// leaseRunnable is the decisive lease write shared by ClaimNext and Claim. It
// re-judges the whole runnable predicate, not only lease expiry: a transition
// that commits after the caller chose the row clears the lease, and the row
// may then be parked, terminal or waiting on a retry_at in the future. The
// timestamps are taken here, after any stall, so expiry and retry_at are
// judged as of now and the new lease is born valid.
func (js *Store) leaseRunnable(ctx context.Context, jobID, owner string, lease time.Duration) (int64, error) {
	now := store.Now()
	expires := store.FormatTime(time.Now().Add(lease))
	res, err := js.S.DB().ExecContext(ctx, `
		UPDATE jobs SET lease_owner = ?, lease_expires_at = ?
		WHERE id = ? AND (
			(state = 'queued' AND (lease_owner IS NULL OR lease_expires_at < ?))
		 OR (state = 'retry_wait' AND retry_at <= ? AND (lease_owner IS NULL OR lease_expires_at < ?))
		 OR (state IN ('resolving','fetching','validating') AND (lease_owner IS NULL OR lease_expires_at < ?))
		)`, owner, expires, jobID, now, now, now, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// claimedRow reads a job this owner has just leased. A failed read releases
// the lease again: the caller never learns it holds the job, so nobody would
// heartbeat or release it, and the job would sit unclaimable until expiry.
// A read that no longer shows this owner's lease is no claim: a transition
// committed between the lease write and this read took the job away, and
// another worker may already hold it.
func (js *Store) claimedRow(ctx context.Context, jobID, owner string) (*Row, error) {
	row, err := js.Get(ctx, jobID)
	if err != nil {
		_, _ = js.S.DB().ExecContext(context.Background(),
			`UPDATE jobs SET lease_owner = NULL, lease_expires_at = NULL WHERE id = ? AND lease_owner = ?`,
			jobID, owner)
		return nil, err
	}
	if row.LeaseOwner != owner {
		return nil, nil
	}
	return row, nil
}

// Heartbeat extends a held lease.
func (js *Store) Heartbeat(ctx context.Context, jobID, owner string, lease time.Duration) error {
	expires := store.FormatTime(time.Now().Add(lease))
	res, err := js.S.DB().ExecContext(ctx,
		`UPDATE jobs SET lease_expires_at = ? WHERE id = ? AND lease_owner = ?`, expires, jobID, owner)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	// A processor's final transition releases its lease. A heartbeat already
	// in flight may observe that committed state before processLease cancels its
	// ticker; treating that completion race as lost ownership makes clean
	// scheduler shutdown fail nondeterministically, and a processor may keep
	// working after its own terminal or parked transition (auto-import, ready
	// hook), so those states stay a normal completion.
	var state string
	if err := js.S.DB().QueryRowContext(ctx, `SELECT state FROM jobs WHERE id = ?`, jobID).Scan(&state); err != nil {
		return err
	}
	// Cancelled is the exception: a processor never cancels its own job, so a
	// cancelled job whose lease is gone was cancelled from outside while this
	// holder was still working. That is a lost lease, and the holder must stop
	// at the cancellation boundary instead of finishing provider, filesystem
	// and publication work for a job the user already ended.
	if state != StateCancelled && releasesLease(state) {
		js.unholdLease(jobID, owner)
		return nil
	}
	// The lease moved on (a wall-clock jump let another worker steal it,
	// recovery rewound it, or the job was cancelled). This process no longer
	// holds the job, so forget the local hold; the scheduler abandons the
	// attempt quietly instead of treating a lost lease as a daemon-fatal
	// error.
	js.unholdLease(jobID, owner)
	return fmt.Errorf("%w: lease on %s not held by %s (job state %s)", ErrConflict, jobID, owner, state)
}

// Release drops a lease without changing state (job becomes claimable).
func (js *Store) Release(ctx context.Context, jobID, owner string) error {
	js.unholdLease(jobID, owner)
	_, err := js.S.DB().ExecContext(ctx,
		`UPDATE jobs SET lease_owner = NULL, lease_expires_at = NULL WHERE id = ? AND lease_owner = ?`, jobID, owner)
	return err
}

// Cancel moves a nonterminal job to cancelled. Repeated cancellation and
// cancellation after any terminal result are idempotent no-ops.
func (js *Store) Cancel(ctx context.Context, jobID string, reason TerminalReason) error {
	for {
		row, err := js.Get(ctx, jobID)
		if err != nil {
			return err
		}
		if Terminal(row.State) {
			return nil
		}
		err = js.transition(ctx, jobID, row.State, StateCancelled,
			map[string]any{"reason": string(reason)}, WithTerminalReason(reason))
		if errors.Is(err, ErrConflict) {
			continue
		}
		return err
	}
}

// CancelReviewed cancels a job only while it is still as a person saw it: in
// state from, last updated at revision. Anything else is ErrConflict.
func (js *Store) CancelReviewed(ctx context.Context, jobID, from, revision string, reason TerminalReason) error {
	return js.transition(ctx, jobID, from, StateCancelled, map[string]any{"reason": string(reason)},
		WithTerminalReason(reason), func(c *transitionCfg) { c.revision = revision })
}

// CheckRetryable reports whether a job may be retried: the same rule Retry
// enforces inside its transaction, exposed so callers that act before the
// retry (such as capture-lease cleanup) can refuse the same jobs Retry itself
// would refuse, instead of acting on a wider set. A due retry_wait job under a
// live lease is already being dispatched by the worker that claimed it;
// retrying it would clear that lease and let a second worker run the job
// beside the first.
func CheckRetryable(row *Row) error {
	switch row.State {
	case StateRetryWait, StateFailed, StateUnavailable:
	default:
		return fmt.Errorf("%w: %s cannot be retried%s", ErrConflict, row.State, retryRemedy(row.State))
	}
	if row.LeaseOwner != "" && row.LeaseExpiresAt >= store.Now() {
		return fmt.Errorf("%w: job %s is already being dispatched; it needs no retry", ErrConflict, row.ID)
	}
	return nil
}

// retryRemedy names the command that does apply to a state retry refuses, so
// the refusal is a next step rather than a dead end. Other states add nothing:
// a live job is already moving, and a settled one has nothing to reopen.
func retryRemedy(state string) string {
	switch state {
	case StateCancelled:
		return "; submit the work again with `papio acquire`"
	case StateAwaitingHuman:
		return "; open its handoff with `papio actions open`, or use `papio jobs redrive`"
	case StateNeedsReview:
		return "; resolve its review with `papio actions resolve`"
	}
	return ""
}

// CheckRetry answers whether Retry would accept the job, changing nothing.
func (js *Store) CheckRetry(ctx context.Context, jobID string) error {
	row, err := js.Get(ctx, jobID)
	if err != nil {
		return err
	}
	if err := CheckRetryable(row); err != nil {
		return err
	}
	return liveJobSharingRequest(ctx, js.S.DB(), jobID)
}

// Retry explicitly reopens a retry-wait, failed, or unavailable job at the
// durable resolving boundary. Ready, cancelled, active, and human-parked jobs
// require their dedicated command instead of silently changing meaning.
func (js *Store) Retry(ctx context.Context, jobID string) error {
	return js.retry(ctx, jobID, 0, 0, nil)
}

// RetryFromAction requires that the selected action still belongs to this job
// at the rendered revision. Release the old capture lease only after the fence
// succeeds, but before publishing the new attempt. release must not use the DB.
func (js *Store) RetryFromAction(ctx context.Context, jobID string, actionID, revision int64, release func(context.Context, string) error) error {
	if actionID <= 0 || revision <= 0 {
		return ErrConflict
	}
	return js.retry(ctx, jobID, actionID, revision, release)
}

func (js *Store) retry(ctx context.Context, jobID string, actionID, revision int64, release func(context.Context, string) error) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	current := Row{ID: jobID}
	if err := tx.QueryRowContext(ctx,
		`SELECT state, COALESCE(lease_owner,''), COALESCE(lease_expires_at,'') FROM jobs WHERE id = ?`,
		jobID).Scan(&current.State, &current.LeaseOwner, &current.LeaseExpiresAt); err != nil {
		return err
	}
	if err := CheckRetryable(&current); err != nil {
		return err
	}
	if err := liveJobSharingRequest(ctx, tx, jobID); err != nil {
		return err
	}
	from := current.State
	now := store.Now()
	result, err := tx.ExecContext(ctx,
		`UPDATE jobs SET state = 'resolving', updated_at = ?, enqueued_at = ?, lease_owner = NULL,
		        lease_expires_at = NULL, retry_at = NULL, terminal_reason = NULL,
		        selected_candidate_id = NULL, artifact_sha256 = NULL
		  WHERE id = ? AND state = ? AND (lease_owner IS NULL OR lease_expires_at < ?)`, now, now, jobID, from, now)
	if err != nil {
		return err
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		return ErrConflict
	}
	if actionID != 0 {
		var unchanged bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM human_actions WHERE job_id=? AND id=? AND revision=? AND status='open'
		)`, jobID, actionID, revision).Scan(&unchanged); err != nil {
			return err
		}
		if !unchanged {
			return fmt.Errorf("%w: retry action changed; refresh the inbox", ErrConflict)
		}
	}
	// Every other open action is closed by the terminal transition itself, but
	// the conservative-mode advisory is exempt there and in the startup sweep so
	// its trace survives on a job that stayed unavailable. The allowed table gives
	// unavailable no outbound edge; Retry is one of the operator edges out of it
	// (ReopenUnavailableTx is another), and it is the user acting on exactly the
	// advice the advisory gives - switch access mode and retry. Left open it
	// outlives its own remedy and keeps
	// telling the user to do the thing they just did, even once the job reaches
	// ready. Re-exhausting in conservative mode opens it again.
	cancelled, err := tx.ExecContext(ctx,
		`UPDATE human_actions SET status = 'cancelled', resolved_at = ?
		  WHERE job_id = ? AND kind = ? AND status = 'open'`,
		now, jobID, InformationalActionKind)
	if err != nil {
		return err
	}
	advisories, err := cancelled.RowsAffected()
	if err != nil {
		return err
	}
	// Releasing the pinned access mode is the other half of cancelling that
	// advisory, and without it the remedy the advisory names cannot work. The
	// advisory says "a route exists; this mode will not take it", the operator
	// widens access_mode and retries — but the job snapshots its mode at submit
	// time and the decision path reads that snapshot, so the retry would
	// re-exhaust under the same conservative mode and reopen the same advisory
	// forever. Clearing it lets the job follow the operator's current
	// configuration from here, which is precisely the decision they just made.
	// Scoped to jobs that actually carry the advisory: an ordinary failed or
	// retry-wait retry keeps whatever mode it was submitted with.
	if advisories > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE jobs SET policy_json = json_set(policy_json, '$.access_mode', '') WHERE id = ?`,
			jobID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE candidates SET status = 'pending'
		  WHERE job_id = ? AND status IN ('fetching','retryable')`, jobID); err != nil {
		return err
	}
	// Only jobs retry grants a fresh acquisition budget. Browser redrives
	// share retry reasons with automatic paths, so reason alone is not authority.
	detail, _ := json.Marshal(map[string]any{
		"from": from, "to": StateResolving, "reason": "explicit_retry", "retry_budget_reset": true,
	})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, 'job.retry_requested', ?)`,
		jobID, now, string(detail)); err != nil {
		return err
	}
	if release != nil {
		if err := release(ctx, jobID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecoverStale rewinds expired mid-flight jobs to resolving: bearer URLs and
// quarantine temp files are per-attempt, so the durable boundary is the
// candidate set, which re-ranks deterministically. Content addressing makes
// re-fetches duplicate-free. Returns the rewound job IDs.
func (js *Store) RecoverStale(ctx context.Context) ([]string, error) {
	// Recovery runs before any worker starts, so no local holder is alive:
	// drop local holds left by a previous run in this process (a scheduler
	// that stops mid-attempt skips Release on its way out).
	js.heldMu.Lock()
	js.held = nil
	js.heldMu.Unlock()
	now := store.Now()
	rows, err := js.S.DB().QueryContext(ctx,
		`SELECT id, state FROM jobs WHERE state IN ('resolving','fetching','validating') AND (lease_expires_at IS NULL OR lease_expires_at < ?)`, now)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type stale struct{ id, state string }
	var found []stale
	for rows.Next() {
		var s stale
		if err := rows.Scan(&s.id, &s.state); err != nil {
			_ = rows.Close()
			return nil, err
		}
		found = append(found, s)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var recovered []string
	for _, s := range found {
		if s.state == StateResolving {
			// Already at the durable boundary; clear only a still-stale lease.
			result, err := js.S.DB().ExecContext(ctx,
				`UPDATE jobs SET lease_owner = NULL, lease_expires_at = NULL
				 WHERE id = ? AND state = 'resolving'
				   AND (lease_expires_at IS NULL OR lease_expires_at < ?)`, s.id, now)
			if err != nil {
				return recovered, err
			}
			if changed, _ := result.RowsAffected(); changed == 1 {
				recovered = append(recovered, s.id)
			}
			continue
		}
		if err := js.Transition(ctx, s.id, s.state, StateResolving, map[string]any{"reason": "crash_recovery"},
			func(cfg *transitionCfg) { cfg.staleBefore = now }); err != nil {
			if errors.Is(err, ErrConflict) {
				continue // moved on concurrently; this pass did not rewind it
			}
			return recovered, err
		}
		recovered = append(recovered, s.id)
	}
	return recovered, nil
}

// InformationalActionKind marks the one advisory action that legitimately
// stays open on a terminal job: conservative mode records that an
// institutional OpenURL exists without opening it, and that trace must
// survive both the terminal transition and the startup sweep.
const InformationalActionKind = "openurl_available"

// CloseStaleHumanActions cancels open non-advisory actions for jobs that have
// already reached a terminal state. It repairs rows left by older daemon
// versions.
func (js *Store) CloseStaleHumanActions(ctx context.Context) error {
	_, err := js.S.DB().ExecContext(ctx,
		`UPDATE human_actions SET status = 'cancelled', resolved_at = ?
		 WHERE status = 'open'
		   AND kind != ?
		   AND EXISTS (
		       SELECT 1 FROM jobs
		       WHERE jobs.id = human_actions.job_id
		         AND jobs.state IN ('ready', 'imported', 'unavailable', 'failed', 'cancelled')
		   )`, store.Now(), InformationalActionKind)
	return err
}

// SweepTerminalQuarantine removes abandoned per-job download files only after
// their jobs become terminal. Human-review states deliberately retain their
// quarantine directory because action details point users to those files.
func (js *Store) SweepTerminalQuarantine(ctx context.Context) error {
	if js == nil || js.S == nil {
		return errors.New("job store is not initialized")
	}
	artifacts, err := artifact.New(filepath.Dir(js.S.Path()))
	if err != nil {
		return fmt.Errorf("open artifact layout: %w", err)
	}
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT id FROM jobs
		 WHERE state IN ('ready', 'imported', 'unavailable', 'failed', 'cancelled')`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var cleanupErr error
	for _, id := range ids {
		if err := js.cleanTerminalQuarantine(ctx, artifacts, id); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("clean terminal quarantine for %s: %w", id, err))
		}
	}
	return cleanupErr
}

// cleanTerminalQuarantine takes the writer fence across the filesystem cleanup.
// A prepared publication owns quarantine bytes, even when its job is terminal.
func (js *Store) cleanTerminalQuarantine(ctx context.Context, artifacts *artifact.Store, jobID string) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE jobs SET updated_at = updated_at
		 WHERE id = ? AND state IN ('ready', 'imported', 'unavailable', 'failed', 'cancelled')`, jobID)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed != 1 {
		return nil
	}
	var one int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM artifact_publications WHERE job_id = ? LIMIT 1`, jobID).Scan(&one)
	if err == nil {
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := artifacts.CleanQuarantine(jobID); err != nil {
		return err
	}
	return tx.Commit()
}

// The identifiers primary key gives one value per work and kind. Aggregate
// only this work's indexed range so identifiers never multiply page rows.
const jobRowSelect = `
		SELECT j.id, j.work_request_id, j.state, j.policy_json, j.artifact_sha256, j.selected_candidate_id,
		       j.spent_usd, j.terminal_reason, j.retry_at, j.created_at, j.updated_at,
		       COALESCE(j.lease_owner,''), COALESCE(j.lease_expires_at,''),
		       COALESCE(w.title,''), COALESCE(w.authors_json,'[]'), COALESCE(w.year,0), COALESCE(w.zotio_item_key,''),
		       COALESCE(w.work_type,''), COALESCE(w.book_title,''), COALESCE(w.book_isbn,''), COALESCE(w.book_doi,''),
		       (SELECT json_group_object(kind, value) FROM identifiers WHERE work_request_id = j.work_request_id)
		FROM jobs j JOIN work_requests w ON w.id = j.work_request_id`

// Get loads one job row with its work-request identity.
func (js *Store) Get(ctx context.Context, jobID string) (*Row, error) {
	var r Row
	if err := r.scanJobRow(js.S.DB().QueryRowContext(ctx, jobRowSelect+` WHERE j.id = ?`, jobID).Scan); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *Row) scanJobRow(scan func(...any) error) error {
	var polJSON string
	var identifiers []byte
	var artifact, terminal, retryAt sql.NullString
	var selected sql.NullInt64
	err := scan(
		&r.ID, &r.WorkRequestID, &r.State, &polJSON, &artifact, &selected, &r.SpentUSD, &terminal, &retryAt, &r.CreatedAt, &r.UpdatedAt,
		&r.LeaseOwner, &r.LeaseExpiresAt, &r.Work.Title, &jsonScanner{&r.Work.Authors}, &r.Work.Year, &r.ZotioItemKey,
		&r.Work.Book.Type, &r.Work.Book.Title, &r.Work.Book.ISBN, &r.Work.Book.DOI, &identifiers)
	if err != nil {
		return err
	}
	r.ArtifactSHA256, r.SelectedCandidateID, r.RetryAt = artifact.String, selected.Int64, retryAt.String
	if terminal.Valid && terminal.String != "" {
		r.TerminalReason = string(NormalizeTerminalReason(terminal.String))
	}
	if err := decodePolicy(polJSON, &r.Policy); err != nil {
		return fmt.Errorf("job %s policy: %w", r.ID, err)
	}
	if err := json.Unmarshal(identifiers, &r.Work); err != nil {
		return fmt.Errorf("job %s identifiers: %w", r.ID, err)
	}
	return nil
}

// LeaseActive reports whether the row is still protected from a competing
// state transition. A malformed persisted lease is treated as active so repair
// code cannot discard a browser download while ownership is uncertain.
func (r Row) LeaseActive(now time.Time) bool {
	if r.LeaseOwner == "" {
		return false
	}
	expires, err := time.Parse(time.RFC3339Nano, r.LeaseExpiresAt)
	return err != nil || !expires.Before(now)
}

// jsonScanner scans a JSON array column into a []string.
type jsonScanner struct{ dst *[]string }

func (j *jsonScanner) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		return nil
	case string:
		return json.Unmarshal([]byte(v), j.dst)
	case []byte:
		return json.Unmarshal(v, j.dst)
	default:
		return fmt.Errorf("unexpected authors column type %T", src)
	}
}

// ListLimitMax and ListLimitDefault bound Store.List's limit parameter: a
// caller-supplied limit outside (0, ListLimitMax] resets to ListLimitDefault.
// Exported so internal/cli can compute the same effective limit the daemon
// will actually use instead of comparing a returned row count against the
// raw --limit flag (which is a different number whenever it is out of
// range) — see internal/agentjson.Capped and its callers.
const (
	ListLimitMax     = 500
	ListLimitDefault = 100
)

// List returns jobs, optionally filtered by state, newest first.
func (js *Store) List(ctx context.Context, state string, limit int) ([]Row, error) {
	rows, _, err := js.listJobs(ctx, state, "", EffectiveListLimit(limit), false)
	return rows, err
}

// ListPage returns one bounded page of jobs and whether more rows exist behind
// it. The flag is a proof, not an inference: the query reaches one row past the
// limit and reports whether it was there, so a cohort-scale consumer can tell a
// full page from a complete list (ADR-0007). Comparing len(rows) against the
// requested limit cannot — an exactly-full final page is indistinguishable from
// a truncated one.
func (js *Store) ListPage(ctx context.Context, state string, limit int) ([]Row, bool, error) {
	return js.listJobs(ctx, state, "", EffectiveListLimit(limit), true)
}

// ListPageFor is ListPage narrowed to one consumer's submissions. An empty
// consumer is unfiltered, exactly as an empty state is.
//
// The filter is applied in SQL rather than to a fetched page because the page
// bound and its truncation proof have to describe the rows the caller asked
// for: filtering afterwards would return a short page and claim it was
// complete.
func (js *Store) ListPageFor(ctx context.Context, state, consumer string, limit int) ([]Row, bool, error) {
	return js.listJobs(ctx, state, consumer, EffectiveListLimit(limit), true)
}

// EffectiveListLimit resolves a caller-supplied limit the way the store applies
// it, so a caller never has to reimplement the clamp.
//
// An over-large limit clamps DOWN TO THE MAXIMUM rather than resetting to the
// default. Resetting made the function non-monotonic — asking for 600 returned
// 100, fewer rows than asking for 500 — and it did so silently, in the
// direction of under-reporting, which is the worst way to be wrong for the
// people who pass a large limit: they are counting. Two separate consumers
// walked into it on the same day, each concluding the daemon held a fraction
// of the jobs it actually held. Unspecified still means the default.
func EffectiveListLimit(limit int) int {
	if limit <= 0 {
		return ListLimitDefault
	}
	if limit > ListLimitMax {
		return ListLimitMax
	}
	return limit
}

// listJobs fetches limit rows, or limit+1 when probing so the caller learns
// whether the page is partial. limit must already be effective.
func (js *Store) listJobs(ctx context.Context, state, consumer string, limit int, probe bool) ([]Row, bool, error) {
	fetch := limit
	if probe {
		fetch++
	}
	q := `SELECT id FROM jobs j`
	args := []any{}
	where := []string{`forgotten_at IS NULL`}
	if state != "" {
		where = append(where, `state = ?`)
		args = append(args, state)
		if state == StateReady {
			where = append(where, `acquisition_disposition = 'active'`)
		}
	}
	if consumer != "" {
		where = append(where, `consumer = ?`)
		args = append(args, consumer)
	}
	q += ` WHERE ` + strings.Join(where, ` AND `)
	return js.queryJobPage(ctx, q, append(args, fetch), limit, ` ORDER BY j.created_at DESC, j.rowid ASC`)
}

// Limit the narrow ID query before loading metadata. Repeat its order on the
// join because SQL does not guarantee the order of a subquery's output.
func (js *Store) queryJobPage(ctx context.Context, ids string, args []any, limit int, order string) ([]Row, bool, error) {
	q := jobRowSelect + ` JOIN (` + ids + order + ` LIMIT ?) page ON page.id = j.id` + order
	rows, err := js.S.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]Row, 0)
	for rows.Next() {
		if len(out) == limit {
			// The extra row proves truncation; do not decode its policy.
			return out, true, rows.Close()
		}
		if len(out) == 0 {
			out = make([]Row, 0, limit)
		}
		out = out[:len(out)+1]
		if err := out[len(out)-1].scanJobRow(rows.Scan); err != nil {
			return nil, false, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, false, nil
}

// ListOldest returns the next bounded maintenance page in stable oldest-first
// order. It resumes after the prior page for the same consumer and state set
// and wraps only after reaching the end, so permanently parked jobs cannot
// hide every newer repair or reminder. The consumer names the maintenance
// runner reading the page: runners sharing one store must pass distinct
// consumers, or they advance one shared cursor and each only ever sees
// alternate pages.
func (js *Store) ListOldest(ctx context.Context, consumer string, states []string, limit int) ([]Row, error) {
	if len(states) == 0 {
		return nil, nil
	}
	limit = EffectiveListLimit(limit)
	key := consumer + "\x00" + strings.Join(states, "\x00")
	js.oldestMu.Lock()
	defer js.oldestMu.Unlock()
	if js.oldestCursors == nil {
		js.oldestCursors = make(map[string]oldestListCursor)
	}
	cursor := js.oldestCursors[key]
	out, err := js.listOldestAfter(ctx, states, limit, cursor)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 && cursor.createdAt != "" {
		delete(js.oldestCursors, key)
		out, err = js.listOldestAfter(ctx, states, limit, oldestListCursor{})
		if err != nil {
			return nil, err
		}
	}
	if len(out) != 0 {
		last := out[len(out)-1]
		js.oldestCursors[key] = oldestListCursor{createdAt: last.CreatedAt, id: last.ID}
	}
	return out, nil
}

func (js *Store) listOldestAfter(ctx context.Context, states []string, limit int, after oldestListCursor) ([]Row, error) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(states)), ",")
	args := make([]any, 0, len(states)+4)
	for _, state := range states {
		args = append(args, state)
	}
	q := `SELECT id FROM jobs j WHERE state IN (` + placeholders + `)`
	q += ` AND acquisition_disposition = 'active'`
	if after.createdAt != "" {
		q += ` AND (created_at > ? OR (created_at = ? AND id > ?))`
		args = append(args, after.createdAt, after.createdAt, after.id)
	}
	out, _, err := js.queryJobPage(ctx, q, append(args, limit), limit, ` ORDER BY j.created_at ASC, j.id ASC`)
	return out, err
}

// validBrowserRoutes and validSessionEvidences mirror the CHECK constraints
// migration 0019 added to candidates.browser_route/session_evidence.
var (
	validBrowserRoutes    = map[string]bool{"resolver": true, "direct": true, "oa": true}
	validSessionEvidences = map[string]bool{"fresh_auth": true, "warm": true, "none": true}
)

// validateCandidateEnums fails closed on an out-of-enum browser_route or
// session_evidence before the row reaches SQLite. InsertCandidates uses
// INSERT OR IGNORE so its (job_id, url_key) dedupe can skip a row without
// erroring — but SQLite treats a CHECK violation exactly the same way under
// OR IGNORE, silently dropping the candidate instead of failing the insert.
// No current writer sets these fields before insert (browser adoption
// inserts with them empty and applies route/evidence afterward via
// ApplyBrowserDeliveryContextToCandidate), so this is currently unreachable
// in practice, but a future writer that does set them must not lose a
// candidate without a trace.
func validateCandidateEnums(c Candidate) error {
	if c.BrowserRoute != "" && !validBrowserRoutes[c.BrowserRoute] {
		return fmt.Errorf("candidate %s: invalid browser_route %q", c.URLKey, c.BrowserRoute)
	}
	if c.SessionEvidence != "" && !validSessionEvidences[c.SessionEvidence] {
		return fmt.Errorf("candidate %s: invalid session_evidence %q", c.URLKey, c.SessionEvidence)
	}
	return nil
}

// InsertCandidates stores ranked candidates (redacted URLs only), deduplicated
// per job by url_key. A candidate that this pass can still fetch takes this
// pass's rank and rank evidence: one pending from an earlier pass, or one
// skipped because its host was suppressed, which a due probe makes pending
// again. Any other keeps its own. Returns the number inserted, which excludes
// refreshed candidates.
func (js *Store) InsertCandidates(ctx context.Context, jobID string, cands []Candidate) (int, error) {
	return js.insertCandidates(ctx, jobID, cands, "", nil)
}

// InsertCandidatesWithEvent commits newly inserted candidates and their
// provenance event together. A deduplicated insertion emits no event.
func (js *Store) InsertCandidatesWithEvent(ctx context.Context, jobID string, cands []Candidate, kind string, detail map[string]any) (int, error) {
	if jobID == "" || kind == "" {
		return 0, errors.New("candidate event requires job ID and kind")
	}
	if detail == nil {
		detail = map[string]any{}
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return 0, fmt.Errorf("marshaling candidate event: %w", err)
	}
	return js.insertCandidates(ctx, jobID, cands, kind, encoded)
}

func (js *Store) insertCandidates(ctx context.Context, jobID string, cands []Candidate, kind string, detail []byte) (int, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	inserted := 0
	seen := make(map[string]struct{}, len(cands))
	for _, c := range cands {
		if err := validateCandidateEnums(c); err != nil {
			return 0, err
		}
		// An http and an https form can share one key. The first is the
		// better ranked, and the later one must not refresh its rank.
		if _, dup := seen[c.URLKey]; dup {
			continue
		}
		seen[c.URLKey] = struct{}{}
		res, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO candidates
			  (job_id, source, url_redacted, url_key, landing_redacted, browser_route, session_evidence, version, access_basis, reuse_license,
			   expected_mime, cost_usd, direct, identity_confidence, rank_evidence, rank, status, review_override, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
			jobID, c.Source, c.URLRedacted, c.URLKey, nullable(c.LandingRedacted), nullable(c.BrowserRoute), nullable(c.SessionEvidence),
			c.Version, c.AccessBasis, c.ReuseLicense, nullable(c.ExpectedMIME), c.CostUSD, boolInt(c.Direct), c.IdentityConfidence,
			nullable(c.RankEvidence), c.Rank, boolInt(c.ReviewOverride), now)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			inserted++
			continue
		}
		// An event insertion carries one derived candidate, not a ranked pass.
		if kind != "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE candidates SET rank = ?, rank_evidence = ?
			WHERE job_id = ? AND url_key = ? AND (status = 'pending'
				OR (status = 'skipped' AND 'suppressed' = (SELECT a.outcome FROM attempts a
					WHERE a.job_id = candidates.job_id AND a.candidate_id = candidates.id AND a.stage = 'fetch'
					ORDER BY a.id DESC LIMIT 1)))`,
			c.Rank, nullable(c.RankEvidence), jobID, c.URLKey); err != nil {
			return 0, err
		}
	}
	if inserted > 0 && kind != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, ?, ?)`,
			jobID, now, kind, string(detail)); err != nil {
			return 0, fmt.Errorf("recording candidate event: %w", err)
		}
	}
	return inserted, tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// NextPendingCandidate returns the best-ranked candidate still pending, or nil.
func (js *Store) NextPendingCandidate(ctx context.Context, jobID string) (*Candidate, error) {
	row := js.S.DB().QueryRowContext(ctx, `
		SELECT id, job_id, source, url_redacted, url_key, COALESCE(landing_redacted,''), COALESCE(browser_route,''), COALESCE(session_evidence,''), version, access_basis,
		       reuse_license, COALESCE(expected_mime,''), cost_usd, direct, identity_confidence,
		       COALESCE(rank_evidence,''), COALESCE(rank,0), status, review_override
		FROM candidates WHERE job_id = ? AND status = 'pending' ORDER BY rank ASC, id ASC LIMIT 1`, jobID)
	var c Candidate
	var direct, override int
	err := row.Scan(&c.ID, &c.JobID, &c.Source, &c.URLRedacted, &c.URLKey, &c.LandingRedacted, &c.BrowserRoute,
		&c.SessionEvidence, &c.Version, &c.AccessBasis, &c.ReuseLicense, &c.ExpectedMIME, &c.CostUSD, &direct, &c.IdentityConfidence,
		&c.RankEvidence, &c.Rank, &c.Status, &override)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Direct, c.ReviewOverride = direct == 1, override == 1
	return &c, nil
}

// MarkCandidate updates one candidate's status, one of the Candidate*
// constants. Selection and reset paths match the column exactly, so an unknown
// value is refused: stored, it would silently drop the candidate from all of
// them.
func (js *Store) MarkCandidate(ctx context.Context, id int64, status string) error {
	switch status {
	case CandidatePending, CandidateFetching, CandidateRetryable, CandidateSkipped, CandidateInvalid, CandidateAccepted:
	default:
		return fmt.Errorf("unknown candidate status %q", status)
	}
	_, err := js.S.DB().ExecContext(ctx, `UPDATE candidates SET status = ? WHERE id = ?`, status, id)
	return err
}

// MarkCandidateVersionUnobserved records that nobody observed which version this
// candidate's bytes are. It exists for browser adoption, whose candidate rows are
// keyed by content hash and inserted with INSERT OR IGNORE: a row created before
// papio stopped synthesizing versions survives re-adoption and would otherwise be
// re-read with its old `published` claim (ADR-0007). Deliberately one-way — there
// is no setter that can put a concrete version back, because no caller is ever
// entitled to invent one.
func (js *Store) MarkCandidateVersionUnobserved(ctx context.Context, id int64) error {
	_, err := js.S.DB().ExecContext(ctx,
		`UPDATE candidates SET version = 'unknown' WHERE id = ? AND version <> 'unknown'`, id)
	return err
}

// GetCandidate loads one candidate by its durable ID.
func (js *Store) GetCandidate(ctx context.Context, id int64) (*Candidate, error) {
	row := js.S.DB().QueryRowContext(ctx, `
		SELECT id, job_id, source, url_redacted, url_key, COALESCE(landing_redacted,''), COALESCE(browser_route,''), COALESCE(session_evidence,''), version, access_basis,
		       reuse_license, COALESCE(expected_mime,''), cost_usd, direct, identity_confidence,
		       COALESCE(rank_evidence,''), COALESCE(rank,0), status, review_override
		FROM candidates WHERE id = ?`, id)
	var c Candidate
	var direct, override int
	if err := row.Scan(&c.ID, &c.JobID, &c.Source, &c.URLRedacted, &c.URLKey, &c.LandingRedacted, &c.BrowserRoute,
		&c.SessionEvidence, &c.Version, &c.AccessBasis, &c.ReuseLicense, &c.ExpectedMIME, &c.CostUSD, &direct, &c.IdentityConfidence,
		&c.RankEvidence, &c.Rank, &c.Status, &override); err != nil {
		return nil, err
	}
	c.Direct, c.ReviewOverride = direct == 1, override == 1
	return &c, nil
}

// BrowserAccessBasis derives the conservative access claim from observed
// browser-delivery provenance. Missing or incomplete context is deliberately
// manual: an adopted file must never become institutional on an inference.
func BrowserAccessBasis(route, sessionEvidence string) (string, error) {
	switch route {
	case "oa":
		if sessionEvidence != "none" {
			return "", fmt.Errorf("oa browser delivery requires session_evidence none")
		}
		return "open_access", nil
	case "resolver", "direct":
		switch sessionEvidence {
		case "fresh_auth", "warm":
			return "institutional", nil
		case "none":
			return "manual", nil
		default:
			return "", fmt.Errorf("invalid browser session_evidence %q", sessionEvidence)
		}
	default:
		return "", fmt.Errorf("invalid browser route %q", route)
	}
}

// BrowserSessionFreshlyEvidenced reports whether recorded delivery context
// carries recent positive evidence that the operator's institutional session
// was authenticated, as opposed to merely reaching an institutional route.
//
// It answers a narrower question than BrowserAccessBasis and defers to it for
// the route/evidence lattice rather than restating it, so the two cannot drift.
// "warm" still derives an institutional basis — a session evidenced at some
// point is a real one — but the extension's currentSessionEvidence tiers these
// two purely on the AGE of that origin's evidence, so "warm" means the evidence
// aged past its TTL with nothing confirming the session since, and "fresh_auth"
// means something confirmed it recently. This predicate is therefore about
// recency of confirmation, NOT about observing a login: a keepalive probe
// committing "in" mints fresh_auth without any login, and the extension reports
// that same observation to the daemon as "warm_verified". Do not rename this to
// imply a witnessed login; an earlier name did and it was wrong.
//
// Callers that publish a rights claim about the session want this predicate;
// callers recording how the bytes were obtained want the basis.
//
// Empty evidence is false by construction, which is what keeps every adoption
// with no recorded context out — whether it predates migration 0019 or arrived
// through a path that carried no context at all (a directory-scan adoption
// always does, and a delivery context can be pruned by its TTL before the
// completion frame lands).
func BrowserSessionFreshlyEvidenced(route, sessionEvidence string) bool {
	if sessionEvidence != "fresh_auth" {
		return false
	}
	basis, err := BrowserAccessBasis(route, sessionEvidence)
	return err == nil && basis == "institutional"
}

// ApplyBrowserDeliveryContextToCandidate records route/session evidence on the
// candidate created by one browser adoption. The durable candidate ID is the
// binding: a prior browser candidate for the same job can never receive a
// later download's provenance.
func (js *Store) ApplyBrowserDeliveryContextToCandidate(ctx context.Context, jobID string, candidateID int64, route, sessionEvidence, landingRedacted string) (bool, error) {
	accessBasis, err := BrowserAccessBasis(route, sessionEvidence)
	if err != nil {
		return false, err
	}
	var landing any
	if landingRedacted != "" {
		landing = landingRedacted
	}
	res, err := js.S.DB().ExecContext(ctx, `
		UPDATE candidates
		SET browser_route = ?, session_evidence = ?, access_basis = ?,
		    landing_redacted = CASE WHEN ? IS NULL THEN landing_redacted ELSE ? END
		WHERE id = ? AND job_id = ? AND source = 'browser'`,
		route, sessionEvidence, accessBasis, landing, landing, candidateID, jobID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ResetCandidates makes interrupted and retryable candidates runnable for a
// fresh resolution pass. Invalid/skipped candidates stay exhausted.
func (js *Store) ResetCandidates(ctx context.Context, jobID string) error {
	_, err := js.S.DB().ExecContext(ctx,
		`UPDATE candidates SET status = 'pending' WHERE job_id = ? AND status IN ('fetching','retryable')`, jobID)
	return err
}

// HasOpenAccessCandidateToTry reports whether a job holds an open-access
// candidate that a fresh resolution pass would fetch: one still pending, or
// one ResetCandidates hands back (interrupted or retryable).
func (js *Store) HasOpenAccessCandidateToTry(ctx context.Context, jobID string) (bool, error) {
	var found int
	err := js.S.DB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM candidates
		WHERE job_id = ? AND access_basis = 'open_access' AND status IN ('pending','fetching','retryable'))`, jobID).Scan(&found)
	return found != 0, err
}

// Attempt records one resolve/fetch/validate execution.
func (js *Store) StartAttempt(ctx context.Context, jobID string, candidateID int64, stage, source string) (int64, error) {
	var cand any
	if candidateID > 0 {
		cand = candidateID
	}
	res, err := js.S.DB().ExecContext(ctx,
		`INSERT INTO attempts (job_id, candidate_id, stage, source, started_at) VALUES (?, ?, ?, ?, ?)`,
		jobID, cand, stage, nullable(source), store.Now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishAttempt closes an attempt with its outcome. detail must be redacted.
func (js *Store) FinishAttempt(ctx context.Context, attemptID int64, outcome string, httpStatus int, detail string) error {
	var status any
	if httpStatus > 0 {
		status = httpStatus
	}
	_, err := js.S.DB().ExecContext(ctx,
		`UPDATE attempts SET ended_at = ?, outcome = ?, http_status = ?, detail = ? WHERE id = ?`,
		store.Now(), outcome, status, nullable(detail), attemptID)
	return err
}

// UpsertArtifact records a validated artifact (content-addressed; idempotent).
type Artifact struct {
	SHA256           string `json:"sha256"`
	SizeBytes        int64  `json:"size_bytes"`
	MIME             string `json:"mime"`
	PageCount        int    `json:"page_count"`
	TextChars        int64  `json:"text_chars"`
	OCRUsed          bool   `json:"ocr_used"`
	Encrypted        bool   `json:"encrypted"`
	HasActiveContent bool   `json:"has_active_content"`
	IdentityResult   string `json:"identity_result,omitempty"`
	Path             string `json:"path"`
	CreatedAt        string `json:"created_at"`
}

// UpsertArtifact inserts the artifact row if new.
func (js *Store) UpsertArtifact(ctx context.Context, a Artifact) error {
	_, err := js.S.DB().ExecContext(ctx, `
		INSERT INTO artifacts (sha256, size_bytes, mime, page_count, text_chars, ocr_used, encrypted, has_active_content, identity_result, path, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(sha256) DO UPDATE SET identity_result = excluded.identity_result`,
		a.SHA256, a.SizeBytes, a.MIME, a.PageCount, a.TextChars, boolInt(a.OCRUsed), boolInt(a.Encrypted),
		boolInt(a.HasActiveContent), nullable(a.IdentityResult), a.Path, store.Now())
	return err
}

// Component roles. A role is acquisition-local: identical bytes can be one job's
// main file and another job's supplement, so the role cannot live on the shared
// artifacts row (ADR-0007).
const (
	ComponentMain         = "main"
	ComponentHTMLFullText = "html_fulltext"
	ComponentSupplement   = "supplement"
	ComponentAppendix     = "appendix"
)

// Component is one artifact a job obtained, in the role it was obtained as, with
// the identity finding THAT acquisition recorded. Identity lives here rather than
// on the artifact because it is computed against a per-job target: on the shared
// artifacts row it is last-writer-wins across every job holding the same digest.
type Component struct {
	Role           string `json:"role"`
	SHA256         string `json:"sha256"`
	CandidateID    int64  `json:"candidate_id,omitempty"`
	IdentityResult string `json:"identity_result,omitempty"`
	CreatedAt      string `json:"created_at"`
}

// AddComponent records a non-main component. The main component is written by
// the state transition that attaches the artifact, so callers never race it.
func (js *Store) AddComponent(ctx context.Context, jobID, sha, role string, candidateID int64, identityResult string) error {
	switch role {
	case ComponentHTMLFullText, ComponentSupplement, ComponentAppendix:
	case ComponentMain:
		return fmt.Errorf("%w: the main component is recorded by the artifact transition", ErrConflict)
	default:
		return fmt.Errorf("%w: unknown component role %q", ErrConflict, role)
	}
	var candidate any
	if candidateID != 0 {
		candidate = candidateID
	}
	_, err := js.S.DB().ExecContext(ctx, `
		INSERT INTO job_artifacts (job_id, artifact_sha256, role, candidate_id, identity_result, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id, role, artifact_sha256) DO UPDATE SET
		        candidate_id = excluded.candidate_id,
		        identity_result = excluded.identity_result`,
		jobID, sha, role, candidate, nullable(identityResult), store.Now())
	return err
}

// Components lists everything one job obtained, main first. An empty result means
// the job holds no artifact; it never means "unknown".
func (js *Store) Components(ctx context.Context, jobID string) ([]Component, error) {
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT role, artifact_sha256, COALESCE(candidate_id, 0), COALESCE(identity_result, ''), created_at
		  FROM job_artifacts WHERE job_id = ?
		 ORDER BY CASE role WHEN 'main' THEN 0 ELSE 1 END, role, artifact_sha256`, jobID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Component
	for rows.Next() {
		var c Component
		if err := rows.Scan(&c.Role, &c.SHA256, &c.CandidateID, &c.IdentityResult, &c.CreatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, rows.Err()
}

// AcquisitionIdentity returns the identity finding this job's own acquisition of
// its main component recorded, which is the only per-acquisition identity on
// record. Falls back to the shared artifact row only when no edge exists, which
// can only happen for a job whose artifact predates the acquisition edge and was
// somehow missed by its backfill.
func (js *Store) AcquisitionIdentity(ctx context.Context, jobID, sha string) (string, error) {
	var identity sql.NullString
	err := js.S.DB().QueryRowContext(ctx,
		`SELECT identity_result FROM job_artifacts WHERE job_id = ? AND artifact_sha256 = ? AND role = 'main'`,
		jobID, sha).Scan(&identity)
	if err == nil {
		return identity.String, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	artifact, err := js.GetArtifact(ctx, sha)
	if err != nil || artifact == nil {
		return "", err
	}
	return artifact.IdentityResult, nil
}

// GetArtifact loads one artifact row by hash.
func (js *Store) GetArtifact(ctx context.Context, sha string) (*Artifact, error) {
	var a Artifact
	var ocr, enc, active int
	var identity sql.NullString
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT sha256, size_bytes, mime, COALESCE(page_count,0), COALESCE(text_chars,0), ocr_used, encrypted,
		       has_active_content, identity_result, path, created_at
		FROM artifacts WHERE sha256 = ?`, sha).Scan(
		&a.SHA256, &a.SizeBytes, &a.MIME, &a.PageCount, &a.TextChars, &ocr, &enc, &active, &identity, &a.Path, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.OCRUsed, a.Encrypted, a.HasActiveContent = ocr == 1, enc == 1, active == 1
	a.IdentityResult = identity.String
	return &a, nil
}

// ArtifactHolderStates lists the distinct states of every job that holds the
// artifact with this hash, as its main artifact or as any component. The
// result is sorted and empty when no job holds it.
func (js *Store) ArtifactHolderStates(ctx context.Context, sha string) ([]string, error) {
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT DISTINCT state FROM (
			SELECT j.state AS state FROM jobs j WHERE j.artifact_sha256 = ?
			UNION
			SELECT j.state AS state FROM job_artifacts ja JOIN jobs j ON j.id = ja.job_id WHERE ja.artifact_sha256 = ?
		) ORDER BY state`, sha, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []string
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	return states, rows.Err()
}

// IsQuarantinedSHA reports whether a human action holds a file with this hash
// in quarantine. A quarantined file is untrusted bytes awaiting review, not an
// artifact.
func (js *Store) IsQuarantinedSHA(ctx context.Context, sha string) (bool, error) {
	var one int
	err := js.S.DB().QueryRowContext(ctx,
		`SELECT 1 FROM human_actions WHERE quarantine_sha256 = ? LIMIT 1`, sha).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// CandidateForArtifact returns the accepted candidate provenance for one job's
// artifact. The job's own selection wins, but only when it is genuinely
// accepted; otherwise a content-hash scan recovers the acquisition that did
// produce these bytes.
//
// Preferring the job's own row is load-bearing, not an optimization. artifacts
// are content-addressed and shared, so two acquisitions can hold identical bytes
// under different reuse licences and access bases; resolving provenance by hash
// alone reports some other job's terms, which is first-writer-wins rights
// attribution on a digest (ADR-0007).
//
// The accepted check is equally load-bearing. selected_candidate_id is written
// when a fetch starts, before validation, and the transition SQL COALESCEs it
// forward — so a job can carry a REJECTED selection through crash recovery or a
// scheduler retry and then complete from the local cache, whose transition only
// records the artifact. Trusting the raw pointer would publish the licence of a
// file papio actually threw away.
func (js *Store) CandidateForArtifact(ctx context.Context, jobID, sha string) (*Candidate, error) {
	var own sql.NullInt64
	err := js.S.DB().QueryRowContext(ctx,
		`SELECT selected_candidate_id FROM jobs WHERE id = ?`, jobID).Scan(&own)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if own.Valid {
		candidate, err := js.GetCandidate(ctx, own.Int64)
		if err != nil {
			return nil, err
		}
		if candidate != nil && candidate.JobID == jobID && candidate.Status == CandidateAccepted {
			return candidate, nil
		}
	}
	var id sql.NullInt64
	err = js.S.DB().QueryRowContext(ctx, `
		SELECT j.selected_candidate_id FROM jobs j
		JOIN candidates c ON c.id = j.selected_candidate_id
		WHERE j.artifact_sha256 = ? AND j.state IN ('ready','imported') AND c.status = ?
		ORDER BY j.updated_at ASC LIMIT 1`, sha, CandidateAccepted).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return js.GetCandidate(ctx, id.Int64)
}

// FindArtifactByDOI returns a prior validated artifact for the same DOI, if any
// job with that DOI reached ready (resolver order step 1: local cache), together
// with the accepted candidate of the acquisition that produced it. The caller
// must record that candidate on the cache transition: the bytes are that
// acquisition's, so its licence and access basis are the honest provenance, and
// without it the completing job has no candidate of its own and provenance has
// to be guessed from the digest later (ADR-0007).
func (js *Store) FindArtifactByDOI(ctx context.Context, doi string) (*Artifact, *Candidate, error) {
	var sha string
	var candidateID sql.NullInt64
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT j.artifact_sha256, j.selected_candidate_id FROM jobs j
		JOIN identifiers i ON i.work_request_id = j.work_request_id
		WHERE i.kind = 'doi' AND i.value = ? AND j.state IN ('ready','imported') AND j.artifact_sha256 IS NOT NULL
		ORDER BY j.updated_at DESC LIMIT 1`, doi).Scan(&sha, &candidateID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	artifact, err := js.GetArtifact(ctx, sha)
	if err != nil || artifact == nil {
		return nil, nil, err
	}
	if !candidateID.Valid {
		return artifact, nil, nil
	}
	candidate, err := js.GetCandidate(ctx, candidateID.Int64)
	if err != nil {
		return nil, nil, err
	}
	if candidate != nil && candidate.Status != CandidateAccepted {
		// The source job carried a stale selection forward; its digest is still
		// valid but its pointer is not provenance.
		candidate = nil
	}
	return artifact, candidate, nil
}

// HumanActionBinding ties an identity-review action to the exact candidate and
// quarantined file the reviewer sees.
type HumanActionBinding struct {
	CandidateID      int64
	QuarantinePath   string
	QuarantineSHA256 string
	ReviewEvidence   *review.Evidence
}

// AcceptedReviewBinding returns the pending candidate and quarantined file
// preserved by the latest accepted review, if it remains reusable.
//
// Both review kinds that carry a binding qualify. Restricting this to
// verify_identity made an accepted unsafe-PDF review re-resolve instead:
// measured live 2026-08-27, a paper whose resolver URL had gone stale reached
// `missing_live_candidate_after_recovery` and parked for a fresh browser
// handoff, while the file the operator had just approved sat in quarantine
// unread.
func (js *Store) AcceptedReviewBinding(ctx context.Context, jobID string) (*HumanActionBinding, error) {
	var binding HumanActionBinding
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT ha.candidate_id, ha.quarantine_path, ha.quarantine_sha256
		FROM human_actions ha
		JOIN candidates c ON c.id = ha.candidate_id AND c.job_id = ha.job_id
		WHERE ha.job_id = ?
		  AND ha.kind IN ('verify_identity', 'unsafe_pdf')
		  AND ha.status = 'resolved'
		  AND c.review_override = 1
		  AND c.status = 'pending'
		ORDER BY ha.resolved_at DESC, ha.id DESC
		LIMIT 1`, jobID).Scan(&binding.CandidateID, &binding.QuarantinePath, &binding.QuarantineSHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading accepted review binding: %w", err)
	}
	return &binding, nil
}

// AcceptedIdentityReviewSHA256 returns the digest of the bytes an operator
// accepted in the latest identity review of candidateID, or "" when there is
// none. Only verify_identity counts: an unsafe_pdf accept answered a question
// about active content, never about which work the file is. A resolved review
// on a candidate that carries review_override was an accept, because a reject
// cancels the job and never sets the override.
func (js *Store) AcceptedIdentityReviewSHA256(ctx context.Context, candidateID int64) (string, error) {
	var sha string
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT ha.quarantine_sha256
		FROM human_actions ha
		JOIN candidates c ON c.id = ha.candidate_id AND c.job_id = ha.job_id
		WHERE ha.candidate_id = ?
		  AND ha.kind = 'verify_identity'
		  AND ha.status = 'resolved'
		  AND c.review_override = 1
		  AND COALESCE(ha.quarantine_sha256, '') <> ''
		ORDER BY ha.resolved_at DESC, ha.id DESC
		LIMIT 1`, candidateID).Scan(&sha)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("loading accepted identity review digest: %w", err)
	}
	return sha, nil
}

// SanitizedFrom reports whether papio recorded rewriting the candidate's
// source file into the adopted file.
func (js *Store) SanitizedFrom(ctx context.Context, jobID string, candidateID int64, sourceSHA256, adoptedSHA256 string) (bool, error) {
	var found bool
	err := js.S.DB().QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM events WHERE job_id = ? AND kind = 'job.pdf_sanitized'
		AND json_extract(detail_json, '$.candidate_id') = ?
		AND json_extract(detail_json, '$.source_sha256') = ?
		AND lower(json_extract(detail_json, '$.adopted_sha256')) = lower(?)
	)`, jobID, candidateID, sourceSHA256, adoptedSHA256).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("checking sanitized rewrite of candidate %d: %w", candidateID, err)
	}
	return found, nil
}

// CandidateReviewNamesBytes reports whether any resolved review of candidateID,
// of either kind, recorded the digest of the bytes it was about. When one did,
// the candidate's review_override can be checked against those bytes instead of
// being trusted for whatever the candidate serves next.
func (js *Store) CandidateReviewNamesBytes(ctx context.Context, candidateID int64) (bool, error) {
	var named bool
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM human_actions
			WHERE candidate_id = ?
			  AND kind IN ('verify_identity', 'unsafe_pdf')
			  AND status = 'resolved'
			  AND COALESCE(quarantine_sha256, '') <> '')`, candidateID).Scan(&named)
	if err != nil {
		return false, fmt.Errorf("loading reviewed bytes of candidate %d: %w", candidateID, err)
	}
	return named, nil
}

type openHumanActionOptions struct {
	binding                    *HumanActionBinding
	reviewEvidence             string
	requiresAuth               bool
	blockedBy                  string
	inheritResolvedHandoffAuth bool
	diagnosis                  string
}

// OpenHumanActionOption configures one human action.
type OpenHumanActionOption func(*openHumanActionOptions) error

// WithHumanActionBinding persists the immutable identity-review inputs used by
// preview and compare-and-swap review resolution.
func WithHumanActionBinding(binding HumanActionBinding) OpenHumanActionOption {
	return func(options *openHumanActionOptions) error {
		if binding.CandidateID <= 0 {
			return errors.New("human action binding requires a candidate ID")
		}
		if strings.TrimSpace(binding.QuarantinePath) == "" {
			return errors.New("human action binding requires a quarantine path")
		}
		if !validSHA256(binding.QuarantineSHA256) {
			return errors.New("human action binding requires a SHA-256")
		}
		binding.QuarantinePath = strings.TrimSpace(binding.QuarantinePath)
		binding.QuarantineSHA256 = strings.ToLower(strings.TrimSpace(binding.QuarantineSHA256))
		if binding.ReviewEvidence != nil {
			data, err := json.Marshal(binding.ReviewEvidence)
			if err != nil {
				return err
			}
			options.reviewEvidence = string(data)
		} else {
			options.reviewEvidence = ""
		}
		options.binding = &binding
		return nil
	}
}

// WithHumanActionDiagnosis persists why this action exists, as a closed
// job.DiagnosisReason. It is the durable discriminator the triage projection
// reads: without it every manual download collapses into one task family and
// "the file you gave me was rejected" renders as "download the PDF".
//
// The reason is structured on purpose. It is never derived from the action's
// prose detail, and an unknown value fails closed here rather than reaching
// the wire as a guess.
func WithHumanActionDiagnosis(reason string) OpenHumanActionOption {
	return func(options *openHumanActionOptions) error {
		if !ValidDiagnosisReason(reason) {
			return fmt.Errorf("invalid human action diagnosis %q", reason)
		}
		options.diagnosis = reason
		return nil
	}
}

// AccessClassification records why a human action exists and whether finishing
// it needs an authenticated institutional session.
//
// It is a required argument to OpenHumanAction rather than an option, and that
// is the point of the type. As an option it was supplied at four of twelve call
// sites; the rest silently took Go's zero value, which reads as "no sign-in
// needed" — the one answer the access-mode safety check most needs to be right,
// and it was wrong at two sites including the action the extension had
// explicitly reported as auth-walled. Omission is now a compile error.
type AccessClassification struct {
	requiresAuth bool
	blockedBy    string
	inherit      bool
}

// Access states the classification outright. blockedBy is one of "anti_bot",
// "paywall", "landing_page", or "".
func Access(requiresAuth bool, blockedBy string) AccessClassification {
	return AccessClassification{requiresAuth: requiresAuth, blockedBy: blockedBy}
}

// AccessInheritedFromResolvedHandoff keeps replacement guidance honest after a
// browser handoff has already closed. A landing page can block papio
// differently than the paywall did, but it cannot establish that the user's
// institutional sign-in is no longer needed, so the prior handoff's answer is
// carried forward and a missing one fails closed.
func AccessInheritedFromResolvedHandoff(blockedBy string) AccessClassification {
	return AccessClassification{blockedBy: blockedBy, inherit: true}
}

func (a AccessClassification) apply(options *openHumanActionOptions) error {
	switch a.blockedBy {
	case "", "anti_bot", "paywall", "landing_page":
	default:
		return fmt.Errorf("invalid human action blocked_by %q", a.blockedBy)
	}
	options.requiresAuth = a.requiresAuth
	options.blockedBy = a.blockedBy
	options.inheritResolvedHandoffAuth = a.inherit
	return nil
}

func validSHA256(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// OpenHumanAction records a required human step for a job. Re-parking the
// same job and action kind refreshes the existing action rather than creating
// another open prompt.
func (js *Store) OpenHumanAction(ctx context.Context, jobID, kind, detail string, access AccessClassification, opts ...OpenHumanActionOption) (int64, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	actionID, err := js.OpenHumanActionTx(ctx, tx, jobID, kind, detail, store.Now(), access, opts...)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return actionID, nil
}

// OpenHumanActionTx is OpenHumanAction's transaction-taking form. It exists so
// a caller can open the prompt and move the job in the same commit: an action
// opened by its own write is durable before the transition that justifies it,
// and a failed transition then strands an open prompt on a job nobody is
// waiting on. now is supplied by the caller so the action row and that
// caller's other writes carry one timestamp.
func (js *Store) OpenHumanActionTx(ctx context.Context, tx *sql.Tx, jobID, kind, detail, now string, access AccessClassification, opts ...OpenHumanActionOption) (int64, error) {
	var options openHumanActionOptions
	if err := access.apply(&options); err != nil {
		return 0, err
	}
	for _, option := range opts {
		if option == nil {
			continue
		}
		if err := option(&options); err != nil {
			return 0, err
		}
	}
	if options.binding != nil && kind != "verify_identity" && kind != "unsafe_pdf" {
		return 0, errors.New("human action binding is only valid for verify_identity or unsafe_pdf")
	}

	var actionID int64
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM human_actions
		 WHERE job_id = ? AND kind = ? AND status = 'open'
		 ORDER BY id ASC LIMIT 1`, jobID, kind).Scan(&actionID)
	switch {
	case err == nil:
		// diagnosis rides with detail on every refresh. The two describe the
		// same reason at different resolutions, so letting a re-park rewrite
		// one and keep the other would leave the row's structured family and
		// its prose disagreeing.
		if options.binding == nil {
			_, err = tx.ExecContext(ctx,
				`UPDATE human_actions SET detail = ?, requires_auth = ?, blocked_by = ?, diagnosis = ?, revision = revision + 1 WHERE id = ?`,
				nullable(detail), options.requiresAuth, options.blockedBy, nullable(options.diagnosis), actionID)
		} else {
			_, err = tx.ExecContext(ctx, `
				UPDATE human_actions
				SET detail = ?, requires_auth = ?, blocked_by = ?, diagnosis = ?, candidate_id = ?, quarantine_path = ?, quarantine_sha256 = ?, review_evidence = ?,
					revision = revision + 1
				WHERE id = ?`,
				nullable(detail), options.requiresAuth, options.blockedBy, nullable(options.diagnosis), options.binding.CandidateID, options.binding.QuarantinePath,
				options.binding.QuarantineSHA256, nullable(options.reviewEvidence), actionID)
		}
		if err != nil {
			return 0, err
		}
	case errors.Is(err, sql.ErrNoRows):
		binding := options.binding
		candidateID, path, sha := any(nil), "", ""
		if binding != nil {
			candidateID, path, sha = binding.CandidateID, binding.QuarantinePath, binding.QuarantineSHA256
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO human_actions
				(job_id, kind, status, detail, requires_auth, blocked_by, diagnosis, candidate_id, quarantine_path, quarantine_sha256, review_evidence, revision, created_at)
			VALUES (?, ?, 'open', ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			jobID, kind, nullable(detail), options.requiresAuth, options.blockedBy, nullable(options.diagnosis), candidateID, path, sha, nullable(options.reviewEvidence), now)
		if err != nil {
			return 0, err
		}
		actionID, err = res.LastInsertId()
		if err != nil {
			return 0, err
		}
	default:
		return 0, err
	}
	return actionID, nil
}

// ResolveHumanAction closes one open action with a compare-and-swap update.
func (js *Store) ResolveHumanAction(ctx context.Context, actionID int64, status string) error {
	if status != "resolved" && status != "cancelled" {
		return fmt.Errorf("invalid human action status %q", status)
	}
	res, err := js.S.DB().ExecContext(ctx,
		`UPDATE human_actions SET status = ?, resolved_at = ? WHERE id = ? AND status = 'open'`,
		status, store.Now(), actionID)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed != 1 {
		var exists int
		if err := js.S.DB().QueryRowContext(ctx, `SELECT 1 FROM human_actions WHERE id = ?`, actionID).Scan(&exists); err != nil {
			return err
		}
		return fmt.Errorf("%w: human action %d is not open", ErrConflict, actionID)
	}
	return nil
}

// ResolveReview applies a human accept or reject verdict to a parked identity
// review. It atomically closes the action and moves the job to its next durable
// boundary, leaving no interval in which a closed action still parks a job.
// ReviewOutcome reports the result of a compare-and-swap identity review.
type ReviewOutcome string

const (
	ReviewApplied        ReviewOutcome = "applied"
	ReviewAlreadyApplied ReviewOutcome = "already_applied"
	ReviewConflict       ReviewOutcome = "conflict"
)

// ResolveReviewInput supplies the immutable snapshot fields required for a
// modern review transition.
type ResolveReviewInput struct {
	ActionID         int64
	Verdict          string
	ExpectedRevision int64
	ExpectedSHA256   string
}

// ReviewResolution is the durable result of resolving an identity review.
type ReviewResolution struct {
	Outcome ReviewOutcome
	JobID   string
	State   string
	// Cause refines a ReviewConflict for in-process callers that can say more
	// than "changed". It never crosses the wire: the outcome string is fixed.
	Cause ReviewConflictCause
}

// ReviewConflictCause says why a review resolution reported ReviewConflict
// when the cause is a caller mistake rather than a real change.
type ReviewConflictCause string

const (
	// ReviewCauseChanged is the zero value: the revision or state really moved.
	ReviewCauseChanged ReviewConflictCause = ""
	// ReviewCauseNoAction means the action id names no row.
	ReviewCauseNoAction ReviewConflictCause = "no_action"
	// ReviewCauseDigestMismatch means the open action is unchanged but the
	// supplied digest is not its quarantined file's digest.
	ReviewCauseDigestMismatch ReviewConflictCause = "digest_mismatch"
)

// ResolveReview preserves the legacy action-resolution API for CLI callers
// that predate review bindings. New callers must use ResolveReviewCAS.
func (js *Store) ResolveReview(ctx context.Context, actionID int64, verdict string) (string, string, error) {
	resolution, err := js.resolveReview(ctx, ResolveReviewInput{
		ActionID: actionID, Verdict: verdict,
	}, true)
	if err != nil {
		return "", "", err
	}
	if resolution.Outcome != ReviewApplied {
		return "", "", fmt.Errorf("%w: human action %d is not open", ErrConflict, actionID)
	}
	return resolution.JobID, resolution.State, nil
}

// ResolveReviewCAS atomically applies a review only when its rendered binding
// still identifies the same open action and quarantined file.
func (js *Store) ResolveReviewCAS(ctx context.Context, input ResolveReviewInput) (ReviewResolution, error) {
	if input.ExpectedRevision <= 0 {
		return ReviewResolution{}, fmt.Errorf("%w: expected review revision is required", ErrInvalidReviewInput)
	}
	if input.Verdict == "accept" {
		if !validSHA256(input.ExpectedSHA256) {
			return ReviewResolution{}, fmt.Errorf("%w: expected SHA-256 is required for accept", ErrInvalidReviewInput)
		}
		input.ExpectedSHA256 = strings.ToLower(strings.TrimSpace(input.ExpectedSHA256))
	}
	return js.resolveReview(ctx, input, false)
}

func (js *Store) resolveReview(ctx context.Context, input ResolveReviewInput, legacy bool) (ReviewResolution, error) {
	if input.ActionID <= 0 || (input.Verdict != "accept" && input.Verdict != "reject") {
		return ReviewResolution{}, fmt.Errorf("%w: invalid review action or verdict", ErrInvalidReviewInput)
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	defer func() { _ = tx.Rollback() }()

	var action HumanAction
	err = tx.QueryRowContext(ctx, `
		SELECT id, job_id, kind, status, COALESCE(detail,''), created_at,
			COALESCE(candidate_id, 0), quarantine_path, quarantine_sha256, revision
		FROM human_actions WHERE id = ?`, input.ActionID).Scan(
		&action.ID, &action.JobID, &action.Kind, &action.Status, &action.Detail, &action.CreatedAt,
		&action.CandidateID, &action.QuarantinePath, &action.QuarantineSHA256, &action.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		if legacy {
			return ReviewResolution{}, err
		}
		return ReviewResolution{Outcome: ReviewConflict, Cause: ReviewCauseNoAction}, nil
	}
	if err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	if action.Kind != "verify_identity" && action.Kind != "unsafe_pdf" {
		return ReviewResolution{}, &ErrHumanActionKind{ActionID: input.ActionID, Kind: action.Kind}
	}
	if action.Status != "open" {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM jobs WHERE id = ?`, action.JobID).Scan(&state); err != nil {
			return ReviewResolution{}, normalizeReviewBusy(err)
		}
		var applied int
		err := tx.QueryRowContext(ctx, `
			SELECT 1 FROM events
			WHERE job_id = ? AND kind = 'human_action.resolve'
				AND detail_json LIKE ? AND detail_json LIKE ?
			ORDER BY seq DESC LIMIT 1`,
			action.JobID,
			fmt.Sprintf("%%\"action_id\":%d%%", action.ID),
			fmt.Sprintf("%%\"verdict\":\"%s\"%%", input.Verdict),
		).Scan(&applied)
		switch {
		case err == nil:
			return ReviewResolution{Outcome: ReviewAlreadyApplied, JobID: action.JobID, State: state}, nil
		case errors.Is(err, sql.ErrNoRows):
			return ReviewResolution{Outcome: ReviewConflict, JobID: action.JobID, State: state}, nil
		default:
			return ReviewResolution{}, normalizeReviewBusy(err)
		}
	}
	if !legacy && action.Revision != input.ExpectedRevision {
		return ReviewResolution{Outcome: ReviewConflict, JobID: action.JobID}, nil
	}

	var from string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM jobs WHERE id = ?`, action.JobID).Scan(&from); err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	if from != StateNeedsReview {
		return ReviewResolution{Outcome: ReviewConflict, JobID: action.JobID, State: from}, nil
	}
	if !legacy && input.Verdict == "accept" && action.QuarantineSHA256 != input.ExpectedSHA256 {
		return ReviewResolution{Outcome: ReviewConflict, JobID: action.JobID, Cause: ReviewCauseDigestMismatch}, nil
	}

	now := store.Now()

	// Whoever holds the durable lease now is the only hold this resolution
	// may release (see transition).
	var txOwner sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT lease_owner FROM jobs WHERE id = ?`, action.JobID).Scan(&txOwner); err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	query := `UPDATE human_actions SET status = 'resolved', resolved_at = ? WHERE id = ? AND status = 'open'`
	args := []any{now, action.ID}
	if !legacy {
		query += ` AND revision = ?`
		args = append(args, input.ExpectedRevision)
		if input.Verdict == "accept" {
			query += ` AND quarantine_sha256 = ?`
			args = append(args, input.ExpectedSHA256)
		}
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	if changed, err := res.RowsAffected(); err != nil {
		return ReviewResolution{}, err
	} else if changed != 1 {
		return ReviewResolution{Outcome: ReviewConflict, JobID: action.JobID}, nil
	}

	to, reason := StateCancelled, "review_rejected"
	terminalReason := TerminalReasonReviewRejected
	// Rejecting a file supplied to an unavailable job rejects the file, not
	// the paper: the job goes back to unavailable and can take another.
	var reopening *unavailableReopening
	if input.Verdict == "reject" {
		if reopening, err = openReopeningTx(ctx, tx, action.JobID); err != nil {
			return ReviewResolution{}, normalizeReviewBusy(err)
		}
	}
	if reopening != nil {
		to, reason = StateUnavailable, "supplied_pdf_rejected"
		terminalReason = TerminalReason(reopening.TerminalReason)
	} else if action.Kind == "unsafe_pdf" && input.Verdict == "reject" {
		to, reason = StateAwaitingHuman, "unsafe_pdf_rejected_manual_download"
		terminalReason = TerminalReason("")
	} else if input.Verdict == "accept" {
		candidateID := action.CandidateID
		if candidateID == 0 {
			var candidate sql.NullInt64
			err := tx.QueryRowContext(ctx, `
				SELECT candidate_id FROM attempts
				WHERE job_id = ? AND stage = 'validate' AND outcome = 'needs_review'
				ORDER BY id DESC LIMIT 1`, action.JobID).Scan(&candidate)
			if errors.Is(err, sql.ErrNoRows) {
				err = nil
			}
			if err != nil {
				return ReviewResolution{}, normalizeReviewBusy(err)
			}
			if candidate.Valid {
				candidateID = candidate.Int64
			}
		}
		if candidateID > 0 {
			res, err := tx.ExecContext(ctx,
				`UPDATE candidates SET review_override = 1, status = 'pending' WHERE id = ? AND job_id = ?`,
				candidateID, action.JobID)
			if err != nil {
				return ReviewResolution{}, normalizeReviewBusy(err)
			}
			if changed, err := res.RowsAffected(); err != nil {
				return ReviewResolution{}, err
			} else if changed != 1 {
				return ReviewResolution{Outcome: ReviewConflict, JobID: action.JobID}, nil
			}
			to = StateFetching
		} else {
			to = StateResolving
		}
		reason = "review_accepted"
		terminalReason = ""
	}
	detail, err := json.Marshal(map[string]any{"from": from, "to": to, "reason": reason})
	if err != nil {
		return ReviewResolution{}, err
	}
	res, err = tx.ExecContext(ctx, `
		UPDATE jobs SET state = ?, updated_at = ?, lease_owner = NULL, lease_expires_at = NULL,
		        retry_at = NULL, terminal_reason = ?, selected_candidate_id = NULL, artifact_sha256 = NULL
		WHERE id = ? AND state = ?`,
		to, now, nullable(string(terminalReason)), action.JobID, from)
	if err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	if changed, err := res.RowsAffected(); err != nil {
		return ReviewResolution{}, err
	} else if changed != 1 {
		return ReviewResolution{Outcome: ReviewConflict, JobID: action.JobID}, nil
	}
	if action.Kind == "unsafe_pdf" && input.Verdict == "reject" && reopening == nil {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO human_actions
				(job_id, kind, status, detail, requires_auth, blocked_by, diagnosis, revision, created_at)
			VALUES (?, 'manual_download', 'open', ?, 0, '', '', 1, ?)`,
			action.JobID, "the held PDF was rejected; supply a different file", now); err != nil {
			return ReviewResolution{}, normalizeReviewBusy(err)
		}
	}
	if Terminal(to) {
		if err := closeTerminalHumanActions(ctx, tx, action.JobID, to, now); err != nil {
			return ReviewResolution{}, normalizeReviewBusy(err)
		}
	}
	if reopening != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET updated_at = ? WHERE id = ?`, reopening.SettledAt, action.JobID); err != nil {
			return ReviewResolution{}, normalizeReviewBusy(err)
		}
		if err := reopenAdvisoryTx(ctx, tx, reopening); err != nil {
			return ReviewResolution{}, normalizeReviewBusy(err)
		}
	}
	resolutionDetail, err := json.Marshal(map[string]any{"action_id": action.ID, "verdict": input.Verdict})
	if err != nil {
		return ReviewResolution{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'human_action.resolve', ?)`,
		action.JobID, now, string(resolutionDetail)); err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'job.transition', ?)`,
		action.JobID, now, string(detail)); err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	if err := tx.Commit(); err != nil {
		return ReviewResolution{}, normalizeReviewBusy(err)
	}
	if txOwner.Valid {
		js.unholdJobIfHolder(action.JobID, txOwner.String)
	}
	if to == StateCancelled {
		js.notifyCancelled(action.JobID)
	}
	return ReviewResolution{Outcome: ReviewApplied, JobID: action.JobID, State: to}, nil
}

func normalizeReviewBusy(err error) error {
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "sqlite_busy") || strings.Contains(message, "database is locked") || strings.Contains(message, "database is busy") {
		return fmt.Errorf("%w: review transaction busy", ErrConflict)
	}
	return err
}

// DismissHumanAction atomically closes an open human action (compare-and-swap
// on revision). It cancels the job only when no other human actions remain open
// and that job is currently parked on the dismissed action: awaiting_human for
// openurl_handoff, manual_download, openurl_available, or document_delivery; or
// needs_review for verify_identity or unsafe_pdf. A stale action from another
// state is closed without disturbing the job's live work.
// downloads_access_required is deliberately excluded from the awaiting_human
// list even though that action also parks a job there: the pending download
// itself is fine, only the folder grant is missing, so dismissing it must never
// cancel the acquisition.
func (js *Store) DismissHumanAction(ctx context.Context, actionID, expectedRevision int64) (jobID string, err error) {
	if actionID <= 0 || expectedRevision <= 0 {
		return "", errors.New("dismiss requires a positive action ID and revision")
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return "", normalizeReviewBusy(err)
	}
	defer func() { _ = tx.Rollback() }()

	// LEFT JOIN, as listHumanActions: an action whose job row has gone stays
	// closable. Its empty state parks no job, so nothing is cancelled.
	var actionKind, state string
	if err := tx.QueryRowContext(ctx, `
		SELECT human_actions.job_id, human_actions.kind, COALESCE(jobs.state, '')
		FROM human_actions
		LEFT JOIN jobs ON jobs.id = human_actions.job_id
		WHERE human_actions.id = ?`, actionID).Scan(&jobID, &actionKind, &state); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("no review action %d; run `papio actions list`: %w", actionID, ErrHumanActionNotFound)
		}
		return "", normalizeReviewBusy(err)
	}
	now := store.Now()
	res, err := tx.ExecContext(ctx,
		`UPDATE human_actions SET status = 'cancelled', resolved_at = ? WHERE id = ? AND status = 'open' AND revision = ?`,
		now, actionID, expectedRevision)
	if err != nil {
		return "", normalizeReviewBusy(err)
	}
	if changed, err := res.RowsAffected(); err != nil {
		return "", err
	} else if changed != 1 {
		return "", fmt.Errorf("%w: human action %d is not open at revision %d", ErrConflict, actionID, expectedRevision)
	}
	resolutionDetail, err := json.Marshal(map[string]any{"action_id": actionID, "verdict": "dismiss"})
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, 'human_action.resolve', ?)`,
		jobID, now, string(resolutionDetail)); err != nil {
		return "", normalizeReviewBusy(err)
	}
	var otherActionOpen bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM human_actions
			WHERE job_id = ? AND status = 'open')`, jobID).Scan(&otherActionOpen); err != nil {
		return "", normalizeReviewBusy(err)
	}
	if err := tx.Commit(); err != nil {
		return "", normalizeReviewBusy(err)
	}
	if !otherActionOpen && dismissalCancelsParkedJob(actionKind, state) {
		if err := js.Cancel(ctx, jobID, TerminalReasonUserDismissed); err != nil {
			return jobID, &ErrDismissNotCancelled{ActionID: actionID, JobID: jobID, Cause: err}
		}
	}
	return jobID, nil
}

func dismissalCancelsParkedJob(actionKind, state string) bool {
	switch state {
	case StateAwaitingHuman:
		// downloads_access_required is awaiting_human too, but intentionally
		// absent here — see DismissHumanAction's doc comment.
		return actionKind == "openurl_handoff" || actionKind == "manual_download" || actionKind == "openurl_available" || actionKind == ActionKindDocumentDelivery
	case StateNeedsReview:
		return actionKind == "verify_identity" || actionKind == "unsafe_pdf"
	default:
		return false
	}
}

// HumanAction is one pending or resolved human step.
type HumanAction struct {
	ID               int64  `json:"id"`
	JobID            string `json:"job_id"`
	Kind             string `json:"kind"`
	Status           string `json:"status"`
	Detail           string `json:"detail,omitempty"`
	RequiresAuth     bool   `json:"requires_auth"`
	BlockedBy        string `json:"blocked_by,omitempty"`
	CreatedAt        string `json:"created_at"`
	CandidateID      int64  `json:"candidate_id,omitempty"`
	QuarantinePath   string `json:"quarantine_path,omitempty"`
	QuarantineSHA256 string `json:"quarantine_sha256,omitempty"`
	Revision         int64  `json:"revision"`
}

// QuiesceAfter is how long an open human action keeps drawing papio's own
// initiative — automatic browser offers and escalating reminders — before it
// goes quiet.
//
// It exists because "open forever" and "notified forever" were the same thing.
// The reminder backoff caps the interval at 24h but never the count, and the
// bridge re-offers every open handoff whenever a browser session goes live, so
// one handoff nobody could complete produced roughly sixty tabs and seven
// notifications over three days. Some of those are papio's fault and get fixed
// at the source (a DOI that does not exist is now caught before the park); the
// rest are not, and never will be — a title the library simply does not hold,
// a provider that changed its login, a job the user has decided to ignore.
//
// Going quiet is deliberately NOT expiry. The action stays open, stays listed,
// and stays openable: `papio actions open` drives a quiesced handoff on
// demand, because an explicit command is user intent in a way a session-live
// tick is not. papio simply stops volunteering. `papio doctor` reports the
// count so the queue does not go silently stale.
//
// Seven days is one working week: long enough that an ordinary "I'll get to it
// after the weekend" handoff is untouched, short enough that a dead one stops
// costing a tab per session.
const QuiesceAfter = 7 * 24 * time.Hour

// Quiesced reports whether this action has been open long enough that papio
// should stop acting on it unprompted. An unparseable timestamp reports false:
// the visible, noisy behaviour is the safe failure here, because the quiet one
// would strand an action with nothing pointing at it.
func (a HumanAction) Quiesced(now time.Time) bool {
	created, err := time.Parse(time.RFC3339Nano, a.CreatedAt)
	if err != nil {
		return false
	}
	return now.Sub(created) >= QuiesceAfter
}

// HandoffAcceptedLease bounds how long a single accepted browser drive can
// justify holding an epoch open before the absence of any terminal or
// progress event marks that drive fruitless. It is deliberately longer than
// the extension's own 3-minute drive timeout so one physical drive — which
// may re-acknowledge across a service-worker restart — is never split into
// two counted epochs.
//
// It must also exceed the longest an accepted handoff can sit WITHOUT being
// driven at all, because the extension sends job_accept on its queued path
// too (background.ts queues under governor pressure, then releases after
// QUEUED_HANDOFF_RELEASE_MS; ADR-0013's 2026-08-06 addendum ratifies that
// 45-second evidence-free release). Nothing daemon-side distinguishes queued
// from driving, so a lease shorter than the queue wait would charge a job for
// waiting its turn and quiesce a healthy backlog — the same mistake as
// counting raw offers, one layer down. The bound is the extension's own
// arithmetic: at most maxOutstandingOffers (4) accepted handoffs against
// HANDOFF_DRIVE_LIMIT (2) slots, each held up to the 3-minute drive timeout,
// plus the 45-second release, so 6m45s worst case. Ten minutes clears that
// with margin and still settles the incident this exists for, whose epochs
// were hours to days apart: replayed over its real event history it yields
// 15 fruitless epochs against a bound of 3.
const HandoffAcceptedLease = 10 * time.Minute

// MaxAutomaticHandoffEpochs is how many fruitless drive epochs an open
// handoff tolerates before papio stops re-offering it on its own initiative.
// In the verified field incident a single openurl_handoff for a paper that
// needed no institution was offered 38 times over three days with zero
// terminal browser.provider_outcome events, pinning both of the extension's
// handoff drive slots and spawning a duplicate tab per service-worker
// restart — and the action was only 3.07 days old the whole time, well
// inside QuiesceAfter's seven-day fence. Time alone was never going to catch
// this; it needed evidence from what each accepted drive actually did.
//
// These are safety invariants, not operator tuning: a config field would
// force a config/binary lockstep deploy for a number that should never need
// per-deployment adjustment.
const MaxAutomaticHandoffEpochs = 3

// HandoffOfferState is the automatic-offer decision folded from a job's
// persisted event history: how many browser drives in a row produced no
// terminal or progress signal, and whether that streak should stop papio
// from re-offering unprompted.
type HandoffOfferState struct {
	FruitlessEpochs int
	Quiesced        bool
}

// terminalHandoffEvent reports whether an event proves the drive produced
// something. It is the single definition the fold consults twice: once to
// exempt a late signal from the lease boundary, and once to close its epoch.
// Keep it beside the switch that uses it — two drifting notions of "terminal"
// would resurrect the boundary bug it exists to prevent.
func terminalHandoffEvent(kind string, event map[string]any) bool {
	switch kind {
	case "browser.provider_outcome", "browser.download_started", "browser.download_complete":
		return true
	case "job.transition":
		detail, _ := event["detail"].(map[string]any)
		from, _ := detail["from"].(string)
		to, _ := detail["to"].(string)
		return from == StateAwaitingHuman && to != StateAwaitingHuman
	}
	return false
}

// ChallengeClearedEvent records that a provider security check papio drove
// into is gone, observed first-hand on papio's own tab (protocol
// MsgChallengeCleared). It closes the epoch it lands in WITHOUT charging it
// and WITHOUT clearing the streak — the only event that does neither.
//
// Both halves are load-bearing. Not charging it: the operator solved a
// captcha papio asked them to solve, and the fold's own rule is that the
// lease bounds SILENCE — a drive that reported a human gate, and then
// reported the gate cleared, was never silent. Charging it retired papers
// whose check the operator had already passed; measured live 2026-08-22 on
// job_012f55be2bbfe0abd0ce456e36, quiesced at three epochs, every one of them
// interrupted by a challenge that was subsequently cleared.
//
// And not clearing the streak: a cleared check is not evidence the drive can
// now succeed, only that this particular obstacle is gone. Treating it as a
// terminal outcome would zero the count, so a provider that challenges on
// every attempt would refill the budget forever and MaxAutomaticHandoffEpochs
// could never fire — the immortal-handoff hazard HandoffEpochsResetEvent's own
// comment refuses to open. A check that is never cleared still ages out and is
// still charged, so a genuinely walled paper still quiesces after three.
//
// This is deliberately NOT a budget reset (ADR-0013: a fresh browser-local
// verdict "does not reset authentication-attempt budgets, and it does not
// open, resolve, or retry an auth-stalled human action"). It neither credits
// nor debits, and it resolves nothing.
const ChallengeClearedEvent = "browser.challenge_cleared"

// ProviderCooldownEvent records that a provider host refused the browser (a
// block or rate-limit page, reported as provider_outcome rate_limited) and
// that papio should not drive that host again before detail "until"
// (RFC 3339, UTC). detail "host" is the lowercase host the extension
// reported. The job itself waits in retry_wait for the same interval, so a
// refusal is retried later instead of latching adapter drift or parking the
// paper for a human who has nothing to solve.
const ProviderCooldownEvent = "browser.provider_cooldown"

// JobAcceptDispositionQueued marks a browser.job_accept the extension sent
// while taking the offer into its own queue rather than driving it. Only a
// driving accept opens a drive epoch, so a paper waiting its turn behind the
// extension's single drive slot is never charged for the wait.
const JobAcceptDispositionQueued = "queued"

// acceptedDrive reports whether a browser.job_accept event represents a drive
// actually starting. An absent disposition means driving: an older extension
// cannot say, and every ack it sends has always been counted as one.
func acceptedDrive(event map[string]any) bool {
	detail, ok := event["detail"].(map[string]any)
	if !ok {
		return true
	}
	disposition, _ := detail["disposition"].(string)
	return disposition != JobAcceptDispositionQueued
}

// HandoffEpochsResetEvent restarts a job's fruitless-drive streak from zero.
//
// It exists because the verdict is DERIVED from history, not stored: correcting
// the rule that mis-charged an epoch does not un-charge the accepts already on
// the stream, since a pre-fix `browser.job_accept` carries no disposition and
// therefore reads as a drive. A repair must say so explicitly rather than
// guess retrospectively which historical acks were really queue waits.
//
// Emitted only by a migration or an operator repair — never by a live path,
// which would give any caller a way to make a genuinely dead handoff immortal.
const HandoffEpochsResetEvent = "browser.handoff_epochs_reset"

// ProjectHandoffOfferState folds a job's event history into the automatic-offer
// decision. events are the `[]map[string]any` rows returned by the store, oldest
// first; each has a "kind" string and a "detail" map. actionCreatedAt scopes the
// fold to the currently open human action: a job that re-entered awaiting_human
// carries its whole history in events, and a prior, already-resolved action's
// drives must not count against a fresh one.
//
// An unparseable actionCreatedAt, or an unparseable event timestamp, fails
// open (not quiesced) for the same reason Quiesced does: the noisy failure is
// the safe one here, because the quiet one strands the action.
func ProjectHandoffOfferState(events []map[string]any, actionCreatedAt string, now time.Time) HandoffOfferState {
	created, err := time.Parse(time.RFC3339Nano, actionCreatedAt)
	if err != nil {
		return HandoffOfferState{}
	}

	var epochStart time.Time
	open := false
	fruitless := 0
	// mode: charge a fruitless drive, clear the streak, or neither. "Neither"
	// exists for ChallengeClearedEvent alone — see its doc comment for why a
	// cleared security check must not be charged and must not credit either.
	type epochClose int
	const (
		chargeFruitless epochClose = iota
		clearStreak
		neither
	)
	closeEpoch := func(mode epochClose) {
		if !open {
			return
		}
		open = false
		switch mode {
		case chargeFruitless:
			fruitless++
		case clearStreak:
			fruitless = 0
		case neither:
		}
	}

	for _, event := range events {
		atStr, _ := event["at"].(string)
		at, err := time.Parse(time.RFC3339Nano, atStr)
		if err != nil {
			return HandoffOfferState{}
		}
		if at.Before(created) {
			continue // belongs to a prior, already-resolved human action
		}
		// Classify before the lease boundary is applied. A terminal signal
		// closes the epoch it belongs to however late it lands: the lease
		// bounds SILENCE, and a drive that finally reported is not silent. An
		// SSO or 2FA detour can easily outrun ten minutes, and force-closing
		// that epoch as fruitless first would both charge a successful drive
		// and swallow its reset, since closeEpoch no-ops once the epoch is
		// shut. Three slow-but-successful drives would then quiesce a healthy
		// job — the false-quiescing this fence exists to prevent.
		kind, _ := event["kind"].(string)
		// A cleared challenge is exempt from the boundary for the same reason
		// a terminal signal is: it is a report, not silence. Without this the
		// boundary force-closes the epoch as fruitless first and the exemption
		// below no-ops on an already-shut epoch — the exact swallowing bug the
		// comment above records for terminal events.
		if open && !terminalHandoffEvent(kind, event) && kind != ChallengeClearedEvent &&
			at.Sub(epochStart) >= HandoffAcceptedLease {
			closeEpoch(chargeFruitless) // lease elapsed before anything terminal arrived
		}
		switch {
		case kind == HandoffEpochsResetEvent:
			// A repair, not an outcome: it makes no claim about what any drive
			// did, only that the streak before it was mis-counted.
			open = false
			fruitless = 0
		case kind == "browser.handoff_offered":
			// An offer is papio's own act, not a drive. Opening an epoch here
			// charged a paper for being ASKED — so a queue that never reached
			// it still burned its budget. Measured live 2026-08-21: 78 papers
			// permanently quiesced on 438 accepted handoffs of which 77 papers
			// never had a single surface (`browser_candidates` empty), because
			// one stuck sign-in held the extension's only drive slot and every
			// sibling was queued, acked, and dropped at
			// QUEUED_HANDOFF_RELEASE_MS. An unacked offer is a transport or
			// attention failure, which this fence already declines to charge.
		case kind == "browser.job_accept":
			// Reconnect re-acknowledgements land here too; if an epoch is
			// already open and still within lease, this is the SAME epoch —
			// counting raw acks would turn one stuck drive into dozens.
			// browser.job_reject and send failures are transport problems,
			// not a fruitless drive: they match nothing here and fall through.
			//
			// A `queued` disposition is the extension saying it took the offer
			// into its queue and is NOT driving it. Absent means driving: an
			// older extension cannot say, and its acks have always meant a
			// drive, so the silent-drive incident this fence exists for stays
			// caught.
			if acceptedDrive(event) && !open {
				epochStart = at
				open = true
			}
		case kind == "browser.institutional_effect_authorized":
			// An institutional materialization drive. This fence used to see
			// only `job_accept`, so a job driven through claims and effects
			// could re-drive without bound: measured live 2026-08-23, one
			// paper (10.2196/83927) minted 17 claims between 02:10 and 04:40
			// behind 14 authorized effects, 30 `browser.auth_pending` and zero
			// `browser.job_accept`, and held its institution's provider fence
			// throughout. `FocusHandoffs` therefore prepared no candidate for
			// any of 58 sibling handoffs and `papio actions open` degraded to
			// printing a link for every one of them — the starvation the
			// handoff_offered comment above records, one layer down and
			// invisible to the same fence.
			//
			// Authorization is the drive: the daemon has handed the effect to
			// the browser and expects a result, which is what `job_accept`
			// means on the other path. Neither `auth_pending` nor
			// `auth_returned` is terminal, so a job that only ever reaches a
			// sign-in wall now charges one epoch per elapsed lease instead of
			// driving forever; a delivery still clears the streak through
			// terminalHandoffEvent. `!open` keeps a re-authorization inside a
			// live epoch on that epoch, exactly as a reconnect ack does above.
			if !open {
				epochStart = at
				open = true
			}
		case kind == ChallengeClearedEvent:
			// Neither charged nor credited. Ordered after job_accept so a clear
			// arriving before any drive opened is simply inert.
			closeEpoch(neither)
		case terminalHandoffEvent(kind, event):
			closeEpoch(clearStreak)
		}
	}
	if open && now.Sub(epochStart) >= HandoffAcceptedLease {
		closeEpoch(chargeFruitless)
	}
	return HandoffOfferState{
		FruitlessEpochs: fruitless,
		Quiesced:        fruitless >= MaxAutomaticHandoffEpochs,
	}
}

// OpenHandoffJob binds one open institutional handoff action to its awaiting
// job row. The bridge uses this joined view to drain arbitrarily large
// handoff backlogs without one Get query per action.
type OpenHandoffJob struct {
	Row    Row
	Action HumanAction
}

// ListOpenHandoffJobs returns all open institutional handoffs and their
// awaiting-human jobs in one joined query. Identifiers are selected through
// indexed scalar lookups so the returned rows remain complete without a
// follow-up query per job.
func (js *Store) ListOpenHandoffJobs(ctx context.Context) ([]OpenHandoffJob, error) {
	rows, _, err := js.listOpenHandoffJobs(ctx, "", 0, false)
	return rows, err
}

// ListOpenHandoffJobsPage returns one bounded oldest-first page of open
// institutional handoffs and whether another page exists behind it.
func (js *Store) ListOpenHandoffJobsPage(ctx context.Context, limit int) ([]OpenHandoffJob, bool, error) {
	return js.listOpenHandoffJobs(ctx, "", EffectiveListLimit(limit), true)
}

// WithOpenHandoffJob holds the store's sole database connection while fn
// inspects one currently authorized institutional handoff. State transitions
// and action resolution cannot interleave between the conditional read and
// the caller constructing its response.
func (js *Store) WithOpenHandoffJob(ctx context.Context, jobID string, fn func(OpenHandoffJob) error) error {
	return js.withOpenActionJob(ctx, jobID, fn)
}

// WithOpenRouteJob is WithOpenHandoffJob widened to the kinds that legitimately
// need a freshly minted institution route. A manual download is one: papio
// asked the human to fetch the file, and the page it lives on is behind the
// institution's sign-in, so the route is the same one a handoff gets. It is
// deliberately NOT the accessor the offer path uses — an offer opens a tab by
// itself, and papio must never do that for a paper it asked a human to fetch.
func (js *Store) WithOpenRouteJob(ctx context.Context, jobID string, fn func(OpenHandoffJob) error) error {
	return js.withOpenActionJob(ctx, jobID, fn, "openurl_handoff", "manual_download")
}

func (js *Store) withOpenActionJob(ctx context.Context, jobID string, fn func(OpenHandoffJob) error, kinds ...string) error {
	tx, err := js.S.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, _, err := js.queryOpenHandoffJobs(ctx, tx, jobID, 1, false, kinds...)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return sql.ErrNoRows
	}
	if err := fn(rows[0]); err != nil {
		return err
	}
	return tx.Commit()
}

type handoffQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (js *Store) listOpenHandoffJobs(ctx context.Context, jobID string, limit int, probe bool) ([]OpenHandoffJob, bool, error) {
	return js.queryOpenHandoffJobs(ctx, js.S.DB(), jobID, limit, probe)
}

func (js *Store) queryOpenHandoffJobs(ctx context.Context, queryer handoffQueryer, jobID string, limit int, probe bool, kinds ...string) ([]OpenHandoffJob, bool, error) {
	fetch := limit
	if probe && limit > 0 {
		fetch++
	}
	query := `
		SELECT j.id, j.work_request_id, j.state, j.policy_json,
		       COALESCE(j.artifact_sha256,''), j.selected_candidate_id,
		       j.spent_usd, COALESCE(j.terminal_reason,''), COALESCE(j.retry_at,''),
		       j.created_at, j.updated_at, COALESCE(j.lease_owner,''), COALESCE(j.lease_expires_at,''),
		       COALESCE(w.title,''), COALESCE(w.authors_json,'[]'), COALESCE(w.year,0), COALESCE(w.zotio_item_key,''),
		       COALESCE(w.work_type,''), COALESCE(w.book_title,''), COALESCE(w.book_isbn,''), COALESCE(w.book_doi,''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'doi'),''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'pmid'),''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'arxiv'),''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'isbn'),''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'openalex'),''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'pmcid'),''),
		       ha.id, ha.job_id, ha.kind, ha.status, COALESCE(ha.detail,''), ha.requires_auth,
		       COALESCE(ha.blocked_by,''), ha.created_at, COALESCE(ha.candidate_id,0),
		       COALESCE(ha.quarantine_path,''), COALESCE(ha.quarantine_sha256,''), ha.revision
		FROM human_actions ha
		JOIN jobs j ON j.id = ha.job_id
		JOIN work_requests w ON w.id = j.work_request_id
		WHERE ha.status = 'open' AND j.state = 'awaiting_human'`
	var args []any
	// Auto-offer callers pass openurl_handoff alone. Only the fresh-link mint
	// widens this: a manual download needs the same institution route, and
	// letting it into the offer path instead would have papio opening tabs for
	// papers it explicitly asked a human to fetch.
	switch len(kinds) {
	case 0:
		query += ` AND ha.kind = 'openurl_handoff'`
	case 1:
		query += ` AND ha.kind = ?`
		args = append(args, kinds[0])
	default:
		query += ` AND ha.kind IN (?` + strings.Repeat(",?", len(kinds)-1) + `)`
		for _, kind := range kinds {
			args = append(args, kind)
		}
	}
	if jobID != "" {
		query += ` AND j.id = ?`
		args = append(args, jobID)
	}
	query += ` ORDER BY j.created_at ASC, j.id ASC, ha.id ASC`
	if fetch > 0 {
		query += ` LIMIT ?`
		args = append(args, fetch)
	}
	result, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = result.Close() }()
	var out []OpenHandoffJob
	for result.Next() {
		var item OpenHandoffJob
		var policyJSON, authorsJSON string
		var artifact sql.NullString
		var selectedID sql.NullInt64
		var doi, pmid, arxiv, isbn, openalex, pmcid string
		if err := result.Scan(
			&item.Row.ID, &item.Row.WorkRequestID, &item.Row.State, &policyJSON,
			&artifact, &selectedID, &item.Row.SpentUSD, &item.Row.TerminalReason, &item.Row.RetryAt,
			&item.Row.CreatedAt, &item.Row.UpdatedAt, &item.Row.LeaseOwner, &item.Row.LeaseExpiresAt,
			&item.Row.Work.Title, &authorsJSON, &item.Row.Work.Year, &item.Row.ZotioItemKey,
			&item.Row.Work.Book.Type, &item.Row.Work.Book.Title, &item.Row.Work.Book.ISBN, &item.Row.Work.Book.DOI,
			&doi, &pmid, &arxiv, &isbn, &openalex, &pmcid,
			&item.Action.ID, &item.Action.JobID, &item.Action.Kind, &item.Action.Status,
			&item.Action.Detail, &item.Action.RequiresAuth, &item.Action.BlockedBy,
			&item.Action.CreatedAt, &item.Action.CandidateID, &item.Action.QuarantinePath,
			&item.Action.QuarantineSHA256, &item.Action.Revision,
		); err != nil {
			_ = result.Close()
			return nil, false, err
		}
		item.Row.ArtifactSHA256 = artifact.String
		item.Row.SelectedCandidateID = selectedID.Int64
		item.Row.Work.DOI, item.Row.Work.PMID, item.Row.Work.ArXiv = doi, pmid, arxiv
		item.Row.Work.ISBN, item.Row.Work.OpenAlex, item.Row.Work.PMCID = isbn, openalex, pmcid
		if err := decodePolicy(policyJSON, &item.Row.Policy); err != nil {
			_ = result.Close()
			return nil, false, fmt.Errorf("job %s policy: %w", item.Row.ID, err)
		}
		if err := json.Unmarshal([]byte(authorsJSON), &item.Row.Work.Authors); err != nil {
			_ = result.Close()
			return nil, false, fmt.Errorf("job %s authors: %w", item.Row.ID, err)
		}
		if item.Row.TerminalReason != "" {
			item.Row.TerminalReason = string(NormalizeTerminalReason(item.Row.TerminalReason))
		}
		out = append(out, item)
	}
	if err := result.Close(); err != nil {
		return nil, false, err
	}
	if err := result.Err(); err != nil {
		return nil, false, err
	}
	more := false
	if limit > 0 && len(out) > limit {
		out, more = out[:limit], true
	}
	return out, more, nil
}

// ListHumanActions returns actions, optionally only open ones. Unbounded: the
// inbox and maintenance callers need the whole set.
func (js *Store) ListHumanActions(ctx context.Context, openOnly bool) ([]HumanAction, error) {
	rows, _, err := js.listHumanActions(ctx, openOnly, nil, "", 0)
	return bareActions(rows), err
}

// ListHumanActionsPage returns one bounded page of actions and whether more
// exist behind it, proven the same way as ListPage.
func (js *Store) ListHumanActionsPage(ctx context.Context, openOnly bool, limit int) ([]HumanAction, bool, error) {
	rows, truncated, err := js.listHumanActions(ctx, openOnly, nil, "", EffectiveListLimit(limit))
	return bareActions(rows), truncated, err
}

// ListHumanActionsPageFor returns one bounded page of actions carrying each
// row's consumer attribution, optionally narrowed to a single consumer. An
// empty consumer is unfiltered.
func (js *Store) ListHumanActionsPageFor(ctx context.Context, openOnly bool, consumer string, limit int) ([]AttributedAction, bool, error) {
	return js.listHumanActions(ctx, openOnly, nil, consumer, EffectiveListLimit(limit))
}

// ListHumanActionsForJob returns every action recorded for one job, open or
// resolved, with its attribution. Unbounded like ListHumanActions: a single
// job's action history is small, and a bound here could hide the open handoff a
// caller is asking about.
func (js *Store) ListHumanActionsForJob(ctx context.Context, jobID string) ([]AttributedAction, error) {
	if jobID == "" {
		return nil, nil
	}
	rows, _, err := js.listHumanActions(ctx, false, []string{jobID}, "", 0)
	return rows, err
}

// ListOpenHumanActionsForJobs returns open actions for the supplied bounded job
// page. Maintenance callers use it rather than materializing every historic
// open action, including terminal advisory rows.
func (js *Store) ListOpenHumanActionsForJobs(ctx context.Context, jobIDs []string) ([]HumanAction, error) {
	if len(jobIDs) == 0 {
		return nil, nil
	}
	rows, _, err := js.listHumanActions(ctx, true, jobIDs, "", 0)
	return bareActions(rows), err
}

// AttributedAction pairs one human action with the consumer that submitted its
// job. Consumer is empty when the submission recorded none, which is the honest
// answer for every request queued before attribution existed: it is not
// backfilled and never defaulted.
//
// It exists because Consumer must not become a HumanAction field. HumanAction is
// the row body of actions.list, decoded with DisallowUnknownFields, so widening
// it would make every older papio reject a newer daemon's listing.
type AttributedAction struct {
	Action         HumanAction
	Consumer       string
	ReviewEvidence *review.Evidence
}

func bareActions(rows []AttributedAction) []HumanAction {
	if len(rows) == 0 {
		return nil
	}
	out := make([]HumanAction, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Action)
	}
	return out
}

// listHumanActions returns every matching action when limit is 0, otherwise one
// page plus a proof of whether more exist: it fetches limit+1 rows and reports
// whether the extra one was there.
//
// The jobs reach is a LEFT JOIN on purpose: an action whose parent job row has
// gone must still be listed and closable, so a missing attribution can never make
// an open action disappear from the inbox.
func (js *Store) listHumanActions(ctx context.Context, openOnly bool, jobIDs []string, consumer string, limit int) ([]AttributedAction, bool, error) {
	return js.queryHumanActions(ctx, openOnly, jobIDs, consumer, limit, 0, false)
}

// ReviewActions returns a page with evidence or a single action by ID. Read
// evidence and revision together so a re-park cannot splice two files.
func (js *Store) ReviewActions(ctx context.Context, openOnly bool, consumer string, limit int, actionID int64) ([]AttributedAction, bool, error) {
	return js.queryHumanActions(ctx, openOnly, nil, consumer, EffectiveListLimit(limit), actionID, true)
}

func (js *Store) queryHumanActions(ctx context.Context, openOnly bool, jobIDs []string, consumer string, limit int, actionID int64, evidence bool) ([]AttributedAction, bool, error) {
	column := "NULL"
	if evidence {
		column = "a.review_evidence"
	}
	q := `SELECT a.id, a.job_id, a.kind, a.status, COALESCE(a.detail,''), a.requires_auth, a.blocked_by, a.created_at,
		COALESCE(a.candidate_id, 0), a.quarantine_path, a.quarantine_sha256, a.revision, j.consumer, ` + column + `
		FROM human_actions a
		LEFT JOIN jobs j ON j.id = a.job_id`
	var where []string
	var args []any
	if openOnly {
		where = append(where, `a.status = 'open'`)
	}
	if actionID != 0 {
		where = append(where, `a.id = ?`)
		args = append(args, actionID)
	}
	if jobIDs != nil {
		where = append(where, `a.job_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(jobIDs)), ",")+`)`)
		for _, id := range jobIDs {
			args = append(args, id)
		}
	}
	if consumer != "" {
		where = append(where, `j.consumer = ?`)
		args = append(args, consumer)
	}
	if len(where) != 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	q += ` ORDER BY a.id DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit+1)
	}
	rows, err := js.S.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var out []AttributedAction
	for rows.Next() {
		var h HumanAction
		var consumer, summary sql.NullString
		if err := rows.Scan(
			&h.ID, &h.JobID, &h.Kind, &h.Status, &h.Detail, &h.RequiresAuth, &h.BlockedBy, &h.CreatedAt,
			&h.CandidateID, &h.QuarantinePath, &h.QuarantineSHA256, &h.Revision, &consumer, &summary,
		); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		out = append(out, AttributedAction{Action: h, Consumer: consumer.String, ReviewEvidence: review.Read(summary.String)})
	}
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := false
	if limit > 0 && len(out) > limit {
		out, truncated = out[:limit], true
	}
	return out, truncated, nil
}

// RecordEvent appends a durable event to a job's ordered event stream.
func (js *Store) RecordEvent(ctx context.Context, jobID, kind string, detail map[string]any) error {
	if jobID == "" || kind == "" {
		return errors.New("job event requires job ID and kind")
	}
	if detail == nil {
		detail = map[string]any{}
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("marshaling job event: %w", err)
	}
	_, err = js.S.DB().ExecContext(ctx,
		`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, ?, ?)`,
		jobID, store.Now(), kind, string(encoded))
	if err != nil {
		return fmt.Errorf("recording job event: %w", err)
	}
	return nil
}

// RecheckOrigin returns the unavailable job that caused this replacement.
// An empty result identifies an ordinary submission. A job.created detail
// that does not parse (rows written before details were real JSON) also
// reports empty: failing here drops the terminal outcome notification for a
// job that did complete, while the empty result still delivers one.
func (js *Store) RecheckOrigin(ctx context.Context, jobID string) (string, error) {
	var detailJSON string
	err := js.S.DB().QueryRowContext(ctx,
		`SELECT detail_json FROM events WHERE job_id = ? AND kind = 'job.created' ORDER BY seq ASC LIMIT 1`,
		jobID).Scan(&detailJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var detail struct {
		RecheckOf string `json:"recheck_of"`
	}
	if err := json.Unmarshal([]byte(detailJSON), &detail); err != nil {
		return "", nil
	}
	return detail.RecheckOf, nil
}

// legacyUndecodableDetailKind is the one event kind whose stored detail may
// legitimately fail to decode: job.created details written before they were
// real JSON carry Go %q escapes (see RecheckOrigin). No guard reads that
// detail back through Events, so the damage is cosmetic and bounded to a row
// that cannot be repaired.
const legacyUndecodableDetailKind = "job.created"

// Events returns a job's event stream in order. A row whose detail_json does
// not decode is durable-state corruption, so Events fails with the job id and
// sequence instead of yielding a nil detail. A nil detail reads exactly like an
// event that never carried one, and the guards that match on detail (retry
// caps, decision budgets, permit ids) would then count the event as absent and
// authorize work its record forbids. Only legacyUndecodableDetailKind is
// exempt.
func (js *Store) Events(ctx context.Context, jobID string) ([]map[string]any, error) {
	rows, err := js.S.DB().QueryContext(ctx,
		`SELECT seq, at, kind, detail_json FROM events WHERE job_id = ? ORDER BY seq ASC`, jobID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []map[string]any
	for rows.Next() {
		var seq int64
		var at, kind, detail string
		if err := rows.Scan(&seq, &at, &kind, &detail); err != nil {
			_ = rows.Close()
			return nil, err
		}
		var d map[string]any
		if err := json.Unmarshal([]byte(detail), &d); err != nil {
			if kind != legacyUndecodableDetailKind {
				_ = rows.Close()
				return nil, fmt.Errorf("job %s event %d (%s): corrupt detail_json: %w", jobID, seq, kind, err)
			}
			d = nil
		}
		out = append(out, map[string]any{"seq": seq, "at": at, "kind": kind, "detail": d})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, rows.Err()
}
