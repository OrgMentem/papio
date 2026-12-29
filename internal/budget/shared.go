// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package budget

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"papio/internal/config"
	"papio/internal/store"
)

const sharedFile = "provider-budget.db"

// ProviderBudgetDigest identifies an existing ledger without publishing its path.
func ProviderBudgetDigest(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", errors.New("provider budget directory must be absolute")
	}
	path, err := filepath.EvalSymlinks(filepath.Join(dir, sharedFile))
	if err != nil {
		return "", err
	}
	return ledgerDigest(path), nil
}

func ledgerDigest(path string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(path)))
}

// Open opts isolated runs into one provider ledger. The ordinary daemon keeps
// its existing store. Never silently fall back to a fresh allowance on failure.
func Open(ctx context.Context, s *store.Store, dir string, opts ...Option) (*Manager, error) {
	m := New(s, opts...)
	if dir == "" {
		return m, nil
	}
	if !filepath.IsAbs(dir) {
		return nil, errors.New("provider budget directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, sharedFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	m.sharedDigest = ledgerDigest(path)
	// A counter write can fail precisely because another process holds the
	// SQLite writer lock. Give the report an independent generation to check.
	m.sendFailures = path + ".send-failures"
	marker, err := os.OpenFile(m.sendFailures, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	if err := marker.Close(); err != nil {
		return nil, err
	}
	// Serialize read/check/debit across processes before reading any balance.
	db, err := sql.Open("sqlite", store.FileDSN(path, "_pragma=busy_timeout(5000)&_txlock=immediate"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// Keep the job-share counter beside the job store, not in the shared
	// database. SQLite's rollback journal commits both files together. No job
	// table or job ID travels to the provider ledger. Loss of this connection
	// loses the attachment and a share debit then fails rather than bypassing it.
	local := filepath.Join(filepath.Dir(s.Path()), "provider-shares.db")
	if _, err := db.ExecContext(ctx, `ATTACH DATABASE ? AS local`, local); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, sharedSchema); err != nil {
		_ = db.Close()
		return nil, err
	}
	m.db = db
	return m, nil
}

// SharedDigest is empty for a manager using the ordinary job store.
func (m *Manager) SharedDigest() string {
	if m == nil {
		return ""
	}
	return m.sharedDigest
}

// Close releases only the connection owned by Open, never the caller's store.
func (m *Manager) Close() error {
	if m.SharedDigest() == "" {
		return nil
	}
	return m.db.Close()
}

const reserveRequest = `INSERT INTO provider_traffic(source, identity, utc_day, reservations) VALUES(?,?,?,1)
	ON CONFLICT(source, identity, utc_day) DO UPDATE SET reservations=reservations+1`

const refundRequest = `UPDATE provider_traffic SET reservations = MAX(reservations-1, 0)
	WHERE source = ? AND identity = ? AND utc_day = ?`

// ReserveRequest reserves one physical hop for a shared non-credit source.
// A cooldown can land after logical admission, including between redirects.
// Recheck it with the counter write, before the request leaves the machine.
func (m *Manager) ReserveRequest(ctx context.Context, source string, policy config.Source) (string, error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	now := m.now().UTC()
	req := EgressRequest{Source: source, Identity: identityFor(policy)}
	if err := m.checkEgressGates(ctx, tx, req, now); err != nil {
		return "", err
	}
	day := utcDay(now)
	if _, err := tx.ExecContext(ctx, reserveRequest, source, req.Identity, day); err != nil {
		return "", err
	}
	return day, tx.Commit()
}

// RefundRequest reverses an unsent hop on its original UTC day.
func (m *Manager) RefundRequest(ctx context.Context, source string, policy config.Source, day string) error {
	_, err := m.db.ExecContext(ctx, refundRequest, source, identityFor(policy), day)
	return err
}

// RecordSend measures physical traffic, independently of refundable quota
// reservations. A late refund must never subtract traffic from a later run.
func (m *Manager) RecordSend(ctx context.Context, source, identity string) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO provider_traffic(source, identity, utc_day, sent) VALUES(?,?,?,1)
		ON CONFLICT(source, identity, utc_day) DO UPDATE SET sent=sent+1`, source, identity, utcDay(m.now()))
	if err != nil && m.sendFailures != "" {
		if markErr := m.markSendFailure(); markErr != nil {
			// A missing marker makes the reporter refuse snapshots. Invalidate
			// it if even the independent append failed (e.g. a full volume).
			return errors.Join(err, markErr, os.Remove(m.sendFailures))
		}
	}
	return err
}

// Append one byte per lost send. The file length is a cross-process
// generation; no source, account, URL or job data goes into the marker.
func (m *Manager) markSendFailure() error {
	f, err := os.OpenFile(m.sendFailures, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte{1})
	return errors.Join(err, f.Sync(), f.Close())
}

const sharedSchema = `
CREATE TABLE IF NOT EXISTS source_budgets (
 source TEXT NOT NULL, identity TEXT NOT NULL, window_start TEXT,
 requests_in_window INTEGER NOT NULL DEFAULT 0, spent_usd REAL NOT NULL DEFAULT 0,
 next_allowed_at TEXT, PRIMARY KEY(source, identity));
CREATE TABLE IF NOT EXISTS source_credit_fuse (
 source TEXT NOT NULL, utc_day TEXT NOT NULL,
 credits_committed INTEGER NOT NULL DEFAULT 0 CHECK(credits_committed >= 0),
 denominator INTEGER, credits_used_seed INTEGER, prepaid_baseline_usd REAL,
 drift_closed_at TEXT, drift_reason TEXT, PRIMARY KEY(source, utc_day));
CREATE TABLE IF NOT EXISTS local.job_credit_share (
 job_id TEXT NOT NULL, source TEXT NOT NULL, utc_day TEXT NOT NULL,
 credits_committed INTEGER NOT NULL DEFAULT 0 CHECK(credits_committed >= 0),
 PRIMARY KEY(job_id, source, utc_day));
CREATE TABLE IF NOT EXISTS provider_tokens (
 source TEXT PRIMARY KEY, tokens REAL NOT NULL, updated TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS provider_traffic (
 source TEXT NOT NULL, identity TEXT NOT NULL, utc_day TEXT NOT NULL,
 reservations INTEGER NOT NULL DEFAULT 0, sent INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(source, identity, utc_day));`

// Keep one bucket across credentials within a provider tier. Only the tiers
// that EffectiveSourcePolicy promotes have a separate allowance. In particular
// a personal OpenAIRE token must still pace with anonymous requests.
func sharedBucket(source, identity string, policy config.Source) string {
	if (source == config.SourceOpenAIRE && policy.HasClientCredentials()) ||
		(source == config.SourcePubMed && identity != pacingIdentity()) {
		return source + ":authenticated"
	}
	return source
}

func takeSharedToken(ctx context.Context, tx *sql.Tx, source, identity string, p config.Source, now time.Time) (*ErrDeferred, error) {
	bucket := sharedBucket(source, identity, p)
	burst := float64(max(1, p.Burst))
	var tokens float64
	var updated string
	err := tx.QueryRowContext(ctx, `SELECT tokens, updated FROM provider_tokens WHERE source = ?`, bucket).Scan(&tokens, &updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		tokens = burst
	case err != nil:
		return nil, err
	default:
		last, err := time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			return nil, err
		}
		if last.After(now) {
			// Start timing the next refill from the corrected clock. Preserve
			// the exact balance, including fractions, even on a refusal.
			if _, err := tx.ExecContext(ctx, `UPDATE provider_tokens SET updated = ? WHERE source = ?`, store.FormatTime(now), bucket); err != nil {
				return nil, err
			}
			last = now
		}
		tokens = math.Min(burst, tokens+now.Sub(last).Seconds()*p.RatePerSec)
	}
	if tokens < 1 {
		seconds := (1 - tokens) / p.RatePerSec
		wait := time.Duration(math.Ceil(min(seconds, MaxDeferHorizon.Seconds()) * float64(time.Second)))
		return &ErrDeferred{Source: source, Identity: identity, Advisory: true, Until: now.Add(wait)}, nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO provider_tokens VALUES(?,?,?) ON CONFLICT(source)
		DO UPDATE SET tokens=excluded.tokens, updated=excluded.updated`, bucket, tokens-1, store.FormatTime(now))
	return nil, err
}
