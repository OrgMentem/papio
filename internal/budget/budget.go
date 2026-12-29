// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package budget gates source calls with an in-memory token bucket plus a
// durable monthly spend/retry window keyed by (source, quota identity). The
// database is authoritative across daemon restarts. Ordinary installs keep
// tokens in process; isolated runs with a shared ledger also persist tokens.
package budget

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"papio/internal/config"
	"papio/internal/store"
)

// ErrExceeded is the single typed local-budget refusal. It carries the unit, the
// window and the reset that actually applies, so a caller can park truthfully.
type ErrExceeded struct {
	Source   string
	Identity string
	Kind     BudgetKind
	Window   Window
	Until    time.Time // zero when Window is WindowSticky: no timed reopen

	// Legacy monthly-USD fields retained for Error() and existing diagnostics.
	Spent   float64
	Limit   float64
	Attempt float64

	// Credit fuse diagnostics (KindCredits, KindJobShare). For KindJobShare
	// these describe the JOB's own consumption and its share of the day, not
	// the source-wide figures — a per-job refusal that printed source-wide
	// numbers would be a false authority in the one place an operator looks
	// to understand why their paper stopped.
	Committed int
	JobID     string
}

func (e *ErrExceeded) Error() string {
	switch e.Kind {
	case KindCredits:
		if e.Window == WindowSticky {
			return fmt.Sprintf("source %s (%s) egress closed: %s budget", e.Source, e.Identity, e.Window)
		}
		until := "next UTC day"
		if !e.Until.IsZero() {
			until = e.Until.UTC().Format(time.RFC3339)
		}
		return fmt.Sprintf("source %s (%s) daily credit budget exceeded: committed %d + request %d > limit %d; until %s",
			e.Source, e.Identity, e.Committed, int(e.Attempt), int(e.Limit), until)
	case KindJobShare:
		until := "next UTC day"
		if !e.Until.IsZero() {
			until = e.Until.UTC().Format(time.RFC3339)
		}
		return fmt.Sprintf("job %s has used its share of today's %s allowance: committed %d + request %d > share %d; other work is waiting; until %s",
			e.JobID, e.Source, e.Committed, int(e.Attempt), int(e.Limit), until)
	default:
		until := e.Until.UTC().Format(time.RFC3339)
		if e.Until.IsZero() {
			until = nextUTCMonth(time.Now().UTC()).Format(time.RFC3339)
		}
		return fmt.Sprintf("source %s (%s) monthly budget exceeded: spent $%.2f + request $%.2f > limit $%.2f; until %s",
			e.Source, e.Identity, e.Spent, e.Attempt, e.Limit, until)
	}
}

type jobIDKey struct{}

// WithJobID attributes every egress commit made under ctx to a job. The
// attribution rides the context because the commit happens at the wire, inside
// an HTTP client wrapper several layers below any code that knows what work is
// being done — the alternative is a job id parameter threaded through every
// resolver, enricher and discovery signature for the benefit of one accounting
// row.
func WithJobID(ctx context.Context, jobID string) context.Context {
	if jobID == "" {
		return ctx
	}
	return context.WithValue(ctx, jobIDKey{}, jobID)
}

// JobIDFrom reports the job an egress commit belongs to. An empty result means
// the caller did not attribute the request, and fair-share accounting is
// skipped rather than charged to a guess.
func JobIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(jobIDKey{}).(string)
	return id
}

// MaxInlineWait bounds how long Acquire will block a caller on the durable
// next_allowed_at gate. A source gate is set from a server Retry-After, and
// providers routinely express a *daily quota reset* that way — OpenAlex
// answers an exhausted daily quota with a Retry-After pointing at the next UTC
// midnight, up to 24 hours out. Sleeping that out in the caller parks an
// acquisition worker for the whole window while its scheduler heartbeat keeps
// renewing the job lease, so the claim never expires and the row can never be
// reclaimed: three workers on three gated jobs froze a 309-job cohort for a
// day. Anything past this bound is the job scheduler's problem, not the
// caller's; short blips are still absorbed inline so a two-second Retry-After
// does not burn a resolver out of the chain.
const MaxInlineWait = 5 * time.Second

// ErrDeferred means the source could not be called now. The caller must skip
// the source and park its work rather than wait.
//
// Two very different facts share this type, and Advisory separates them.
// A durable deferral is a real gate persisted in next_allowed_at — a server
// Retry-After, routinely a daily quota reset up to 24 hours out — and Until
// is authoritative: nothing this process does will open that source sooner.
// An advisory deferral is this process's own token bucket refusing a request
// it did not make; Until is at most MaxInlineWait away, is never persisted,
// and any other caller may take the token first. Scheduling work against an
// advisory Until wakes a job seconds later to re-run every source and learn
// nothing, so a caller that parks durable work MUST NOT treat the two alike.
type ErrDeferred struct {
	Source string
	// Identity is the account the deferred call was made under. A durable
	// gate is stored against that account's row; a token-bucket deferral is
	// source-wide and merely reports who it turned away.
	Identity string
	Until    time.Time
	// Advisory marks a process-local token-bucket backoff rather than a
	// durable source gate.
	Advisory bool
	// Quota marks a refusal by the provider's OWN reported daily budget for
	// this identity (the source+"_quota" row a sourcegate.Observer writes),
	// rather than by papio's local pacing or an ordinary 429 gate. The
	// distinction is load-bearing for AcquireAny: an identity whose provider
	// quota is spent has a *different* identity worth trying, while an
	// ordinary gate means this source is unavailable no matter who asks.
	// Without the discriminator, AcquireAny can only make that call from its
	// own pre-check, and any floor landing between that check and egress
	// silently destroys the fallback it exists to provide.
	Quota bool
}

func (e *ErrDeferred) Error() string {
	return fmt.Sprintf("source %s (%s) is deferred until %s", e.Source, e.Identity, e.Until.UTC().Format(time.RFC3339))
}

// Snapshot is safe diagnostic state; it never contains credentials. Identity
// is a non-secret fingerprint of the credential the counters were earned
// under, never the credential itself.
type Snapshot struct {
	Source           string     `json:"source"`
	Identity         string     `json:"identity"`
	WindowStart      string     `json:"window_start"`
	RequestsInWindow int        `json:"requests_in_window"`
	SpentUSD         float64    `json:"spent_usd"`
	NextAllowedAt    *time.Time `json:"next_allowed_at,omitempty"`
}

// Manager coordinates source gates for one daemon process.
type Manager struct {
	db           *sql.DB
	sharedDigest string
	sendFailures string

	mu sync.Mutex
	// limiters is keyed by source name alone, deliberately unlike the durable
	// rows which are keyed by (source, identity). A token bucket is politeness
	// toward a host, and that does not double because the operator happens to
	// hold two credentials for it; the durable row tracks a provider quota,
	// which the provider does meter per credential.
	limiters map[string]*tokenBucket
	now      func() time.Time

	creditPolicy func(source string) CreditPolicy
	contention   ContentionProbe

	latchMu      sync.Mutex
	quotaLatches map[string]quotaLatch
	retryLatches map[string]quotaLatch
	driftLatches map[string]driftLatch
}

type tokenBucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

// Option configures a Manager at construction.
type Option func(*Manager)

// WithNow overrides the manager's clock; pair it with the same fake clock
// driving Service.Now in tests that advance time across passes.
func WithNow(now func() time.Time) Option { return func(m *Manager) { m.now = now } }

// New binds a manager to the papio store.
func New(s *store.Store, opts ...Option) *Manager {
	m := &Manager{db: s.DB(), limiters: make(map[string]*tokenBucket), now: time.Now}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// identityFor names the provider account a call is made under. A provider
// meters by credential, not by source name: measured on one machine in the
// same second, OpenAlex anonymous read remaining 0 while the same source with
// an API key read 8792. Two budgets, so two rows.
//
// The fingerprint is a truncated SHA-256 of the credential and never the
// credential itself, because it is written to the database and read back in
// diagnostics. Sixty-four bits is far past collision range for the handful of
// credentials one machine holds, and short enough to read in a log line.
//
// The hash is deliberately unsalted, which is safe only because every
// credential papio accepts today is a high-entropy provider token: a bare
// 64-bit digest of a *guessable* string is reversible by dictionary, and this
// value is persisted and printed. A source whose "api_key" is low-entropy —
// an email, a username, an institution id — would need a per-install salt
// before it could be fingerprinted here.
//
// TrimSpace is not cosmetic: every client trims before deciding whether to
// send the credential, so trimming here is what keeps a whitespace-only key
// metered as the anonymous traffic it actually is.
func identityFor(policy config.Source) string {
	if policy.HasClientCredentials() {
		// OpenAIRE exchanges this pair before considering its legacy token.
		// Keep its authenticated account separate from anonymous deferrals and
		// other pairs, independent of where the credential was stored. JSON
		// preserves field boundaries; both fields follow the client's trimming.
		pair, _ := json.Marshal([2]string{strings.TrimSpace(policy.ClientID), strings.TrimSpace(policy.ClientSecret)})
		sum := sha256.Sum256(append([]byte("openaire-client\x00"), pair...))
		return "client-" + hex.EncodeToString(sum[:8])
	}
	key := strings.TrimSpace(policy.APIKey)
	if key == "" {
		return "anonymous"
	}
	sum := sha256.Sum256([]byte(key))
	return "key-" + hex.EncodeToString(sum[:8])
}

// IdentityFor names the provider account a call is made under. Wire-level
// egress authority uses this on the outgoing credential, not construction-time
// policy defaults.
func IdentityFor(policy config.Source) string {
	return identityFor(policy)
}

// Acquire waits for Retry-After and the in-memory token bucket, then atomically
// reserves one request and estimatedCost in the current UTC calendar month.
// A source with MaxCostUSD == 0 is unmetered monetarily; rate <= 0 is unthrottled.
// A durable gate further out than MaxInlineWait returns *ErrDeferred instead of
// blocking, so the caller can release its worker and park the work.
func (m *Manager) Acquire(ctx context.Context, source string, policy config.Source, estimatedCost float64) error {
	if source == "" {
		return errors.New("source name is required")
	}
	if estimatedCost < 0 || math.IsNaN(estimatedCost) || math.IsInf(estimatedCost, 0) {
		return fmt.Errorf("invalid estimated cost %.4f", estimatedCost)
	}
	if !policy.Enabled {
		return fmt.Errorf("source %s is disabled", source)
	}
	identity := identityFor(policy)

	// The provider's own daily-quota floor binds HERE, not only in AcquireAny.
	// sourcegate.Observer writes that signal under source+"_quota" for whichever
	// credential served the request, and every OpenAlex client in the tree is
	// wrapped in that observer — but discovery, DOI-only enrichment, watch
	// digests and MCP reach the provider through sourcegate.Client, which
	// admits with this single-policy Acquire. Checking the floor only in
	// AcquireAny therefore honoured it for acquisition and ignored it for
	// exactly the independent callers sourcegate exists to account for: the
	// observer would write "keyed is spent", acquisition would fall back to the
	// keyless identity, and discovery would keep sending keyed until some
	// ordinary 429 happened to establish a different gate.
	//
	// A fixed-policy caller has no alternative identity to try, so a gated
	// quota is a deferral rather than a fallback: it fails closed until the
	// provider's own reset. AcquireAny keeps its own pre-check, which is what
	// lets it distinguish "this identity is spent, try the next" from an
	// ordinary refusal.
	if until, err := m.quotaGate(ctx, source, policy); err != nil {
		return err
	} else if until != nil {
		return &ErrDeferred{Source: source, Identity: identity, Until: *until, Quota: true}
	}

	// One deadline for the whole loop: a gate that keeps being pushed out
	// while we sleep must not extend the wait past a single MaxInlineWait.
	deadline := m.now().UTC().Add(MaxInlineWait)
	for {
		snap, err := m.Snapshot(ctx, source, policy)
		if err != nil {
			return err
		}
		now := m.now().UTC()
		if local := m.latchedRetryUntil(source, identity); local != nil && (snap.NextAllowedAt == nil || local.After(*snap.NextAllowedAt)) {
			snap.NextAllowedAt = local
		}
		if snap.NextAllowedAt == nil || !snap.NextAllowedAt.After(now) {
			break
		}
		if snap.NextAllowedAt.After(deadline) {
			return &ErrDeferred{Source: source, Identity: identity, Until: *snap.NextAllowedAt}
		}
		if err := sleepContext(ctx, snap.NextAllowedAt.Sub(now)); err != nil {
			return err
		}
	}
	if m.sharedDigest != "" {
		// The shared bucket spends its token in the reservation transaction.
		// A concurrent daemon can win a refill, so retry only inside this deadline.
		for {
			err := m.reservePolicy(ctx, source, identity, policy, estimatedCost)
			var deferred *ErrDeferred
			if !errors.As(err, &deferred) || !deferred.Advisory || deferred.Until.After(deadline) {
				return err
			}
			if err := sleepContext(ctx, deferred.Until.Sub(m.now())); err != nil {
				return err
			}
		}
	}
	if err := m.takeToken(ctx, source, identity, policy.RatePerSec, policy.Burst, deadline); err != nil {
		return err
	}
	if err := m.reserve(ctx, source, identity, policy.MaxCostUSD, estimatedCost); err != nil {
		// The token was spent for a request that never left the machine. Hand
		// it back so a refused admission does not drain the rate limiter.
		m.refundToken(policy.RatePerSec, policy.Burst, source)
		return err
	}
	return nil
}

// AcquireAny admits the first policy, in order, whose own provider-reported
// daily quota is not exhausted. The quota check runs BEFORE the ordinary
// per-source Acquire for every policy, including the last: a policy whose own
// quota is gated is never given a real admission attempt, so it can neither
// spend a real request proving what its own header already said, nor silently
// accept an ordinary rate/retry state that has nothing to do with quota.
//
// An ordinary (non-quota) Acquire failure on the policy actually attempted —
// advisory (this process's own token bucket) or a durable retry/backoff gate
// under the bare source name — is returned as-is and NEVER advances to the
// next policy: only the identity's own reported quota exhaustion authorizes a
// credential switch.
//
// For the last policy, a quota-gated identity has nowhere left to fall back
// to: rather than spend a real request against an identity whose own quota
// signal already says no, a synthetic *ErrDeferred naming that identity's
// quota-reopen instant is returned.
//
// The pre-check is an ORDERING device, not the authority. The authority is
// inside Acquire, which re-reads the floor itself and — in reserve — inside the
// transaction that commits the debit. So a floor landing between the pre-check
// and egress does stop the request. That correctness fix silently destroyed
// the fallback, which is why the refusal is typed: Acquire returned its own
// quota deferral, AcquireAny could not tell it apart from an ordinary gate,
// and parked instead of trying the keyless identity that was sitting there
// unspent. A quota refusal from the attempted policy therefore advances
// exactly as the pre-check would have, and only the last identity parks.
// acquireAnyAfterPreCheck runs between AcquireAny's quota pre-check and its
// Acquire attempt. Tests set it to commit a quota floor in that window, so the
// post-pre-check fallback arm is exercised deterministically instead of via a
// goroutine race. Nil in production.
var acquireAnyAfterPreCheck func(ctx context.Context, source string, policy config.Source)

func (m *Manager) AcquireAny(ctx context.Context, source string, policies []config.Source, estimatedCost float64) (config.Source, error) {
	if len(policies) == 0 {
		return config.Source{}, errors.New("no policies supplied")
	}
	last := len(policies) - 1
	for i, policy := range policies {
		until, err := m.quotaGate(ctx, source, policy)
		if err != nil {
			// Fail closed on the read itself: an unverifiable quota signal
			// authorizes neither continuing to spend this identity nor
			// switching credentials on unverified grounds.
			return config.Source{}, err
		}
		if until != nil {
			if i < last {
				// Advancing here steps over this identity's OWN rows only, and
				// that is correct: both the spent quota and any 429 recorded
				// against it are statements about this credential. A source-wide
				// pacing gate - a rate limit, which belongs to the provider and
				// this machine's egress IP - is enforced by reserve inside the
				// committing transaction, for every identity, which is the only
				// place that closes the window between a check and egress.
				//
				// An earlier version consulted the skipped identity's ordinary
				// row here instead, and that was wrong twice over: those rows
				// also carry exhausted-allowance 429s with Retry-After at the
				// next UTC midnight, so it re-created b9af0e5's fault from the
				// other side - the keyless tier left unspent exactly when it was
				// the only tier left - and a pre-check cannot be the authority
				// anyway. Removing it left no test failing but the pacing
				// regression still passing, which is the evidence it was a
				// second authority rather than a guard.
				continue
			}
			return policy, &ErrDeferred{Source: source, Identity: identityFor(policy), Until: *until, Quota: true}
		}
		if acquireAnyAfterPreCheck != nil {
			acquireAnyAfterPreCheck(ctx, source, policy)
		}
		err = m.Acquire(ctx, source, policy, estimatedCost)
		var deferred *ErrDeferred
		if i < last && errors.As(err, &deferred) && deferred.Quota {
			// The floor landed after the pre-check. Same disposition as the
			// pre-check: this identity is spent, the next one may not be. No
			// request left the machine, so nothing is double-charged.
			continue
		}
		return policy, err
	}
	return config.Source{}, errors.New("acquireany: unreachable, all policies skipped")
}

// QuotaSourceName is the source-budget row that holds a provider's OWN reported
// daily-budget floor for an identity, as distinct from the row holding papio's
// local pacing and ordinary 429 gates for the same source. It is a wire-level
// key shared by the writer (sourcegate.Observer, which owns the headers) and
// three readers here, so it lives in one place: two packages agreeing on a
// string literal is a silent-no-op waiting to happen, and a floor that is
// written under a name nobody reads fails open.
func QuotaSourceName(source string) string { return source + "_quota" }

// PacingSourceName is the row holding a source-wide pacing gate: a refusal that
// belongs to the provider and this machine's egress IP rather than to any one
// credential, so every identity of the source is bound by it. Stored under a
// distinct source name with an empty identity, for the same reason the quota
// floor is: the columns cannot express two scopes on one row.
func PacingSourceName(source string) string { return source + "_pacing" }

// DeferSourceWide records a pacing gate that binds every identity of source.
// Callers must use it ONLY for a refusal they can attribute to the provider or
// the egress IP - a true rate limit - never for an exhausted allowance, which
// belongs to the credential that spent it and must leave the other identities
// usable.
func (m *Manager) DeferSourceWide(ctx context.Context, source string, until time.Time) error {
	return m.Defer(ctx, PacingSourceName(source), config.Source{Enabled: true}, until)
}

// quotaGate reports whether this credential's provider-reported daily quota is
// currently exhausted for admission purposes. The signal is the durable
// "<source>_quota" row sourcegate.Observer writes from the provider's headers,
// OR the same fact held process-locally when that write failed — the latch must
// bind admission exactly as the row would, or a failed persistence strands the
// keyed identity while the keyless tier sits unused. nil, nil means not gated.
// This is scoped to one identity only; source-wide pacing stays on the pacing
// row enforced inside reserve / CommitEgress.
func (m *Manager) quotaGate(ctx context.Context, source string, policy config.Source) (*time.Time, error) {
	identity := identityFor(policy)
	if until := m.latchedQuotaUntil(source, identity); until != nil {
		return until, nil
	}
	snap, err := m.Snapshot(ctx, QuotaSourceName(source), policy)
	if err != nil {
		return nil, err
	}
	if snap.NextAllowedAt != nil && snap.NextAllowedAt.After(m.now().UTC()) {
		return snap.NextAllowedAt, nil
	}
	return nil, nil
}

// pacingIdentity names the row DeferSourceWide writes: one shared row per
// source, derived from the same identityFor the writer goes through so the two
// can never drift. They did drift once - the reader queried identity = ” while
// identityFor spells a keyless identity "anonymous" - and the commit-time check
// silently matched nothing while the pre-check matched.
func pacingIdentity() string { return identityFor(config.Source{}) }

// takeToken spends one token, waiting for the bucket to refill. Like the gate
// loop in Acquire it is bounded by MaxInlineWait, and for the same reason: the
// caller is usually a leased acquisition worker, and a slow refill would hold
// its claim while the heartbeat renews the lease. Contention makes the bound
// necessary rather than decorative — a waiter can lose each refilled token to
// another goroutine and never converge on its own.
func (m *Manager) takeToken(ctx context.Context, source, identity string, rate float64, burst int, deadline time.Time) error {
	if rate <= 0 {
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	m.mu.Lock()
	b := m.limiters[source]
	if b == nil || b.rate != rate || b.burst != float64(burst) {
		b = &tokenBucket{rate: rate, burst: float64(burst), tokens: float64(burst), last: m.now()}
		m.limiters[source] = b
	}
	m.mu.Unlock()

	// The durable gate and the bucket share one inline wait allowance.
	for {
		b.mu.Lock()
		now := m.now()
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(b.burst, b.tokens+elapsed*b.rate)
			b.last = now
		}
		if b.tokens >= 1 {
			b.tokens--
			b.mu.Unlock()
			return nil
		}
		// float64 nanoseconds overflow int64 at very low rates, which converted
		// to a non-positive Duration and turned this into a busy spin.
		seconds := (1 - b.tokens) / b.rate
		wait := MaxInlineWait
		if seconds < MaxInlineWait.Seconds() {
			wait = time.Duration(math.Ceil(seconds * float64(time.Second)))
		}
		b.mu.Unlock()
		if next := now.Add(wait); seconds > MaxInlineWait.Seconds() || next.After(deadline) {
			// Same verdict as a durable gate from the caller's side: this source
			// cannot serve you now, release the worker and park. Deliberately
			// never persisted through Defer — a token is process-local and
			// advisory, and another caller may take it first — and reported as
			// Advisory so the scheduler does not schedule a durable wake on it.
			return &ErrDeferred{Source: source, Identity: identity, Until: next.UTC(), Advisory: true}
		}
		if err := sleepContext(ctx, wait); err != nil {
			return err
		}
	}
}

// refundToken hands back a token takeToken spent for a reservation reserve
// then refused. The bucket is process-local and advisory, so the refund is
// capped at burst and never fails: losing it only costs availability.
func (m *Manager) refundToken(rate float64, burst int, source string) {
	if rate <= 0 {
		return
	}
	if burst < 1 {
		burst = 1
	}
	m.mu.Lock()
	b := m.limiters[source]
	m.mu.Unlock()
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rate != rate || b.burst != float64(burst) {
		return
	}
	if b.tokens < b.burst {
		b.tokens++
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
	}
}

func (m *Manager) reserve(ctx context.Context, source, identity string, limit, cost float64) error {
	return m.reservePolicy(ctx, source, identity, config.Source{MaxCostUSD: limit}, cost)
}

func (m *Manager) reservePolicy(ctx context.Context, source, identity string, policy config.Source, cost float64) error {
	limit := policy.MaxCostUSD
	if err := m.repairSkewedGates(ctx, source); err != nil {
		return err
	}

	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// A shared writer may have held the lock through rollover. Never reset
	// the new month's counters to the month in which we started waiting.
	now := m.now().UTC()
	month := now.Format("2006-01")
	if _, err := tx.ExecContext(ctx, `INSERT INTO source_budgets(source, identity, window_start) VALUES(?, ?, ?)
		ON CONFLICT(source, identity) DO NOTHING`, source, identity, month); err != nil {
		return err
	}
	var window string
	var requests int
	var spent float64
	var next sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(window_start,''), requests_in_window, spent_usd, next_allowed_at
		FROM source_budgets WHERE source = ? AND identity = ?`, source, identity).Scan(&window, &requests, &spent, &next); err != nil {
		return err
	}
	// Acquire's pre-loop Snapshot check is NOT sufficient on its own: after it
	// passes, Acquire still calls takeToken, which can itself sleep for up to
	// MaxInlineWait waiting on the in-memory bucket to refill. A concurrent
	// worker's Defer — fed by another goroutine's 429 handling in app.go or
	// retraction.go — can persist a fresh next_allowed_at at any point during
	// that sleep. Without re-reading the gate here, this worker would open a
	// transaction that only ever CLEARS an already-expired gate and never
	// refuses on a live one, so its reservation commits and the request goes
	// out against a gate another caller just set. Both are read here, in the
	// transaction that mutates the counters, so check and write are atomic
	// with respect to a racing Defer.
	if next.Valid && next.String != "" {
		gate, err := time.Parse(time.RFC3339Nano, next.String)
		if err != nil {
			return fmt.Errorf("source %s (%s) has invalid next_allowed_at: %w", source, identity, err)
		}
		gate = clampGate(gate, now)
		if gate.After(now) {
			return &ErrDeferred{Source: source, Identity: identity, Until: gate}
		}
	}
	// A SHARED pacing gate binds every identity of this source, and must be
	// re-read here for the same atomicity reason. Scope is why it is a separate
	// row rather than a scan of this source's ordinary rows: a 429 carrying a
	// Retry-After at the next UTC midnight is a statement about one credential's
	// exhausted allowance, and blanket-blocking every identity on it is a fault
	// this package already had - an anonymous midnight 429 parked 95 jobs whose
	// keyed budget was untouched (b9af0e5), and the anonymous fallback exists
	// precisely to be usable then. A true rate limit is instead a property of
	// the provider and the egress IP, so it is recorded through DeferSourceWide
	// and refuses here regardless of which credential arrived. Only a caller
	// that can tell those two 429s apart may write this row; classifying them
	// belongs to the refusal taxonomy in item 1+2, not to a duration heuristic.
	var pacing sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT next_allowed_at FROM source_budgets
		WHERE source = ? AND identity = ?`, PacingSourceName(source), pacingIdentity()).Scan(&pacing); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if pacing.Valid && pacing.String != "" {
		gate, err := time.Parse(time.RFC3339Nano, pacing.String)
		if err != nil {
			// Fail closed: an unreadable pacing gate is not an absent one.
			return fmt.Errorf("source %s has invalid pacing next_allowed_at: %w", source, err)
		}
		gate = clampGate(gate, now)
		if gate.After(now) {
			return &ErrDeferred{Source: source, Identity: identity, Until: gate}
		}
	}
	// The same argument applies to the PROVIDER's floor, and it was missed. The
	// floor stays scoped to THIS identity, unlike the ordinary gate above: a
	// spent daily allowance really is a fact about one credential, and treating
	// it source-wide would delete the anonymous fallback the plan requires.
	// A worker that cleared Acquire's quotaGate pre-check can then sleep in
	// the gate loop or takeToken for up to MaxInlineWait, during which another
	// goroutine's response headers commit the quota row. That worker has not
	// reached the transport at all — it is waiting locally — so admitting it
	// is not "a request already in flight", it is a new request sent against a
	// floor papio had already durably recorded. Both authorities must be read
	// in the transaction that mutates the counters, or the floor binds only
	// for callers who happened not to wait.
	var quotaNext sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT next_allowed_at FROM source_budgets
		WHERE source = ? AND identity = ?`, QuotaSourceName(source), identity).Scan(&quotaNext); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if quotaNext.Valid && quotaNext.String != "" {
		gate, err := time.Parse(time.RFC3339Nano, quotaNext.String)
		if err != nil {
			// Fail closed: an unparseable floor is not an absent one.
			return fmt.Errorf("source %s (%s) has invalid quota next_allowed_at: %w", source, identity, err)
		}
		gate = clampGate(gate, now)
		if gate.After(now) {
			return &ErrDeferred{Source: source, Identity: identity, Until: gate, Quota: true}
		}
	}
	if until := m.latchedRetryUntil(source, identity); until != nil {
		return &ErrDeferred{Source: source, Identity: identity, Until: *until}
	}
	if window != month {
		window, requests, spent = month, 0, 0
	}
	if limit > 0 && spent+cost > limit+1e-9 {
		return &ErrExceeded{
			Source: source, Identity: identity,
			Kind: KindUSD, Window: WindowMonth,
			Until: nextUTCMonth(now),
			Spent: spent, Limit: limit, Attempt: cost,
		}
	}
	if policy.RatePerSec > 0 {
		deferred, err := takeSharedToken(ctx, tx, source, identity, policy, now)
		if err != nil {
			return err
		}
		if deferred != nil {
			// Persist any clock correction without debiting a token or cost.
			if err := tx.Commit(); err != nil {
				return err
			}
			return deferred
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE source_budgets
		SET window_start = ?, requests_in_window = ?, spent_usd = ?,
		    next_allowed_at = CASE WHEN next_allowed_at <= ? THEN NULL ELSE next_allowed_at END
		WHERE source = ? AND identity = ?`, window, requests+1, spent+cost, store.FormatTime(now), source, identity)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// MaxDeferHorizon bounds how far a server may push a source out. Every real
// quota resets within a day — OpenAlex answers an exhausted daily allowance
// with a Retry-After pointing at the next UTC midnight — so anything beyond
// this is a clock skew, a malformed header or a bug, and papio believing it
// would park every job needing that source for as long as the provider said,
// with no way back except editing the database. Clamping costs one wasted
// request when the gate turns out to still be closed; not clamping costs the
// source until someone notices.
const MaxDeferHorizon = 24 * time.Hour

// clampGate re-applies MaxDeferHorizon when a stored gate is read. Defer clamps
// at write time against the clock it saw, so a gate written while the wall clock
// ran ahead lies beyond the horizon of the corrected clock. Such a value is
// provably not from a sane clock, and a clock correction must be enough to
// repair it: nothing else clears a source gate.
func clampGate(gate, now time.Time) time.Time {
	if horizon := now.UTC().Add(MaxDeferHorizon); gate.After(horizon) {
		return horizon
	}
	return gate
}

// repairSkewedGates rewrites every stored gate of source (ordinary, quota and
// pacing rows) that lies beyond MaxDeferHorizon to the horizon, once. Clamping
// only at read time would hand every reader a fresh now+24h, so a gate written
// under a clock 30 days ahead would never open until its original deadline.
// Persisting the clamp pins the deadline, and the gate opens when the corrected
// clock reaches it. A value that is not a timestamp is left alone so readers
// keep refusing it rather than this turning it into a valid deadline. It runs
// before the caller's transaction because the database is single-connection
// and a refusal rolls its transaction back.
func (m *Manager) repairSkewedGates(ctx context.Context, source string) error {
	horizon := store.FormatTime(m.now().UTC().Add(MaxDeferHorizon))
	_, err := m.db.ExecContext(ctx, `UPDATE source_budgets SET next_allowed_at = ?
		WHERE source IN (?, ?, ?) AND next_allowed_at IS NOT NULL AND next_allowed_at > ?
		AND julianday(next_allowed_at) IS NOT NULL`,
		horizon, source, QuotaSourceName(source), PacingSourceName(source), horizon)
	return err
}

// Defer persists a server-requested next allowed time (usually Retry-After)
// against the quota identity in policy, so a gate earned under one credential
// never gates another. It never shortens an existing later gate, and never
// honours one beyond MaxDeferHorizon.
func (m *Manager) Defer(ctx context.Context, source string, policy config.Source, until time.Time) error {
	until = until.UTC()
	horizon := m.now().UTC().Add(MaxDeferHorizon)
	if until.After(horizon) {
		until = horizon
	}
	// A stored gate beyond the horizon was written under a skewed clock; it is
	// replaced rather than preserved.
	_, err := m.db.ExecContext(ctx, `INSERT INTO source_budgets(source, identity, window_start, next_allowed_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(source, identity) DO UPDATE SET next_allowed_at =
		CASE WHEN next_allowed_at IS NULL OR next_allowed_at < excluded.next_allowed_at OR next_allowed_at > ?
		     THEN excluded.next_allowed_at ELSE next_allowed_at END`,
		source, identityFor(policy), m.now().UTC().Format("2006-01"), store.FormatTime(until), store.FormatTime(horizon))
	return err
}

// Snapshot returns one source's durable counters for the quota identity in
// policy. A missing row is zero state.
func (m *Manager) Snapshot(ctx context.Context, source string, policy config.Source) (Snapshot, error) {
	var out Snapshot
	out.Source = source
	out.Identity = identityFor(policy)
	if err := m.repairSkewedGates(ctx, source); err != nil {
		return out, err
	}
	var next sql.NullString
	err := m.db.QueryRowContext(ctx, `SELECT COALESCE(window_start,''), requests_in_window, spent_usd, next_allowed_at
		FROM source_budgets WHERE source = ? AND identity = ?`, source, out.Identity).Scan(&out.WindowStart, &out.RequestsInWindow, &out.SpentUSD, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if next.Valid && next.String != "" {
		t, err := time.Parse(time.RFC3339Nano, next.String)
		if err != nil {
			return out, fmt.Errorf("source %s (%s) has invalid next_allowed_at: %w", source, out.Identity, err)
		}
		t = clampGate(t, m.now())
		out.NextAllowedAt = &t
	}
	return out, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
