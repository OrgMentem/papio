// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package budget

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

func isolatedManager(t *testing.T, dir string, now *time.Time) *Manager {
	t.Helper()
	s, err := store.Open(t.Context(), storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	m, err := Open(t.Context(), s, dir, WithNow(func() time.Time { return *now }), WithCreditPolicy(func(string) CreditPolicy {
		return CreditPolicy{DailyCreditFraction: 1}
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestSharedRestartKeepsLimitsRequestsAndPacingWithoutJobData(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "quota #1%")
	a := isolatedManager(t, dir, &now)
	p := config.Source{Enabled: true, APIKey: "private-test-key", RatePerSec: 0.016, Burst: 1}
	if err := a.Acquire(ctx, "slow", p, 0); err != nil {
		t.Fatal(err)
	}
	req := EgressRequest{Source: "openalex", Identity: IdentityFor(p), Credits: 10, JobID: "local-job", Receipt: &EgressReceipt{}}
	if err := a.ObserveLimit(ctx, req.Source, req.Identity, 20, true); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.CommitEgress(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.RefundEgress(ctx, req); err != nil {
		t.Fatal(err)
	}
	until := now.Add(time.Hour)
	if err := a.Defer(ctx, QuotaSourceName(req.Source), p, until); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b := isolatedManager(t, dir, &now)
	if b.SharedDigest() == "" || b.SharedDigest() != a.SharedDigest() {
		t.Fatal("shared ledger identity changed")
	}
	var count int
	var sent int
	if err := b.db.QueryRowContext(ctx, `SELECT reservations, sent FROM provider_traffic WHERE source='openalex'`).Scan(&count, &sent); err != nil || count != 1 || sent != 0 {
		t.Fatalf("after refund: reservations=%d, sent=%d, %v", count, sent, err)
	}
	for _, query := range []string{`SELECT count(*) FROM main.sqlite_schema WHERE name LIKE '%job%'`, `SELECT count(*) FROM local.job_credit_share`} {
		if err := b.db.QueryRowContext(ctx, query).Scan(&count); err != nil || count != 0 {
			t.Fatalf("job information crossed stores: %s: %d, %v", query, count, err)
		}
	}
	var deferred *ErrDeferred
	if err := b.CommitEgress(ctx, req); !errors.As(err, &deferred) || !deferred.Quota || !deferred.Until.Equal(until) {
		t.Fatalf("quota lost on restart: %v", err)
	}
	if err := b.Acquire(ctx, "slow", p, 0); !errors.As(err, &deferred) || !deferred.Advisory {
		t.Fatalf("restart minted a fresh burst: %v", err)
	}
	now = until
	if err := b.Acquire(ctx, "slow", p, 0); err != nil {
		t.Fatal(err)
	}
	if err := b.ObserveLimit(ctx, req.Source, req.Identity, 100, true); err != nil {
		t.Fatal(err)
	}
	status, err := b.CreditStatus(ctx, req.Source)
	if err != nil || status.Denominator != 20 || status.Committed != 10 {
		t.Fatalf("credit state = %+v, %v", status, err)
	}
	if err := b.CommitEgress(ctx, req); err != nil {
		t.Fatal(err)
	}
	var exceeded *ErrExceeded
	if err := b.CommitEgress(ctx, req); !errors.As(err, &exceeded) {
		t.Fatalf("observed limit not enforced: %v", err)
	}
}

func TestSharedPacingSeparatesProviderTiersNotKeys(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	a, b := isolatedManager(t, dir, &now), isolatedManager(t, dir, &now)
	ctx := t.Context()
	anon := config.Source{Enabled: true, RatePerSec: config.OpenAIREKeylessRatePerSec, Burst: 1}
	if err := a.Acquire(ctx, config.SourceOpenAIRE, anon, 0); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	auth := anon
	auth.ClientID, auth.ClientSecret = "id", "secret"
	auth = config.EffectiveSourcePolicy(config.SourceOpenAIRE, auth)
	if err := b.Acquire(ctx, config.SourceOpenAIRE, auth, 0); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "personal"} {
		anon.APIKey = token
		var deferred *ErrDeferred
		if err := a.Acquire(ctx, config.SourceOpenAIRE, anon, 0); !errors.As(err, &deferred) || !deferred.Advisory || deferred.Until.Sub(now) != 60500*time.Millisecond {
			t.Fatalf("authenticated request changed the anonymous refill: %v", err)
		}
	}
	// Two keys must not multiply the higher tier's burst.
	auth.Burst, auth.RatePerSec = 1, 0.01
	auth.APIKey = "one"
	auth.ClientID, auth.ClientSecret = "", ""
	if err := a.Acquire(ctx, config.SourcePubMed, auth, 0); err != nil {
		t.Fatal(err)
	}
	auth.APIKey = "two"
	var deferred *ErrDeferred
	if err := b.Acquire(ctx, config.SourcePubMed, auth, 0); !errors.As(err, &deferred) || !deferred.Advisory {
		t.Fatalf("second key minted a fresh burst: %v", err)
	}
	auth.APIKey = ""
	if err := b.Acquire(ctx, config.SourcePubMed, auth, 0); err != nil {
		t.Fatalf("anonymous tier lost its separate allowance: %v", err)
	}
}

func TestSharedPacingClockCorrectionSurvivesRefusalAndRestart(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	m := isolatedManager(t, dir, &now)
	p := config.Source{Enabled: true, RatePerSec: 0.05, Burst: 1}
	if err := m.Acquire(ctx, "slow", p, 0); err != nil {
		t.Fatal(err)
	}
	now = now.Add(-24 * time.Hour)
	var deferred *ErrDeferred
	if err := m.Acquire(ctx, "slow", p, 0); !errors.As(err, &deferred) || !deferred.Until.Equal(now.Add(20*time.Second)) {
		t.Fatalf("clock correction did not preserve the next refill: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Second)
	if err := isolatedManager(t, dir, &now).Acquire(ctx, "slow", p, 0); err != nil {
		t.Fatalf("still gated after the refill: %v", err)
	}
}

func TestSharedConcurrentLastCredit(t *testing.T) {
	now := time.Now().UTC()
	dir := t.TempDir()
	a, b := isolatedManager(t, dir, &now), isolatedManager(t, dir, &now)
	ctx := t.Context()
	if err := a.ObserveLimit(ctx, "openalex", "anonymous", 1, true); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, m := range []*Manager{a, b} {
		wg.Go(func() {
			results <- m.CommitEgress(ctx, EgressRequest{Source: "openalex", Identity: "anonymous", Credits: 1, JobID: "local"})
		})
	}
	wg.Wait()
	close(results)
	var admitted, refused int
	for err := range results {
		var exceeded *ErrExceeded
		switch {
		case err == nil:
			admitted++
		case errors.As(err, &exceeded):
			refused++
		default:
			t.Fatal(err)
		}
	}
	if admitted != 1 || refused != 1 {
		t.Fatalf("admitted %d, refused %d", admitted, refused)
	}
}

func TestSharedCreditCommitChecksDayAfterContentionProbe(t *testing.T) {
	now := time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC)
	m := isolatedManager(t, t.TempDir(), &now)
	ctx := t.Context()
	req := EgressRequest{Source: "openalex", Identity: "anonymous", Credits: 1, Receipt: &EgressReceipt{}}
	tomorrow := now.Add(time.Second)
	now = tomorrow
	if err := m.ObserveLimit(ctx, req.Source, req.Identity, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := m.CommitEgress(ctx, req); err != nil {
		t.Fatal(err)
	}
	now = tomorrow.Add(-time.Second)
	m.contention = func(context.Context, string) (bool, error) {
		now = tomorrow
		return false, nil
	}
	req.JobID = "waiting"
	var exceeded *ErrExceeded
	if err := m.CommitEgress(ctx, req); !errors.As(err, &exceeded) || !exceeded.Until.Equal(nextUTCMidnight(tomorrow)) {
		t.Fatalf("old day's balance authorized egress after midnight: %v", err)
	}
}

func TestSharedHopRefundAcrossMidnight(t *testing.T) {
	now := time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC)
	m := isolatedManager(t, t.TempDir(), &now)
	p := config.Source{Enabled: true}
	ctx := t.Context()
	day, err := m.ReserveRequest(ctx, "metadata", p)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := m.ReserveRequest(ctx, "metadata", p); err != nil {
		t.Fatal(err)
	}
	if err := m.RefundRequest(ctx, "metadata", p, day); err != nil {
		t.Fatal(err)
	}
	for date, want := range map[string]int{day: 0, utcDay(now): 1} {
		var got int
		if err := m.db.QueryRowContext(ctx, `SELECT reservations FROM provider_traffic WHERE utc_day = ?`, date).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: reservations = %d, %v; want %d", date, got, err, want)
		}
	}
}

func TestSharedSendFailureGenerationSurvivesWriterLock(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Now().UTC()
	m, other := isolatedManager(t, dir, &now), isolatedManager(t, dir, &now)
	// Keep contention deterministic without waiting for the production timeout.
	if _, err := m.db.ExecContext(ctx, `PRAGMA busy_timeout=5`); err != nil {
		t.Fatal(err)
	}
	p := config.Source{Enabled: true}
	if _, err := m.ReserveRequest(ctx, "test", p); err != nil {
		t.Fatal(err)
	}
	tx, err := other.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.RecordSend(ctx, "test", IdentityFor(p)); err == nil {
		t.Fatal("counter write succeeded behind a second writer")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "provider-budget.db.send-failures")
	failed, err := os.Stat(marker)
	if err != nil || failed.Size() != 1 {
		t.Fatalf("lost send did not advance the independent generation: %v, %v", failed, err)
	}
	restarted := isolatedManager(t, dir, &now)
	if _, err := restarted.ReserveRequest(ctx, "test", p); err != nil {
		t.Fatal(err)
	}
	if err := restarted.RecordSend(ctx, "test", IdentityFor(p)); err != nil {
		t.Fatal(err)
	}
	clean, err := os.Stat(marker)
	if err != nil || !os.SameFile(failed, clean) || clean.Size() != failed.Size() {
		t.Fatalf("clean interval changed the failure generation: %v, %v", clean, err)
	}
	var reserved, sent int
	if err := other.db.QueryRowContext(ctx, `SELECT reservations, sent FROM provider_traffic WHERE source='test'`).Scan(&reserved, &sent); err != nil || reserved != 2 || sent != 1 {
		t.Fatalf("reservations=%d, sends=%d, err=%v", reserved, sent, err)
	}
}

func TestSharedInvalidDirectoryNeverFallsBack(t *testing.T) {
	s, err := store.Open(t.Context(), storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"relative", file} {
		if _, err := Open(context.Background(), s, dir); err == nil {
			t.Fatalf("opened %q", dir)
		}
	}
}
