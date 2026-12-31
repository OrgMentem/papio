// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package budget

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"papio/internal/config"
	"papio/internal/store"
)

// BootstrapCreditCap is the bounded egress permitted before a primary identity
// establishes the day's denominator.
const BootstrapCreditCap = 50

// ColdStartCreditCap is the conservative absolute allowance used when the
// bootstrap window is exhausted but no denominator has been captured yet.
const ColdStartCreditCap = 500

// egressTestHooks toggles CommitEgress guards for mutation-resistant tests.
var egressTestHooks = struct {
	enforceDebitLimit  bool
	enforceEgressGates bool
	enforceJobShare    bool
}{
	enforceDebitLimit:  true,
	enforceEgressGates: true,
	enforceJobShare:    true,
}

// BudgetKind names which local budget refused egress.
type BudgetKind int

const (
	KindCredits BudgetKind = iota
	KindUSD
	// KindJobShare refuses one job's request because that job has already
	// taken its share of a source's daily allowance while other work waits.
	// It is a separate kind because Error()'s default branch prints money:
	// a new kind that fell through would report a credit refusal in dollars.
	KindJobShare
)

func (k BudgetKind) String() string {
	switch k {
	case KindCredits:
		return "credits"
	case KindUSD:
		return "usd"
	case KindJobShare:
		return "job_share"
	default:
		return fmt.Sprintf("budget_kind(%d)", k)
	}
}

// Window names the reset horizon for a local budget refusal.
type Window int

const (
	WindowUTCDay Window = iota
	WindowMonth
	WindowSticky
)

func (w Window) String() string {
	switch w {
	case WindowUTCDay:
		return "utc_day"
	case WindowMonth:
		return "month"
	case WindowSticky:
		return "sticky"
	default:
		return fmt.Sprintf("window(%d)", w)
	}
}

// EgressRequest is the wire-side credit commit. Identity is the outgoing
// credential fingerprint, never a construction-time policy default. JobID
// attributes the debit to the work that caused it; empty means the caller could
// not attribute it, and fair-share accounting is skipped rather than guessed.
type EgressRequest struct {
	Source   string
	Identity string
	Credits  int
	JobID    string
	// Receipt, when non-nil, is filled by a successful CommitEgress with the
	// UTC day it charged, so RefundEgress can credit back that same day even
	// if midnight passed in between.
	Receipt *EgressReceipt
}

// EgressReceipt records where CommitEgress charged a request.
type EgressReceipt struct {
	Day string
}

type quotaLatch struct {
	until time.Time
}

type driftLatch struct {
	reason string
}

// CreditPolicy configures the source-wide daily credit fuse.
type CreditPolicy struct {
	DailyCreditFraction float64
	DailyCreditLimit    int // hard maximum; 0 = no absolute cap, not unmetered
}

// WithCreditPolicy supplies per-source fuse knobs for CommitEgress. When nil,
// fraction defaults to 0.5 with no hard maximum (limit 0).
func WithCreditPolicy(fn func(source string) CreditPolicy) Option {
	return func(m *Manager) {
		m.creditPolicy = fn
	}
}

// JobCreditShare is the fraction of a source's daily allowance one job may
// consume while other work is waiting on that source.
//
// 0.25 is measured, not chosen for roundness. Against the operator's own store,
// jobs that reached `ready` needed a median of 11 wire attempts, 616 at p99 and
// 1,376 at the maximum; on OpenAlex's 10,000-credit day a quarter share is
// 2,500 credits, so the observed worst-case SUCCESSFUL job stays inside it with
// room to spare. The share is what stops one job draining a day, not a guess at
// how much work a paper "should" need — which is why the earlier attempt-count
// cap was rejected outright: healthy and pathological jobs overlap by a decimal
// order of magnitude on that axis, so any threshold that bit the hog also
// killed papers that would have arrived.
const JobCreditShare = 0.25

// ContentionProbe reports whether work other than exceptJobID is currently
// waiting to make requests. It is injected because the job lifecycle is not
// budget's to know: budget owns the money, the job package owns the states.
//
// The question is not per-source because papio's resolve pass is not: a pass
// calls every enabled source, so a job waiting to resolve contends for all of
// them.
//
// It is read OUTSIDE the egress transaction on purpose. The counter it guards
// must be atomic because it is money, but the contention answer may be one pass
// stale with no lasting consequence: a false "nobody waiting" grants one extra
// request to a job already at its share, and a false "someone waiting" defers a
// job that could have run. Availability is the safe failure mode (ADR-0024), so
// a probe that errors is treated as no contention rather than as a refusal.
type ContentionProbe func(ctx context.Context, exceptJobID string) (bool, error)

// WithContentionProbe supplies the "other work is waiting" signal that makes
// the per-job share bind. Without it the share never binds at all: deferring a
// job when nothing else wants the source helps nobody, because an unspent
// allowance cannot be banked — measured live against OpenAIRE, where 94% of a
// free hourly allowance went unused across hours that had no demand.
func WithContentionProbe(probe ContentionProbe) Option {
	return func(m *Manager) {
		m.contention = probe
	}
}

// CreditPolicyFromConfig is the ONE mapping from source configuration to fuse
// policy. Every reader of the day's allowance — the egress authority that
// refuses work, and the diagnostics that explain the refusal — must derive it
// here, because a second copy of this mapping is a second answer to "how much
// may this identity spend today", and the two disagree the moment one is
// edited.
func CreditPolicyFromConfig(cfg config.Config) func(string) CreditPolicy {
	return CreditPolicyFromSource(cfg.SourcePolicy)
}

// CreditPolicyFromSource lets runtime credentials and diagnostics share the
// same effective source policies without putting secrets into Config.
func CreditPolicyFromSource(sourcePolicy func(string) config.Source) func(string) CreditPolicy {
	return func(source string) CreditPolicy {
		p := sourcePolicy(source)
		return CreditPolicy{
			DailyCreditFraction: p.DailyCreditFraction,
			DailyCreditLimit:    p.DailyCreditLimit,
		}
	}
}

// CreditStatus reports what the fuse would enforce for one source right now.
// Read-only: it opens no transaction and commits nothing, so it can never be
// the thing that authorizes a request.
type CreditStatus struct {
	Source string
	Day    string
	// Committed is the credits this source has durably paid for today.
	Committed int
	// Limit is the ceiling Committed is measured against. Meaningless when
	// Unmetered.
	Limit int
	// Denominator is the provider-reported daily limit the ceiling is a
	// fraction of; 0 means today's first response has not been read yet, so
	// Limit is the conservative bootstrap/cold-start cap instead.
	Denominator int
	Unmetered   bool
	// DriftReason is set when the provider's own prices stopped matching the
	// schedule papio committed against, which closes egress until acknowledged.
	DriftReason string
	// Identities names every credential that has transacted with this source,
	// as fingerprints, never credentials. The fuse is source-wide and keeps one
	// row per day, so this is what the allowance is SHARED BY — it is not a
	// per-credential breakdown of the spend, which the ledger does not record.
	Identities []string
}

// Exhausted reports whether today's allowance is spent. It is deliberately not
// an authority: CommitEgress re-decides this inside the committing transaction.
func (s CreditStatus) Exhausted() bool {
	return s.DriftReason != "" || (!s.Unmetered && s.Committed >= s.Limit)
}

// CreditStatus reads one source's fuse state: the counters for the current UTC
// day, and any sticky closure from any day, which only an acknowledgement ends.
func (m *Manager) CreditStatus(ctx context.Context, source string) (CreditStatus, error) {
	day := utcDay(m.now().UTC())
	status := CreditStatus{Source: source, Day: day}
	var row fuseRow
	err := m.db.QueryRowContext(ctx, `SELECT credits_committed, denominator
		FROM source_credit_fuse WHERE source = ? AND utc_day = ?`, source, day).
		Scan(&row.committed, &row.denominator)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// No row is a fact, not a miss: nothing has been spent today.
	case err != nil:
		return CreditStatus{}, err
	}
	reason, closed, err := stickyClosure(ctx, m.db, source)
	if err != nil {
		return CreditStatus{}, err
	}
	if closed {
		status.DriftReason = reason
	}
	status.Committed = row.committed
	if row.denominator.Valid {
		status.Denominator = int(row.denominator.Int64)
	}
	status.Limit, status.Unmetered = m.allowanceFor(row, m.creditPolicyFor(source))

	rows, err := m.db.QueryContext(ctx,
		`SELECT DISTINCT identity FROM source_budgets WHERE source = ? ORDER BY identity`, source)
	if err != nil {
		return CreditStatus{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var identity string
		if err := rows.Scan(&identity); err != nil {
			return CreditStatus{}, err
		}
		status.Identities = append(status.Identities, identity)
	}
	return status, rows.Err()
}

func (m *Manager) creditPolicyFor(source string) CreditPolicy {
	if m.creditPolicy != nil {
		return m.creditPolicy(source)
	}
	return CreditPolicy{DailyCreditFraction: 0.5, DailyCreditLimit: 0}
}

func utcDay(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

func nextUTCMidnight(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
}

func nextUTCMonth(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

func latchKey(source, identity string) string {
	return source + "\x00" + identity
}

// LatchQuota records a provider-reported near-exhaustion for one credential
// process-locally, immediately, before any durable write is attempted. It
// clamps to MaxDeferHorizon as Defer does: the latch stands in for the durable
// gate and must not outlive it.
func (m *Manager) LatchQuota(source, identity string, until time.Time) {
	m.latch(&m.quotaLatches, source, identity, until)
}

// LatchRetryAfter keeps a failed or blocked cooldown write from reopening
// egress in this process. Unlike a quota latch it never permits fallback.
func (m *Manager) LatchRetryAfter(source, identity string, until time.Time) {
	m.latch(&m.retryLatches, source, identity, until)
}

func (m *Manager) latch(rows *map[string]quotaLatch, source, identity string, until time.Time) {
	if source == "" || identity == "" {
		return
	}
	now := m.now()
	until = clampGate(until.UTC(), now)
	m.latchMu.Lock()
	defer m.latchMu.Unlock()
	if *rows == nil {
		*rows = make(map[string]quotaLatch)
	}
	key := latchKey(source, identity)
	if prior := (*rows)[key].until; prior.After(until) && !prior.After(now.Add(MaxDeferHorizon)) {
		return
	}
	(*rows)[key] = quotaLatch{until: until}
}

func (m *Manager) latchedRetryUntil(source, identity string) *time.Time {
	m.latchMu.Lock()
	defer m.latchMu.Unlock()
	return m.latchedUntil(m.retryLatches, source, identity)
}

// latchedQuotaUntil reports an unexpired latch. A latch written while the wall
// clock ran ahead lies beyond the corrected clock's horizon, so it is clamped
// again here, as clampGate does for a stored gate. The clamped deadline
// replaces the entry, as repairSkewedGates pins a stored one: a clamp that
// only rode on each read would slide to a fresh now+horizon forever.
func (m *Manager) latchedQuotaUntil(source, identity string) *time.Time {
	m.latchMu.Lock()
	defer m.latchMu.Unlock()
	return m.latchedUntil(m.quotaLatches, source, identity)
}

func (m *Manager) latchedUntil(rows map[string]quotaLatch, source, identity string) *time.Time {
	if len(rows) == 0 {
		return nil
	}
	key := latchKey(source, identity)
	entry, ok := rows[key]
	if !ok {
		return nil
	}
	now := m.now().UTC()
	if !entry.until.After(now) {
		delete(rows, key)
		return nil
	}
	if clamped := clampGate(entry.until, now); !clamped.Equal(entry.until) {
		entry.until = clamped
		rows[key] = entry
	}
	t := entry.until
	return &t
}

// QuotaLatchedUntil reports an active process-local quota latch.
func (m *Manager) QuotaLatchedUntil(source, identity string) (time.Time, bool) {
	if until := m.latchedQuotaUntil(source, identity); until != nil {
		return *until, true
	}
	return time.Time{}, false
}

func (m *Manager) setDriftLatch(source, reason string) {
	m.latchMu.Lock()
	defer m.latchMu.Unlock()
	if m.driftLatches == nil {
		m.driftLatches = make(map[string]driftLatch)
	}
	m.driftLatches[source] = driftLatch{reason: reason}
}

func (m *Manager) driftLatched(source string) (bool, string) {
	m.latchMu.Lock()
	defer m.latchMu.Unlock()
	entry, ok := m.driftLatches[source]
	return ok, entry.reason
}

// clearDriftLatch drops the in-process latch and reports whether one was set.
func (m *Manager) clearDriftLatch(source string) bool {
	m.latchMu.Lock()
	defer m.latchMu.Unlock()
	_, ok := m.driftLatches[source]
	delete(m.driftLatches, source)
	return ok
}

type fuseRow struct {
	committed   int
	denominator sql.NullInt64
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// stickyClosure reports whether the source is closed until acknowledged, from
// the newest durable closure on ANY UTC day. A closure is source-wide and has
// no timed reopen (ADR-0024 §8); the fuse row it is recorded on is keyed by
// day only because the counters beside it are, so reading just today's row
// would let a restart after UTC midnight forget it.
func stickyClosure(ctx context.Context, q rowQuerier, source string) (reason string, closed bool, err error) {
	var stored sql.NullString
	err = q.QueryRowContext(ctx, `SELECT drift_reason FROM source_credit_fuse
		WHERE source = ? AND drift_closed_at IS NOT NULL AND drift_closed_at != ''
		ORDER BY drift_closed_at DESC LIMIT 1`, source).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if stored.String == "" {
		return "cost schedule changed", true, nil
	}
	return stored.String, true, nil
}

func (m *Manager) allowanceFor(row fuseRow, policy CreditPolicy) (limit int, unmetered bool) {
	// 0 fraction disables the ceiling per plan (matching 0=unmetered for
	// budgets) — but every request still commits. Only DailyCreditLimit==0
	// is not unmetered; it is "no hard maximum".
	if policy.DailyCreditFraction == 0 {
		return 0, true
	}
	fraction := policy.DailyCreditFraction

	var basis int
	if row.denominator.Valid {
		basis = int(math.Round(fraction * float64(row.denominator.Int64)))
	} else if row.committed >= BootstrapCreditCap {
		basis = ColdStartCreditCap
	} else {
		basis = BootstrapCreditCap
	}
	// A captured figure is a real allowance, so it floors at 1 as
	// jobShareLimit does: fraction × a small denominator can round to 0, and
	// 0 would refuse every request for the source until UTC midnight.
	if basis < 1 {
		basis = 1
	}
	limit = basis
	if policy.DailyCreditLimit != 0 && limit > policy.DailyCreditLimit {
		limit = policy.DailyCreditLimit
	}
	return limit, false
}

// CommitEgress is the egress authority. It revalidates EVERY durable no-egress
// authority for the outgoing identity and debits the request shape's
// conservative credit cost in ONE transaction. Returns *ErrDeferred for a gate,
// *ErrExceeded for the fuse. No blocking wait may follow a nil return.
func (m *Manager) CommitEgress(ctx context.Context, req EgressRequest) error {
	if req.Source == "" {
		return errors.New("source name is required")
	}
	if req.Identity == "" {
		return errors.New("egress identity is required")
	}
	if req.Credits < 1 {
		return fmt.Errorf("invalid egress credit cost %d", req.Credits)
	}
	if latched, _ := m.driftLatched(req.Source); latched {
		return &ErrExceeded{
			Source:   req.Source,
			Identity: req.Identity,
			Kind:     KindCredits,
			Window:   WindowSticky,
		}
	}
	if err := m.repairSkewedGates(ctx, req.Source); err != nil {
		return err
	}
	policy := m.creditPolicyFor(req.Source)

	// The production probe reads through the same single-connection database.
	// Read it before BeginTx so the transaction cannot block its own callback.
	otherWaiting := false
	if egressTestHooks.enforceJobShare && req.JobID != "" && policy.DailyCreditFraction != 0 {
		otherWaiting = m.otherWorkWaiting(ctx, req.JobID)
	}

	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// The contention probe and the shared write lock can span midnight.
	// Check and charge the day we can actually send on.
	now := m.now().UTC()
	day := utcDay(now)
	if _, closed, err := stickyClosure(ctx, tx, req.Source); err != nil {
		return err
	} else if closed {
		return &ErrExceeded{
			Source:   req.Source,
			Identity: req.Identity,
			Kind:     KindCredits,
			Window:   WindowSticky,
		}
	}
	row, err := m.readFuseRow(ctx, tx, req.Source, day)
	if err != nil {
		return err
	}

	if egressTestHooks.enforceEgressGates {
		if err := m.checkEgressGates(ctx, tx, req, now); err != nil {
			return err
		}
	}

	limit, unmetered := m.allowanceFor(row, policy)
	if egressTestHooks.enforceDebitLimit && !unmetered && row.committed+req.Credits > limit {
		return creditExceeded(req, row.committed, req.Credits, limit, now)
	}

	// Fair share, checked before the debit and only where there is an
	// allowance to divide: an unmetered source has no day to run out of.
	if egressTestHooks.enforceJobShare && !unmetered && req.JobID != "" {
		taken, err := m.jobShareTaken(ctx, tx, req.JobID, req.Source, day)
		if err != nil {
			return err
		}
		share := jobShareLimit(limit)
		if taken+req.Credits > share && otherWaiting {
			return jobShareExceeded(req, taken, req.Credits, share, now)
		}
	}

	debitUnmetered := unmetered || !egressTestHooks.enforceDebitLimit
	affected, err := m.debitCredits(ctx, tx, req.Source, day, req.Credits, limit, debitUnmetered)
	if err != nil {
		return err
	}
	if affected == 0 {
		row, err = m.readFuseRow(ctx, tx, req.Source, day)
		if err != nil {
			return err
		}
		return creditExceeded(req, row.committed, req.Credits, limit, now)
	}
	if m.sharedDigest != "" {
		if _, err := tx.ExecContext(ctx, reserveRequest, req.Source, req.Identity, day); err != nil {
			return err
		}
	}
	// The job's share is charged in the SAME transaction as the source-wide
	// debit, so a job can never spend a credit that its own share did not
	// record. Charged even when the share does not currently bind: the
	// counter must be a complete record of what the job spent today, or the
	// first pass under contention would read as the job's first spend.
	if req.JobID != "" {
		if err := m.chargeJobShare(ctx, tx, req.JobID, req.Source, day, req.Credits); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if req.Receipt != nil {
		req.Receipt.Day = day
	}
	return nil
}

func creditExceeded(req EgressRequest, committed, attempt, limit int, now time.Time) *ErrExceeded {
	return &ErrExceeded{
		Source:    req.Source,
		Identity:  req.Identity,
		Kind:      KindCredits,
		Window:    WindowUTCDay,
		Until:     nextUTCMidnight(now),
		Committed: committed,
		Attempt:   float64(attempt),
		Limit:     float64(limit),
	}
}

// jobShareLimit is one job's ceiling out of a day's allowance. It floors at 1
// so a tiny allowance (the bootstrap cap, before any provider figure has been
// observed) still admits single requests rather than refusing every job
// including the only one running.
func jobShareLimit(limit int) int {
	share := int(float64(limit) * JobCreditShare)
	if share < 1 {
		return 1
	}
	return share
}

func jobShareExceeded(req EgressRequest, taken, attempt, share int, now time.Time) *ErrExceeded {
	return &ErrExceeded{
		Source:    req.Source,
		Identity:  req.Identity,
		JobID:     req.JobID,
		Kind:      KindJobShare,
		Window:    WindowUTCDay,
		Until:     nextUTCMidnight(now),
		Committed: taken,
		Attempt:   float64(attempt),
		Limit:     float64(share),
	}
}

// Qualify all job references: an unexpected table in the shared database
// must never receive a job ID, even if the local attachment is lost.
func (m *Manager) shareTable() string {
	if m.sharedDigest != "" {
		return "local.job_credit_share"
	}
	return "main.job_credit_share"
}

func (m *Manager) jobShareTaken(ctx context.Context, tx *sql.Tx, jobID, source, day string) (int, error) {
	var taken int
	err := tx.QueryRowContext(ctx,
		`SELECT credits_committed FROM `+m.shareTable()+`
		 WHERE job_id = ? AND source = ? AND utc_day = ?`, jobID, source, day).Scan(&taken)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return taken, err
}

// chargeJobShare increments the job's monotone counter for the day. There is no
// reset path by design: the only legitimate reset is a human resubmitting the
// work, which produces a different job id.
func (m *Manager) chargeJobShare(ctx context.Context, tx *sql.Tx, jobID, source, day string, credits int) error {
	_, err := tx.ExecContext(ctx,
		//nolint:gosec // G202: shareTable returns one of two literals.
		`INSERT INTO `+m.shareTable()+` (job_id, source, utc_day, credits_committed)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(job_id, source, utc_day)
		 DO UPDATE SET credits_committed = credits_committed + excluded.credits_committed`,
		jobID, source, day, credits)
	return err
}

// otherWorkWaiting asks the injected probe whether anything else wants this
// source. A missing or failing probe answers false: the share must never refuse
// work because the signal that would justify refusing it could not be read.
func (m *Manager) otherWorkWaiting(ctx context.Context, exceptJobID string) bool {
	if m.contention == nil {
		return false
	}
	waiting, err := m.contention(ctx, exceptJobID)
	if err != nil {
		return false
	}
	return waiting
}

func (m *Manager) readFuseRow(ctx context.Context, tx *sql.Tx, source, day string) (fuseRow, error) {
	var row fuseRow
	err := tx.QueryRowContext(ctx, `SELECT credits_committed, denominator
		FROM source_credit_fuse WHERE source = ? AND utc_day = ?`, source, day).
		Scan(&row.committed, &row.denominator)
	if errors.Is(err, sql.ErrNoRows) {
		return fuseRow{}, nil
	}
	return row, err
}

func (m *Manager) checkEgressGates(ctx context.Context, tx *sql.Tx, req EgressRequest, now time.Time) error {
	if until := m.latchedQuotaUntil(req.Source, req.Identity); until != nil {
		return &ErrDeferred{Source: req.Source, Identity: req.Identity, Until: *until, Quota: true}
	}

	if until := m.latchedRetryUntil(req.Source, req.Identity); until != nil {
		return &ErrDeferred{Source: req.Source, Identity: req.Identity, Until: *until}
	}
	if err := m.checkNextAllowed(ctx, tx, req.Source, req.Source, req.Identity, now, false); err != nil {
		return err
	}
	if err := m.checkNextAllowed(ctx, tx, req.Source, PacingSourceName(req.Source), pacingIdentity(), now, false); err != nil {
		return err
	}
	if err := m.checkNextAllowed(ctx, tx, req.Source, QuotaSourceName(req.Source), req.Identity, now, true); err != nil {
		return err
	}
	return nil
}

func (m *Manager) checkNextAllowed(ctx context.Context, tx *sql.Tx, displaySource, rowSource, identity string, now time.Time, quota bool) error {
	var next sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT next_allowed_at FROM source_budgets
		WHERE source = ? AND identity = ?`, rowSource, identity).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !next.Valid || next.String == "" {
		return nil
	}
	gate, err := time.Parse(time.RFC3339Nano, next.String)
	if err != nil {
		return fmt.Errorf("source %s (%s) has invalid next_allowed_at: %w", rowSource, identity, err)
	}
	gate = clampGate(gate, now)
	if gate.After(now) {
		return &ErrDeferred{Source: displaySource, Identity: identity, Until: gate, Quota: quota}
	}
	return nil
}

// RefundEgress credits back a CommitEgress whose request provably never reached
// the provider (a dial, DNS or TLS-handshake failure). The provider counted
// nothing, so the day's allowance must not shrink: a run of such failures could
// otherwise exhaust the cold-start cap before any response taught the fuse the
// real allowance, closing the source until 00:00 UTC. The refund never lowers
// the counter below the provider's own credits-used seed, and never below zero.
// It credits the UTC day recorded in req.Receipt by the CommitEgress that
// charged it, never the current day, so a refund after midnight cannot remove
// credits another request spent. Without a receipt there is no known debit to
// reverse, and nothing is refunded.
func (m *Manager) RefundEgress(ctx context.Context, req EgressRequest) error {
	if req.Source == "" || req.Credits < 1 || req.Receipt == nil || req.Receipt.Day == "" {
		return nil
	}
	day := req.Receipt.Day
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if m.sharedDigest != "" {
		if _, err := tx.ExecContext(ctx, refundRequest, req.Source, req.Identity, day); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE source_credit_fuse
		SET credits_committed = MAX(credits_committed - ?, COALESCE(credits_used_seed, 0), 0)
		WHERE source = ? AND utc_day = ?`, req.Credits, req.Source, day); err != nil {
		return err
	}
	if req.JobID != "" {
		//nolint:gosec // G202: shareTable returns one of two literals.
		if _, err := tx.ExecContext(ctx, `UPDATE `+m.shareTable()+`
			SET credits_committed = MAX(credits_committed - ?, 0)
			WHERE job_id = ? AND source = ? AND utc_day = ?`, req.Credits, req.JobID, req.Source, day); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (m *Manager) debitCredits(ctx context.Context, tx *sql.Tx, source, day string, credits, limit int, unmetered bool) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO source_credit_fuse (source, utc_day) VALUES (?, ?)`, source, day); err != nil {
		return 0, err
	}
	if unmetered {
		res, err := tx.ExecContext(ctx, `UPDATE source_credit_fuse
			SET credits_committed = credits_committed + ?
			WHERE source = ? AND utc_day = ? AND drift_closed_at IS NULL`,
			credits, source, day)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	res, err := tx.ExecContext(ctx, `UPDATE source_credit_fuse
		SET credits_committed = credits_committed + ?
		WHERE source = ? AND utc_day = ?
		  AND drift_closed_at IS NULL
		  AND credits_committed + ? <= ?`,
		credits, source, day, credits, limit)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ObserveLimit records a provider-reported daily limit for the day's basis.
// Monotone: it may lower the captured denominator, never raise it, and only the
// configured primary identity establishes it.
func (m *Manager) ObserveLimit(ctx context.Context, source, identity string, limit int, primary bool) error {
	if !primary || source == "" || limit < 1 {
		return nil
	}
	day := utcDay(m.now())
	_, err := m.db.ExecContext(ctx, `INSERT INTO source_credit_fuse (source, utc_day, denominator)
		VALUES (?, ?, ?)
		ON CONFLICT(source, utc_day) DO UPDATE SET denominator = CASE
			WHEN denominator IS NULL THEN excluded.denominator
			WHEN excluded.denominator < denominator THEN excluded.denominator
			ELSE denominator
		END`, source, day, limit)
	return err
}

// ObserveCreditsUsed seeds the day's counter from the provider's credits-used
// header on first observation.
func (m *Manager) ObserveCreditsUsed(ctx context.Context, source string, used int) error {
	if source == "" || used < 0 {
		return nil
	}
	day := utcDay(m.now())
	_, err := m.db.ExecContext(ctx, `INSERT INTO source_credit_fuse (source, utc_day, credits_committed, credits_used_seed)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(source, utc_day) DO UPDATE SET
			credits_used_seed = COALESCE(source_credit_fuse.credits_used_seed, excluded.credits_used_seed),
			credits_committed = MAX(source_credit_fuse.credits_committed, excluded.credits_used_seed)`,
		source, day, used, used)
	return err
}

// ObservePrepaidRemaining records prepaid balance; egress closes when it falls
// below the first value observed for the day.
func (m *Manager) ObservePrepaidRemaining(ctx context.Context, source string, remainingUSD float64) error {
	if source == "" || math.IsNaN(remainingUSD) || math.IsInf(remainingUSD, 0) {
		return nil
	}
	day := utcDay(m.now())
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO source_credit_fuse (source, utc_day, prepaid_baseline_usd)
		VALUES (?, ?, ?)
		ON CONFLICT(source, utc_day) DO UPDATE SET
			prepaid_baseline_usd = COALESCE(prepaid_baseline_usd, excluded.prepaid_baseline_usd)`,
		source, day, remainingUSD); err != nil {
		return err
	}
	var baseline sql.NullFloat64
	if err := tx.QueryRowContext(ctx, `SELECT prepaid_baseline_usd FROM source_credit_fuse
		WHERE source = ? AND utc_day = ?`, source, day).Scan(&baseline); err != nil {
		return err
	}
	if baseline.Valid && remainingUSD < baseline.Float64-1e-12 {
		reason := "prepaid balance below starting observation"
		m.setDriftLatch(source, reason)
		if _, err := tx.ExecContext(ctx, `UPDATE source_credit_fuse SET drift_closed_at = ?, drift_reason = ?
			WHERE source = ? AND utc_day = ? AND drift_closed_at IS NULL`,
			store.FormatTime(m.now()), reason, source, day); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DriftClose durably closes all egress for a source with no timed reopen.
func (m *Manager) DriftClose(ctx context.Context, source, reason string) error {
	if source == "" {
		return errors.New("source name is required")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "pricing drift"
	}
	m.setDriftLatch(source, reason)
	day := utcDay(m.now())
	_, err := m.db.ExecContext(ctx, `INSERT INTO source_credit_fuse (source, utc_day, drift_closed_at, drift_reason)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(source, utc_day) DO UPDATE SET
			drift_closed_at = COALESCE(drift_closed_at, excluded.drift_closed_at),
			drift_reason = COALESCE(drift_reason, excluded.drift_reason)`,
		source, day, store.FormatTime(m.now()), reason)
	return err
}

// AcknowledgeClosure ends a sticky closure (ADR-0024 §8), which has no timed
// reopen: only this explicit operator acknowledgement does. It clears the
// closure on every UTC day row, because DriftClose and the prepaid observation
// record it on the day's row but stickyClosure reads it from any day, and it
// clears this Manager's in-process latch. cleared reports whether the source
// was closed, durably or only in memory.
//
// The prepaid baseline of each cleared row is dropped with it. That baseline is
// the "starting observation" a later balance is compared against, so keeping it
// would close the source again at the next observation made the same UTC day.
// Dropping it makes the next observed balance the new baseline, which is the
// new schedule the operator acknowledged.
//
// The caller owns the audit trail: nothing durable records who acknowledged.
func (m *Manager) AcknowledgeClosure(ctx context.Context, source string) (cleared bool, err error) {
	if source == "" {
		return false, errors.New("source name is required")
	}
	if !slices.Contains(config.SourceNames(), source) {
		return false, fmt.Errorf("unknown source %q", source)
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE source_credit_fuse
		SET drift_closed_at = NULL, drift_reason = NULL, prepaid_baseline_usd = NULL
		WHERE source = ? AND drift_closed_at IS NOT NULL`, source)
	if err != nil {
		return false, err
	}
	// A closure whose durable write failed lives only in the latch; the row
	// that holds the baseline it compared against is still open, so the UPDATE
	// above skipped it. Drop that baseline too or the next observation of the
	// same balance would close the source again.
	if latched, _ := m.driftLatched(source); latched {
		if _, err := tx.ExecContext(ctx, `UPDATE source_credit_fuse
			SET prepaid_baseline_usd = NULL WHERE source = ?`, source); err != nil {
			return false, err
		}
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	// After the commit: a failed transaction must leave the in-process latch
	// closed, matching the closure that is still durable.
	return m.clearDriftLatch(source) || rows > 0, nil
}

// EgressTestDisableGates turns off CommitEgress gate checks for mutation tests
// in other packages.
func EgressTestDisableGates(t interface{ Cleanup(func()) }) {
	old := egressTestHooks.enforceEgressGates
	egressTestHooks.enforceEgressGates = false
	t.Cleanup(func() { egressTestHooks.enforceEgressGates = old })
}
