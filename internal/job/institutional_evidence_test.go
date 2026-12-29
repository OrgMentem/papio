// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/store"
)

func seedInstitutionProfile(t *testing.T, js *Store, id string) {
	t.Helper()
	_, err := js.S.DB().ExecContext(context.Background(), `
		INSERT INTO institution_profiles
		 (id, configured_name, revision, authority_digest, authentication_claim_id,
		  tombstoned_at, created_at, updated_at)
		VALUES (?, ?, 1, ?, ?, NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		id, id+"-configured", id+"-authority", id+"-claim")
	if err != nil {
		t.Fatal(err)
	}
}

func seedCandidate(t *testing.T, js *Store, jobID, profileID, candidateID string) {
	t.Helper()
	_, err := js.S.DB().ExecContext(context.Background(), `
		INSERT INTO browser_candidates
		 (id, job_id, job_attempt_revision, institution_profile_id,
		  institution_profile_revision, route_revision, route_class,
		  identifier_strategy, pre_route_safety_key, safety_domain_id,
		  adapter_revision, effect_contract_id, status, created_at, updated_at)
		VALUES (?, ?, 1, ?, 1, 1, 'institutional', 'doi', 'pre-route', 'domain',
		        'adapter-1', 'effect-1', 'eligible', ?, ?)`,
		candidateID, jobID, profileID, "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
}

func seedJobAndCandidate(t *testing.T, js *Store, prefix string) (string, string) {
	t.Helper()
	ctx := context.Background()
	profileID := prefix + "-profile"
	seedInstitutionProfile(t, js, profileID)
	jobID, err := js.CreateRequest(ctx, prefix+"-request", testWork(), "", "", testPolicy(), map[string]string{"doi": testWork().DOI}, PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	candidateID := prefix + "-candidate"
	seedCandidate(t, js, jobID, profileID, candidateID)
	return jobID, candidateID
}

func authorizeEffectPermitJob(t *testing.T, js *Store, jobID string) {
	t.Helper()
	ctx := context.Background()
	if err := js.Transition(ctx, jobID, StateQueued, StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := js.Transition(ctx, jobID, StateResolving, StateAwaitingHuman, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := js.OpenHumanAction(ctx, jobID, "openurl_handoff", "artifact producer test handoff", Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
}

func TestProfileEvidenceLostResponseAndFences(t *testing.T) {
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-evidence")
	ctx := context.Background()
	received := time.Now().UTC().Add(-time.Minute)
	decisive := ProfileEvidenceObservation{
		ObservationID: "obs-decisive", BrowserHolderGeneration: 7,
		InstitutionProfileID: "profile-evidence", InstitutionProfileRevision: 1,
		Verdict: ProfileEvidenceWarmVerified, Source: ProfileEvidenceProbe,
		ProducerObservedAt: received.Add(-time.Second).Format(time.RFC3339Nano),
		DaemonReceivedAt:   received.Format(time.RFC3339Nano),
	}
	if err := js.RecordProfileEvidence(ctx, decisive); err != nil {
		t.Fatal(err)
	}
	if err := js.RecordProfileEvidence(ctx, decisive); err != nil {
		t.Fatal(err)
	}
	if err := js.RecordProfileEvidence(ctx, ProfileEvidenceObservation{
		ObservationID: "obs-unknown", BrowserHolderGeneration: 7,
		InstitutionProfileID: "profile-evidence", InstitutionProfileRevision: 1,
		Verdict: ProfileEvidenceUnknown, Source: ProfileEvidenceProviderOutcome,
		ProducerObservedAt: received.Add(time.Second).Format(time.RFC3339Nano),
		DaemonReceivedAt:   received.Add(2 * time.Second).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	got, ok, err := js.CurrentProfileEvidence(ctx, "profile-evidence", 1, 7)
	if err != nil || !ok {
		t.Fatalf("current evidence = %+v, %v, %v", got, ok, err)
	}
	if got.ObservationID != decisive.ObservationID {
		t.Fatalf("unknown erased decisive evidence: %+v", got)
	}
	if _, ok, err := js.CurrentProfileEvidence(ctx, "profile-evidence", 2, 7); err != nil || ok {
		t.Fatalf("stale profile revision became eligible: ok=%v err=%v", ok, err)
	}
}

func TestProfileEvidenceReceiptTTLAndSignedOutRevokesWarm(t *testing.T) {
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-ttl")
	ctx := context.Background()
	now := time.Now().UTC()
	record := func(id string, verdict ProfileEvidenceVerdict, received time.Time) {
		t.Helper()
		if err := js.RecordProfileEvidence(ctx, ProfileEvidenceObservation{
			ObservationID: id, BrowserHolderGeneration: 3,
			InstitutionProfileID: "profile-ttl", InstitutionProfileRevision: 1,
			Verdict: verdict, Source: ProfileEvidenceProbe,
			ProducerObservedAt: received.Add(-time.Hour).Format(time.RFC3339Nano),
			DaemonReceivedAt:   received.Format(time.RFC3339Nano),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := js.S.DB().ExecContext(ctx, `
			UPDATE profile_evidence SET daemon_received_at=?, expires_at=? WHERE observation_id=?`,
			received.Format(time.RFC3339Nano), received.Add(ProfileEvidenceTTL).Format(time.RFC3339Nano), id); err != nil {
			t.Fatal(err)
		}
	}
	record("warm-old", ProfileEvidenceWarmVerified, now.Add(-ProfileEvidenceTTL-time.Minute))
	if _, ok, err := js.CurrentProfileEvidence(ctx, "profile-ttl", 1, 3); err != nil || ok {
		t.Fatalf("producer-old evidence remained current: ok=%v err=%v", ok, err)
	}
	record("warm-current", ProfileEvidenceWarmVerified, now.Add(-time.Minute))
	record("signed-out", ProfileEvidenceSignedOut, now)
	record("warm-delayed", ProfileEvidenceWarmVerified, now.Add(time.Second))
	got, ok, err := js.CurrentProfileEvidence(ctx, "profile-ttl", 1, 3)
	if err != nil || !ok || got.Verdict != ProfileEvidenceSignedOut {
		t.Fatalf("signed-out did not revoke warm: %+v ok=%v err=%v", got, ok, err)
	}
}

func TestProfileEvidenceReadinessRechecksLiveRevision(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	for _, id := range []string{"revised", "removed"} {
		seedInstitutionProfile(t, js, id)
		o := ProfileEvidenceObservation{
			InstitutionProfileID: id, InstitutionProfileRevision: 1, BrowserHolderGeneration: 3,
			ObservationID: id + "-out", Verdict: ProfileEvidenceSignedOut, Source: ProfileEvidenceProbe,
		}
		if err := js.RecordProfileEvidence(ctx, o); err != nil {
			t.Fatal(err)
		}
		out, ok, err := js.CurrentProfileEvidence(ctx, id, 1, 3)
		if err != nil || !ok {
			t.Fatalf("read sign-out for %s: ok=%v err=%v", id, ok, err)
		}
		o.ObservationID, o.Verdict = id+"-warm", ProfileEvidenceWarmVerified
		if err := js.RecordProfileEvidence(ctx, o); err != nil {
			t.Fatal(err)
		}
		if warm, err := js.WarmProbeAfterSignOut(ctx, out); err != nil || !warm {
			t.Fatalf("live profile %s: warm=%v err=%v", id, warm, err)
		}

		if id == "revised" {
			_, err = js.S.DB().ExecContext(ctx, `UPDATE institution_profiles SET revision=2 WHERE id=?`, id)
		} else {
			_, err = js.S.DB().ExecContext(ctx, `UPDATE institution_profiles SET tombstoned_at=? WHERE id=?`, store.Now(), id)
		}
		if err != nil {
			t.Fatal(err)
		}
		if warm, err := js.WarmProbeAfterSignOut(ctx, out); err != nil || warm {
			t.Fatalf("%s profile kept old readiness: warm=%v err=%v", id, warm, err)
		}
	}
}

func TestProfileEvidenceIndependentProfilesSameSync(t *testing.T) {
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-sync-a")
	seedInstitutionProfile(t, js, "profile-sync-b")
	ctx := context.Background()
	received := time.Now().UTC().Format(time.RFC3339Nano)
	for _, profile := range []string{"profile-sync-a", "profile-sync-b"} {
		if err := js.RecordProfileEvidence(ctx, ProfileEvidenceObservation{
			ObservationID: profile + "-observation", BrowserHolderGeneration: 8,
			InstitutionProfileID: profile, InstitutionProfileRevision: 1,
			Verdict: ProfileEvidenceWarmVerified, Source: ProfileEvidenceProbe,
			ProducerObservedAt: received, DaemonReceivedAt: received,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, profile := range []string{"profile-sync-a", "profile-sync-b"} {
		if got, ok, err := js.CurrentProfileEvidence(ctx, profile, 1, 8); err != nil || !ok || got.InstitutionProfileID != profile {
			t.Fatalf("profile %s evidence = %+v ok=%v err=%v", profile, got, ok, err)
		}
	}
}

func TestAuthenticationEntryLeaseReserveExpiryConversionAndRestart(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-lease")
	if _, err := js.S.DB().ExecContext(ctx, `UPDATE institution_profiles SET authentication_claim_id='claim-shared' WHERE id='profile-lease'`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	evidence := ProfileEvidenceObservation{
		ObservationID: "lease-evidence", BrowserHolderGeneration: 12,
		InstitutionProfileID: "profile-lease", InstitutionProfileRevision: 1,
		Verdict: ProfileEvidenceAuthReturned, Source: ProfileEvidenceAuthReturn,
		ProducerObservedAt: now.Add(-time.Second).Format(time.RFC3339Nano),
		DaemonReceivedAt:   now.Format(time.RFC3339Nano),
	}
	if err := js.RecordProfileEvidence(ctx, evidence); err != nil {
		t.Fatal(err)
	}
	lease, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-shared", LeaseID: "lease-1", OwnerID: "job-a",
		BrowserHolderGeneration: 12, LeaseUntil: now.Add(time.Minute),
	})
	if err != nil || lease.State != AuthenticationEntryLeaseReserved {
		t.Fatalf("reserve = %+v err=%v", lease, err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-shared", LeaseID: "lease-2", OwnerID: "job-b",
		BrowserHolderGeneration: 12, LeaseUntil: now.Add(time.Minute),
	}); !errors.Is(err, ErrAuthenticationEntryLeaseBusy) {
		t.Fatalf("second owner reserve err=%v, want busy", err)
	}
	if err := js.ConvertAuthenticationEntryLeaseToHuman(ctx, "claim-shared", "lease-1", "job-a", 12, evidence); err != nil {
		t.Fatalf("convert to human: %v", err)
	}
	current, ok, err := js.GetAuthenticationEntryLease(ctx, "claim-shared")
	if err != nil || !ok || current.State != AuthenticationEntryLeaseHuman || current.HumanOwnerID != "job-a" {
		t.Fatalf("human lease = %+v ok=%v err=%v", current, ok, err)
	}
	if err := js.ExpireAuthenticationEntryLease(ctx, "claim-shared", 11, "lease-1", ClaimReleaseReservationDeadline); !errors.Is(err, ErrAuthenticationEntryLeaseStale) {
		t.Fatalf("stale expiry err=%v", err)
	}
	dataDir := filepath.Dir(js.S.Path())
	if err := js.S.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	persisted, ok, err := (&Store{S: restarted}).GetAuthenticationEntryLease(ctx, "claim-shared")
	if err != nil || !ok || persisted.State != AuthenticationEntryLeaseHuman {
		t.Fatalf("restarted lease = %+v ok=%v err=%v", persisted, ok, err)
	}
}

// An auth_returned that lands before any surface is bound must not make the
// entry immortal. Measured live 2026-08-20: one unbound `human` entry with a
// NULL lease_until refused 71 institutional binds for every other paper at the
// operator's library, each logged "another sign-in for this institution is in
// progress" while its owner had no candidate to bind at all.
func TestUnboundHumanConversionKeepsTheBindDeadline(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-unbound")
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE institution_profiles SET authentication_claim_id='claim-unbound' WHERE id='profile-unbound'`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	evidence := ProfileEvidenceObservation{
		ObservationID: "unbound-evidence", BrowserHolderGeneration: 5,
		InstitutionProfileID: "profile-unbound", InstitutionProfileRevision: 1,
		Verdict: ProfileEvidenceAuthReturned, Source: ProfileEvidenceAuthReturn,
		ProducerObservedAt: now.Add(-time.Second).Format(time.RFC3339Nano),
		DaemonReceivedAt:   now.Format(time.RFC3339Nano),
	}
	if err := js.RecordProfileEvidence(ctx, evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-unbound", LeaseID: "lease-unbound", OwnerID: "job-unbound",
		BrowserHolderGeneration: 5, LeaseUntil: now.Add(30 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := js.ConvertAuthenticationEntryLeaseToHuman(ctx,
		"claim-unbound", "lease-unbound", "job-unbound", 5, evidence); err != nil {
		t.Fatal(err)
	}
	current, ok, err := js.GetAuthenticationEntryLease(ctx, "claim-unbound")
	if err != nil || !ok {
		t.Fatalf("lease = %+v ok=%v err=%v", current, ok, err)
	}
	if current.LeaseUntil == "" {
		t.Fatal("unbound human lease has no deadline: it can never expire, and its institution is held forever")
	}
	until, err := time.Parse(time.RFC3339Nano, current.LeaseUntil)
	if err != nil {
		t.Fatalf("lease_until %q: %v", current.LeaseUntil, err)
	}
	if until.After(now.Add(AuthenticationEntryBindDeadline + 5*time.Second)) {
		t.Fatalf("unbound human lease holds until %s, want no later than the bind deadline %s",
			until, now.Add(AuthenticationEntryBindDeadline))
	}

	// The other half of the rule: a BOUND surface earns the unbounded
	// human-paced window, so a real sign-in is never cut short.
	if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx,
		"claim-unbound", "job-unbound", 5, "binding-unbound", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE authentication_entry_leases SET state='reserved' WHERE authentication_claim_id='claim-unbound'`); err != nil {
		t.Fatal(err)
	}
	if err := js.ConvertAuthenticationEntryLeaseToHuman(ctx,
		"claim-unbound", "lease-unbound", "job-unbound", 5, evidence); err != nil {
		t.Fatal(err)
	}
	bound, ok, err := js.GetAuthenticationEntryLease(ctx, "claim-unbound")
	if err != nil || !ok {
		t.Fatalf("bound lease = %+v ok=%v err=%v", bound, ok, err)
	}
	if bound.LeaseUntil != "" {
		t.Fatalf("bound human lease capped at %s, want the unbounded human window", bound.LeaseUntil)
	}
}

// The sweep heals a row written before the conversion above kept the deadline:
// its lease_until is NULL, so no reservation attempt can ever find it expired.
func TestExpireUnboundAuthenticationEntryLeasesFreesAnImmortalEntry(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	now := time.Now().UTC()
	if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-immortal", LeaseID: "lease-immortal", OwnerID: "job-immortal",
		BrowserHolderGeneration: 2, LeaseUntil: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	// Exactly the live shape: human, unbound, no deadline.
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE authentication_entry_leases SET state='human', human_owner_id='job-immortal', lease_until=NULL
		  WHERE authentication_claim_id='claim-immortal'`); err != nil {
		t.Fatal(err)
	}
	// Inside its bind window it is left alone - a bind may still be in flight.
	if freed, err := js.ExpireUnboundAuthenticationEntryLeases(ctx, now); err != nil || freed != 0 {
		t.Fatalf("swept an entry inside its bind window: freed=%d err=%v", freed, err)
	}
	// A bound entry is never swept, however long it holds.
	if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx,
		"claim-immortal", "job-immortal", 2, "binding-immortal", 1); err != nil {
		t.Fatal(err)
	}
	later := now.Add(AuthenticationEntryBindDeadline + time.Minute)
	if freed, err := js.ExpireUnboundAuthenticationEntryLeases(ctx, later); err != nil || freed != 0 {
		t.Fatalf("swept a bound sign-in: freed=%d err=%v", freed, err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE authentication_entry_leases SET owner_binding_id=NULL WHERE authentication_claim_id='claim-immortal'`); err != nil {
		t.Fatal(err)
	}
	if freed, err := js.ExpireUnboundAuthenticationEntryLeases(ctx, later); err != nil || freed != 1 {
		t.Fatalf("unbound entry past its deadline: freed=%d err=%v, want 1", freed, err)
	}
	// Freed, so the next paper takes the institution. The fresh reservation is
	// stamped by the store's own clock, so this asserts against that clock
	// rather than the synthetic `later` used above: a just-made reservation is
	// inside its bind window and must survive the sweep.
	next, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-immortal", LeaseID: "lease-next", OwnerID: "job-next",
		BrowserHolderGeneration: 2, LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil || next.OwnerID != "job-next" {
		t.Fatalf("reserve after sweep = %+v, %v", next, err)
	}
	if freed, err := js.ExpireUnboundAuthenticationEntryLeases(ctx, time.Now().UTC()); err != nil || freed != 0 {
		t.Fatalf("swept a just-made reservation: freed=%d err=%v", freed, err)
	}
}

func TestAuthenticationEntryLeaseExpiryAllowsNewOwner(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-expire", LeaseID: "lease-old", OwnerID: "old",
		BrowserHolderGeneration: 4, LeaseUntil: past,
	}); err != nil {
		t.Fatal(err)
	}
	lease, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-expire", LeaseID: "lease-new", OwnerID: "new",
		BrowserHolderGeneration: 5, LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil || lease.OwnerID != "new" || lease.State != AuthenticationEntryLeaseReserved {
		t.Fatalf("expired lease replacement = %+v err=%v", lease, err)
	}
}

func TestHumanGateCurrentScopeProjection(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	base := HumanGateObservation{ID: "gate-1", GateType: HumanGateLogin, ScopeClass: string(HumanGateScopeInstitutionProfile), ScopeKey: "profile-gate", ObservationRevision: 2, Status: HumanGateOpen, DetailJSON: `{}`}
	if err := js.UpsertHumanGateObservation(ctx, base); err != nil {
		t.Fatal(err)
	}
	base.ID, base.ObservationRevision, base.Status = "gate-stale", 1, HumanGateCancelled
	if err := js.UpsertHumanGateObservation(ctx, base); err != nil {
		t.Fatal(err)
	}
	rows, err := js.CurrentHumanGateObservations(ctx, string(HumanGateScopeInstitutionProfile), "profile-gate")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "gate-1" || rows[0].ObservationRevision != 2 {
		t.Fatalf("scope projection = %+v", rows)
	}
}

func TestRouteSuppressionExactInvalidation(t *testing.T) {
	js := testStore(t)
	jobID, _ := seedJobAndCandidate(t, js, "suppression")
	ctx := context.Background()
	key := RouteSuppressionKey{JobID: jobID, JobAttemptRevision: 1, InstitutionProfileID: "suppression-profile", InstitutionProfileRevision: 1, RouteRevision: 2, SafetyDomainID: "domain-suppress", AdapterRevision: "adapter-1", IdentifierStrategy: "doi"}
	if err := js.AddRouteSuppression(ctx, RouteSuppression{RouteSuppressionKey: key, Reason: RouteSuppressionNoEntitlement}); err != nil {
		t.Fatal(err)
	}
	rows, err := js.ActiveRouteSuppressions(ctx, key)
	if err != nil || len(rows) != 1 {
		t.Fatalf("active suppression = %+v, %v", rows, err)
	}
	key.RouteRevision++
	if err := js.InvalidateRouteSuppressions(ctx, key); err != nil {
		t.Fatal(err)
	}
	old := key
	old.RouteRevision--
	rows, err = js.ActiveRouteSuppressions(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("invalidated suppression remained active: %+v", rows)
	}
}

func TestArtifactWinnerDuplicateAndRollback(t *testing.T) {
	js := testStore(t)
	jobID, candidateID := seedJobAndCandidate(t, js, "winner")
	ctx := context.Background()
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 7,
		JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "direct_download", LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 64)
	if _, _, err := js.ClaimArtifactWinner(ctx, ArtifactWinner{
		JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
		BrowserHolderGeneration: claim.BrowserHolderGeneration, SHA256: sha,
	}); err != nil {
		t.Fatal(err)
	}
	winner, won, err := js.ClaimArtifactWinner(ctx, ArtifactWinner{
		JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
		BrowserHolderGeneration: claim.BrowserHolderGeneration, SHA256: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if won || winner.CandidateID != candidateID || winner.BrowserHolderGeneration != claim.BrowserHolderGeneration {
		t.Fatalf("loser result = %+v, won=%v", winner, won)
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := js.ClaimArtifactWinner(ctx, ArtifactWinner{JobID: "job-rollback", JobAttemptRevision: 1, CandidateID: candidateID, BrowserHolderGeneration: 7, SHA256: sha}); err == nil {
		t.Fatal("cancelled winner unexpectedly committed")
	}
	if _, ok, err := js.ArtifactWinner(context.Background(), "job-rollback", 1); err != nil || ok {
		t.Fatalf("rolled-back winner = ok=%v err=%v", ok, err)
	}
}

func TestArtifactWinnerAndExactProducerCommitAtomically(t *testing.T) {
	js := testStore(t)
	jobID, candidateID := seedJobAndCandidate(t, js, "winner-producer-atomic")
	authorizeEffectPermitJob(t, js, jobID)
	ctx := context.Background()
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 1,
		JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "direct_download", LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := driveIdentity(jobID, "winner-producer-attempt", 0, "generic")
	acquireDrive(t, js, identity, "winner-producer-domain", time.Now().Add(time.Minute))
	ordinal := int64(0)
	producer := ArtifactProducerIdentity{
		Kind: GenericDrive, DriveAttemptID: identity.DriveAttemptID, Ordinal: &ordinal,
		Strategy: identity.Strategy, Revision: identity.Revision,
	}
	winner, won, settled, err := js.CommitArtifactWinnerAndProducer(ctx, ArtifactWinner{
		JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
		BrowserHolderGeneration: claim.BrowserHolderGeneration, SHA256: strings.Repeat("e", 64),
	}, &producer)
	if err != nil || !won || !settled || winner.CandidateID != candidateID {
		t.Fatalf("atomic commit winner=%+v won=%v settled=%v err=%v", winner, won, settled, err)
	}
	closed, err := js.GetEffectPermitByIdentity(ctx, identity)
	if err != nil || closed == nil || closed.Status != Settled {
		t.Fatalf("settled permit=%+v err=%v", closed, err)
	}

	// An invalid producer aborts the whole transaction; no winner leaks.
	otherJob, otherCandidate := seedJobAndCandidate(t, js, "winner-producer-rollback")
	otherClaim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: otherCandidate, BrowserHolderGeneration: 8,
		JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "direct_download", LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = js.CommitArtifactWinnerAndProducer(ctx, ArtifactWinner{
		JobID: otherJob, JobAttemptRevision: 1, CandidateID: otherCandidate,
		BrowserHolderGeneration: otherClaim.BrowserHolderGeneration, SHA256: strings.Repeat("f", 64),
	}, &ArtifactProducerIdentity{Kind: GenericDrive})
	if err == nil {
		t.Fatal("invalid producer unexpectedly committed")
	}
	if _, ok, winnerErr := js.ArtifactWinner(ctx, otherJob, 1); winnerErr != nil || ok {
		t.Fatalf("winner leaked from rolled-back producer: ok=%v err=%v", ok, winnerErr)
	}
}

func TestLateArtifactWinnerUsesExactProducerHolderGeneration(t *testing.T) {
	js := testStore(t)
	jobID, candidateID := seedJobAndCandidate(t, js, "winner-producer-replaced-holder")
	authorizeEffectPermitJob(t, js, jobID)
	ctx := context.Background()
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 1,
		JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "direct_download", LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := driveIdentity(jobID, "winner-replaced-holder-attempt", 0, "generic")
	permit := acquireDrive(t, js, identity, "winner-replaced-holder-domain", time.Now().Add(time.Minute))
	ordinal := int64(0)
	winner, won, settled, err := js.CommitArtifactWinnerAndProducer(ctx, ArtifactWinner{
		JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
		// Holder 9 is the bridge current when the late file is adopted. The
		// exact producer belongs to holder 1 and is the authoritative fence.
		BrowserHolderGeneration: 9, SHA256: strings.Repeat("9", 64),
	}, &ArtifactProducerIdentity{
		Kind: GenericDrive, DriveAttemptID: identity.DriveAttemptID, Ordinal: &ordinal,
		Strategy: identity.Strategy, Revision: identity.Revision,
	})
	if err != nil || !won || !settled {
		t.Fatalf("late commit winner=%+v won=%v settled=%v err=%v", winner, won, settled, err)
	}
	if winner.BrowserHolderGeneration != permit.BrowserHolderGeneration ||
		winner.BrowserHolderGeneration != claim.BrowserHolderGeneration {
		t.Fatalf("winner holder=%d permit holder=%d claim holder=%d",
			winner.BrowserHolderGeneration, permit.BrowserHolderGeneration, claim.BrowserHolderGeneration)
	}
}

func TestExistingArtifactWinnerRepairsExactProducerSettlement(t *testing.T) {
	js := testStore(t)
	jobID, candidateID := seedJobAndCandidate(t, js, "winner-producer-repair")
	authorizeEffectPermitJob(t, js, jobID)
	ctx := context.Background()
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 9,
		JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "direct_download", LeaseUntil: time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 64)
	winner := ArtifactWinner{
		JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
		BrowserHolderGeneration: claim.BrowserHolderGeneration, SHA256: sha,
	}
	if _, won, err := js.ClaimArtifactWinner(ctx, winner); err != nil || !won {
		t.Fatalf("seed winner won=%v err=%v", won, err)
	}
	identity := driveIdentity(jobID, "winner-repair-attempt", 0, "generic")
	permit, outcome, err := js.AcquireEffectPermit(ctx, EffectPermitAcquireInput{
		Identity: identity, JobAttemptRevision: 1,
		BrowserHolderGeneration: claim.BrowserHolderGeneration,
		SafetyDomainID:          "winner-repair-domain",
		LeaseUntil:              time.Now().Add(time.Minute),
		Authorization:           EffectPermitEvent{Kind: "effect.authorized"},
	})
	if err != nil || outcome != EffectPermitAcquired || permit == nil {
		t.Fatalf("acquire outcome=%v permit=%+v err=%v", outcome, permit, err)
	}
	ordinal := int64(0)
	_, won, settled, err := js.CommitArtifactWinnerAndProducer(ctx, winner, &ArtifactProducerIdentity{
		Kind: GenericDrive, DriveAttemptID: identity.DriveAttemptID, Ordinal: &ordinal,
		Strategy: identity.Strategy, Revision: identity.Revision,
	})
	if err != nil || !won || !settled {
		t.Fatalf("repair won=%v settled=%v err=%v", won, settled, err)
	}
	closed, err := js.GetEffectPermitByIdentity(ctx, identity)
	if err != nil || closed == nil || closed.Status != Settled {
		t.Fatalf("repaired permit=%+v err=%v", closed, err)
	}
}

func TestLosingArtifactWinnerSettlesExactProducerByKind(t *testing.T) {
	tests := []struct {
		name string
		kind EffectKind
	}{
		{name: "generic", kind: GenericDrive},
		{name: "direct", kind: DirectGet},
		{name: "institutional", kind: Institutional},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			js := testStore(t)
			ctx := context.Background()
			jobID, candidateID := seedJobAndCandidate(t, js, "losing-winner-"+tc.name)
			authorizeEffectPermitJob(t, js, jobID)
			claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
				CandidateID: candidateID, BrowserHolderGeneration: 7,
				JobAttemptRevision: 1, InstitutionProfileRevision: 1,
				RouteRevision: 1, MaterializationKind: "browser_tab",
				LeaseUntil: time.Now().UTC().Add(time.Minute),
			})
			if err != nil {
				t.Fatal(err)
			}

			var producer ArtifactProducerIdentity
			switch tc.kind {
			case GenericDrive, DirectGet:
				strategy := "generic"
				if tc.kind == DirectGet {
					strategy = "direct_get"
				}
				identity := EffectPermitIdentity{
					JobID: jobID, Kind: tc.kind,
					DriveAttemptID: "losing-" + tc.name + "-attempt",
					Ordinal:        0, Strategy: strategy, Revision: "r1",
				}
				_, outcome, err := js.AcquireEffectPermit(ctx, EffectPermitAcquireInput{
					Identity: identity, JobAttemptRevision: 1,
					BrowserHolderGeneration: 7,
					SafetyDomainID:          "losing-" + tc.name + "-domain",
					LeaseUntil:              time.Now().UTC().Add(time.Minute),
					Authorization:           EffectPermitEvent{Kind: "effect.authorized"},
				})
				if err != nil || outcome != EffectPermitAcquired {
					t.Fatalf("acquire outcome=%v err=%v", outcome, err)
				}
				ordinal := identity.Ordinal
				producer = ArtifactProducerIdentity{
					Kind: tc.kind, DriveAttemptID: identity.DriveAttemptID,
					Ordinal: &ordinal, Strategy: identity.Strategy,
					Revision: identity.Revision,
				}
			case Institutional:
				if err := js.BindMaterialization(ctx, claim.ID, claim.BindingID, 7, 1, 9); err != nil {
					t.Fatal(err)
				}
				_, outcome, err := js.AcquireInstitutionalEffectPermit(ctx, InstitutionalEffectPermitAcquireInput{
					JobID: jobID, ClaimID: claim.ID, BindingID: claim.BindingID,
					SafetyDomainID:         "domain",
					InstitutionalRequestID: "losing-institutional-request",
					JobAttemptRevision:     1, BrowserHolderGeneration: 7,
					ExpectedEffectOrdinal: 0,
					LeaseUntil:            time.Now().UTC().Add(time.Minute),
					Authorization:         EffectPermitEvent{Kind: "institutional.authorized"},
				})
				if err != nil || outcome != EffectPermitAcquired {
					t.Fatalf("institutional acquire outcome=%v err=%v", outcome, err)
				}
				effectOrdinal := int64(1)
				producer = ArtifactProducerIdentity{
					Kind: Institutional, ClaimID: claim.ID,
					BindingID: claim.BindingID, EffectOrdinal: &effectOrdinal,
					InstitutionalRequestID: "losing-institutional-request",
				}
			}

			winner := ArtifactWinner{
				JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
				BrowserHolderGeneration: claim.BrowserHolderGeneration,
				SHA256:                  strings.Repeat("a", 64),
			}
			if _, won, err := js.ClaimArtifactWinner(ctx, winner); err != nil || !won {
				t.Fatalf("seed winner won=%v err=%v", won, err)
			}
			before, ok, err := js.ArtifactWinner(ctx, jobID, 1)
			if err != nil || !ok {
				t.Fatalf("seeded winner=%+v ok=%v err=%v", before, ok, err)
			}

			unrelatedJob := permitJob(t, js, "unrelated-"+tc.name)
			unrelatedIdentity := driveIdentity(unrelatedJob, "unrelated-"+tc.name+"-attempt", 0, "generic")
			now := store.Now()
			if _, err := js.S.DB().ExecContext(ctx, `
				INSERT INTO legacy_effect_blockers
				  (id, effect_kind, job_id, safety_domain_id, drive_attempt_id, ordinal,
				   strategy, revision, cleanup_only, status, created_at, updated_at)
				VALUES (?, 'generic_drive', ?, ?, ?, 0, ?, ?, 1, 'unresolved', ?, ?)`,
				"unrelated-"+tc.name+"-blocker", unrelatedJob,
				"unrelated-"+tc.name+"-domain", unrelatedIdentity.DriveAttemptID,
				unrelatedIdentity.Strategy, unrelatedIdentity.Revision, now, now); err != nil {
				t.Fatal(err)
			}

			loser := winner
			loser.SHA256 = strings.Repeat("b", 64)
			got, won, settled, err := js.CommitArtifactWinnerAndProducer(ctx, loser, &producer)
			if err != nil || won || !settled {
				t.Fatalf("losing commit winner=%+v won=%v settled=%v err=%v", got, won, settled, err)
			}
			if got != before {
				t.Fatalf("returned winner changed: got=%+v before=%+v", got, before)
			}
			after, ok, err := js.ArtifactWinner(ctx, jobID, 1)
			if err != nil || !ok || after != before {
				t.Fatalf("stored winner changed: after=%+v before=%+v ok=%v err=%v", after, before, ok, err)
			}
			closed, err := js.GetEffectPermitByIdentity(ctx, producer.effectIdentity(jobID))
			if err != nil || closed == nil || closed.Status != Settled {
				t.Fatalf("losing producer permit=%+v err=%v", closed, err)
			}
			var unrelatedStatus string
			if err := js.S.DB().QueryRowContext(ctx,
				`SELECT status FROM legacy_effect_blockers WHERE id=?`,
				"unrelated-"+tc.name+"-blocker").Scan(&unrelatedStatus); err != nil {
				t.Fatal(err)
			}
			if unrelatedStatus != string(LegacyEffectBlockerUnresolved) {
				t.Fatalf("unrelated occupancy changed status=%q", unrelatedStatus)
			}
		})
	}
}

func TestLosingArtifactWinnerProducerFailuresRollBack(t *testing.T) {
	tests := []struct {
		name  string
		setup func(context.Context, *Store, string) (ArtifactProducerIdentity, func(*testing.T))
	}{
		{
			name: "missing",
			setup: func(_ context.Context, _ *Store, jobID string) (ArtifactProducerIdentity, func(*testing.T)) {
				ordinal := int64(0)
				producer := ArtifactProducerIdentity{
					Kind: GenericDrive, DriveAttemptID: "missing-producer",
					Ordinal: &ordinal, Strategy: "generic", Revision: "r1",
				}
				return producer, func(*testing.T) {}
			},
		},
		{
			name: "wrong-job",
			setup: func(ctx context.Context, js *Store, jobID string) (ArtifactProducerIdentity, func(*testing.T)) {
				otherJob := permitJob(t, js, "wrong-job-producer")
				identity := driveIdentity(otherJob, "wrong-job-attempt", 0, "generic")
				permit := acquireDrive(t, js, identity, "wrong-job-domain", time.Now().Add(time.Minute))
				checkPermit := func(t *testing.T) {
					got, err := js.GetEffectPermit(ctx, permit.ID)
					if err != nil || got == nil || got.Status != Held {
						t.Fatalf("wrong-job occupancy changed permit=%+v err=%v", got, err)
					}
				}
				ordinal := int64(0)
				producer := ArtifactProducerIdentity{
					Kind: GenericDrive, DriveAttemptID: identity.DriveAttemptID,
					Ordinal: &ordinal, Strategy: identity.Strategy, Revision: identity.Revision,
				}
				return producer, checkPermit
			},
		},
		{
			name: "permit-and-legacy-ambiguous",
			setup: func(ctx context.Context, js *Store, jobID string) (ArtifactProducerIdentity, func(*testing.T)) {
				identity := driveIdentity(jobID, "ambiguous-losing-attempt", 0, "generic")
				permit := acquireDrive(t, js, identity, "ambiguous-losing-domain", time.Now().Add(time.Minute))
				now := store.Now()
				if _, err := js.S.DB().ExecContext(ctx, `
					INSERT INTO legacy_effect_blockers
					  (id, effect_kind, job_id, safety_domain_id, drive_attempt_id, ordinal,
					   strategy, revision, cleanup_only, status, created_at, updated_at)
					VALUES (?, 'generic_drive', ?, ?, ?, 0, ?, ?, 1, 'unresolved', ?, ?)`,
					"ambiguous-losing-blocker", jobID, "ambiguous-losing-domain",
					identity.DriveAttemptID, identity.Strategy, identity.Revision, now, now); err != nil {
					t.Fatal(err)
				}
				checkPermit := func(t *testing.T) {
					got, err := js.GetEffectPermit(ctx, permit.ID)
					if err != nil || got == nil || got.Status != Held {
						t.Fatalf("ambiguous permit changed=%+v err=%v", got, err)
					}
					var status string
					if err := js.S.DB().QueryRowContext(ctx,
						`SELECT status FROM legacy_effect_blockers WHERE id=?`,
						"ambiguous-losing-blocker").Scan(&status); err != nil {
						t.Fatal(err)
					}
					if status != string(LegacyEffectBlockerUnresolved) {
						t.Fatalf("ambiguous blocker status=%q", status)
					}
				}
				ordinal := int64(0)
				producer := ArtifactProducerIdentity{
					Kind: GenericDrive, DriveAttemptID: identity.DriveAttemptID,
					Ordinal: &ordinal, Strategy: identity.Strategy, Revision: identity.Revision,
				}
				return producer, checkPermit
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			js := testStore(t)
			ctx := context.Background()
			jobID, candidateID := seedJobAndCandidate(t, js, "losing-failure-"+tc.name)
			authorizeEffectPermitJob(t, js, jobID)
			claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
				CandidateID: candidateID, BrowserHolderGeneration: 11,
				JobAttemptRevision: 1, InstitutionProfileRevision: 1,
				RouteRevision: 1, MaterializationKind: "browser_tab",
				LeaseUntil: time.Now().UTC().Add(time.Minute),
			})
			if err != nil {
				t.Fatal(err)
			}
			producer, check := tc.setup(ctx, js, jobID)
			_, _, _, err = js.CommitArtifactWinnerAndProducer(ctx, ArtifactWinner{
				JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
				BrowserHolderGeneration: claim.BrowserHolderGeneration,
				SHA256:                  strings.Repeat("c", 64),
			}, &producer)
			if err == nil {
				t.Fatal("invalid producer unexpectedly committed")
			}
			if _, ok, winnerErr := js.ArtifactWinner(ctx, jobID, 1); winnerErr != nil || ok {
				t.Fatalf("failed producer leaked winner: ok=%v err=%v", ok, winnerErr)
			}
			check(t)
		})
	}
}
func TestArtifactProducerForArtifactMixedEvidenceFailsClosedInEitherOrder(t *testing.T) {
	orders := []struct {
		name    string
		reverse bool
	}{
		{name: "correlated then uncorrelated"},
		{name: "uncorrelated then correlated", reverse: true},
	}
	for _, tc := range orders {
		t.Run(tc.name, func(t *testing.T) {
			js := testStore(t)
			ctx := context.Background()
			jobID := permitJob(t, js, "artifact-producer-mixed-"+strings.ReplaceAll(tc.name, " ", "-"))
			identity := driveIdentity(jobID, "artifact-producer-mixed-attempt", 0, "generic")
			permit := acquireDrive(t, js, identity, "artifact-producer-mixed-domain", time.Now().Add(time.Minute))
			now := store.Now()
			if _, err := js.S.DB().ExecContext(ctx, `
				INSERT INTO legacy_effect_blockers
				  (id, effect_kind, job_id, safety_domain_id, drive_attempt_id, ordinal,
				   strategy, revision, cleanup_only, status, created_at, updated_at)
				VALUES (?, 'generic_drive', ?, ?, ?, 0, ?, ?, 1, 'unresolved', ?, ?)`,
				"artifact-producer-mixed-blocker", jobID, "artifact-producer-mixed-domain",
				identity.DriveAttemptID, identity.Strategy, identity.Revision, now, now); err != nil {
				t.Fatal(err)
			}
			sha := strings.Repeat("d", 64)
			ordinal := int64(0)
			correlated := map[string]any{
				"filename": "mixed.pdf", "sha256": sha,
				"producer": ArtifactProducerIdentity{
					Kind: GenericDrive, DriveAttemptID: identity.DriveAttemptID,
					Ordinal: &ordinal, Strategy: identity.Strategy, Revision: identity.Revision,
				},
			}
			uncorrelated := map[string]any{
				"filename": "mixed.pdf", "sha256": sha,
			}
			events := []map[string]any{correlated, uncorrelated}
			if tc.reverse {
				events[0], events[1] = events[1], events[0]
			}
			for _, detail := range events {
				if err := js.RecordEvent(ctx, jobID, "browser.download_complete", detail); err != nil {
					t.Fatal(err)
				}
			}
			producer, err := js.ArtifactProducerForArtifact(ctx, jobID, "mixed.pdf", sha)
			if !errors.Is(err, ErrArtifactProducerAmbiguous) || producer != nil {
				t.Fatalf("producer=%+v err=%v, want typed ambiguity", producer, err)
			}
			// Model the adoption caller: ambiguity must prevent the exact
			// settlement call, so neither occupancy projection can release.
			gotPermit, err := js.GetEffectPermit(ctx, permit.ID)
			if err != nil || gotPermit == nil || gotPermit.Status != EffectPermitHeld {
				t.Fatalf("mixed evidence changed permit=%+v err=%v", gotPermit, err)
			}
			var blockerStatus string
			if err := js.S.DB().QueryRowContext(ctx,
				`SELECT status FROM legacy_effect_blockers WHERE id=?`,
				"artifact-producer-mixed-blocker").Scan(&blockerStatus); err != nil {
				t.Fatal(err)
			}
			if blockerStatus != string(LegacyEffectBlockerUnresolved) {
				t.Fatalf("mixed evidence changed blocker status=%q", blockerStatus)
			}
			if _, ok, err := js.ArtifactWinner(ctx, jobID, 1); err != nil || ok {
				t.Fatalf("mixed evidence created wrong winner: ok=%v err=%v", ok, err)
			}
		})
	}
}

func TestArtifactProducerAmbiguousPermitAndLegacyRollsBack(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	jobID, _ := seedJobAndCandidate(t, js, "winner-producer-ambiguous")
	authorizeEffectPermitJob(t, js, jobID)
	identity := driveIdentity(jobID, "ambiguous-producer-attempt", 0, "generic")
	acquireDrive(t, js, identity, "ambiguous-producer-domain", time.Now().Add(time.Minute))
	now := store.Now()
	if _, err := js.S.DB().ExecContext(ctx, `
		INSERT INTO legacy_effect_blockers
		  (id, effect_kind, job_id, safety_domain_id, drive_attempt_id, ordinal,
		   strategy, revision, cleanup_only, status, created_at, updated_at)
		VALUES (?, 'generic_drive', ?, ?, ?, 0, ?, ?, 1, 'unresolved', ?, ?)`,
		"legacy-ambiguous-producer", jobID, "ambiguous-producer-domain",
		identity.DriveAttemptID, identity.Strategy, identity.Revision, now, now); err != nil {
		t.Fatal(err)
	}
	ordinal := int64(0)
	settled, err := js.SettleArtifactProducer(ctx, jobID, ArtifactProducerIdentity{
		Kind: GenericDrive, DriveAttemptID: identity.DriveAttemptID,
		Ordinal: &ordinal, Strategy: identity.Strategy, Revision: identity.Revision,
	})
	if !errors.Is(err, ErrEffectPermitStale) || settled {
		t.Fatalf("ambiguous artifact settled=%v err=%v", settled, err)
	}
	permit, err := js.GetEffectPermitByIdentity(ctx, identity)
	if err != nil || permit == nil || permit.Status != Held {
		t.Fatalf("ambiguous permit=%+v err=%v", permit, err)
	}
	var status string
	if err := js.S.DB().QueryRowContext(ctx,
		`SELECT status FROM legacy_effect_blockers WHERE id=?`,
		"legacy-ambiguous-producer").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(LegacyEffectBlockerUnresolved) {
		t.Fatalf("ambiguous blocker status=%q", status)
	}
}

func TestArtifactWinnerRejectsStaleHolder(t *testing.T) {
	js := testStore(t)
	jobID, candidateID := seedJobAndCandidate(t, js, "winner-stale")
	ctx := context.Background()
	if _, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 9,
		JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "browser_tab", LeaseUntil: time.Now().UTC().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err := js.ClaimArtifactWinner(ctx, ArtifactWinner{
		JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
		BrowserHolderGeneration: 8, SHA256: strings.Repeat("c", 64),
	})
	if !errors.Is(err, ErrMaterializationStale) {
		t.Fatalf("stale winner = %v, want stale", err)
	}
	if _, ok, err := js.ArtifactWinner(ctx, jobID, 1); err != nil || ok {
		t.Fatalf("stale holder created winner: ok=%v err=%v", ok, err)
	}
}

func TestArtifactWinnerRejectsRevisedProfileClaim(t *testing.T) {
	js := testStore(t)
	jobID, candidateID := seedJobAndCandidate(t, js, "winner-profile-revision")
	ctx := context.Background()
	if _, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 9,
		JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "browser_tab", LeaseUntil: time.Now().UTC().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE institution_profiles SET revision=2 WHERE id=?`, "winner-profile-revision-profile"); err != nil {
		t.Fatal(err)
	}
	_, _, err := js.ClaimArtifactWinner(ctx, ArtifactWinner{
		JobID: jobID, JobAttemptRevision: 1, CandidateID: candidateID,
		BrowserHolderGeneration: 9, SHA256: strings.Repeat("d", 64),
	})
	if !errors.Is(err, ErrMaterializationStale) {
		t.Fatalf("revised profile winner = %v, want stale", err)
	}
	if _, ok, err := js.ArtifactWinner(ctx, jobID, 1); err != nil || ok {
		t.Fatalf("revised profile created winner: ok=%v err=%v", ok, err)
	}
}

func TestAuthenticationEntryLeaseSignedOutDominatesLaterWarm(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-lease-precedence")
	if _, err := js.S.DB().ExecContext(ctx, `
		UPDATE institution_profiles SET authentication_claim_id='claim-precedence'
		WHERE id='profile-lease-precedence'`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	authReturned := ProfileEvidenceObservation{
		ObservationID: "precedence-auth-return", BrowserHolderGeneration: 17,
		InstitutionProfileID: "profile-lease-precedence", InstitutionProfileRevision: 1,
		Verdict: ProfileEvidenceAuthReturned, Source: ProfileEvidenceAuthReturn,
		ProducerObservedAt: now.Format(time.RFC3339Nano),
	}
	if err := js.RecordProfileEvidence(ctx, authReturned); err != nil {
		t.Fatal(err)
	}
	lease, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-precedence", LeaseID: "lease-owner-a", OwnerID: "job-a",
		BrowserHolderGeneration: 17, LeaseUntil: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	currentEvidence, ok, err := js.CurrentProfileEvidence(ctx, "profile-lease-precedence", 1, 17)
	if err != nil || !ok {
		t.Fatalf("current auth-return evidence = %+v, ok=%v err=%v", currentEvidence, ok, err)
	}
	if err := js.ConvertAuthenticationEntryLeaseToHuman(ctx, "claim-precedence", lease.LeaseID, "job-a", 17, currentEvidence); err != nil {
		t.Fatal(err)
	}
	for _, observation := range []ProfileEvidenceObservation{
		{
			ObservationID: "precedence-signed-out", BrowserHolderGeneration: 17,
			InstitutionProfileID: "profile-lease-precedence", InstitutionProfileRevision: 1,
			Verdict: ProfileEvidenceSignedOut, Source: ProfileEvidenceProviderOutcome,
			ProducerObservedAt: now.Add(time.Second).Format(time.RFC3339Nano),
		},
		{
			ObservationID: "precedence-warm-late", BrowserHolderGeneration: 17,
			InstitutionProfileID: "profile-lease-precedence", InstitutionProfileRevision: 1,
			Verdict: ProfileEvidenceWarmVerified, Source: ProfileEvidenceProbe,
			ProducerObservedAt: now.Add(2 * time.Second).Format(time.RFC3339Nano),
		},
	} {
		if err := js.RecordProfileEvidence(ctx, observation); err != nil {
			t.Fatal(err)
		}
	}
	replacement, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-precedence", LeaseID: "lease-owner-b", OwnerID: "job-b",
		BrowserHolderGeneration: 17, LeaseUntil: now.Add(time.Minute),
	})
	if err != nil || replacement.OwnerID != "job-b" || replacement.State != AuthenticationEntryLeaseReserved {
		t.Fatalf("replacement lease = %+v, err=%v", replacement, err)
	}
}

func TestProfileEvidenceRejectsSupersededRevisionAndTombstone(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-revision-fence")
	observation := func(id string, revision int64) ProfileEvidenceObservation {
		return ProfileEvidenceObservation{
			ObservationID: id, BrowserHolderGeneration: 4,
			InstitutionProfileID: "profile-revision-fence", InstitutionProfileRevision: revision,
			Verdict: ProfileEvidenceWarmVerified, Source: ProfileEvidenceProbe,
			ProducerObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
	}
	if err := js.RecordProfileEvidence(ctx, observation("live-revision", 1)); err != nil {
		t.Fatalf("live revision evidence: %v", err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE institution_profiles SET revision=2 WHERE id='profile-revision-fence'`); err != nil {
		t.Fatal(err)
	}
	// A frame produced under revision 1 and delivered after the edit must not
	// become revision-1 evidence again, and must never be promoted to 2.
	if err := js.RecordProfileEvidence(ctx, observation("delayed-old-revision", 1)); !errors.Is(err, ErrProfileEvidenceStale) {
		t.Fatalf("superseded revision evidence = %v, want stale", err)
	}
	// A lost-response replay of the committed revision-1 frame is stale too:
	// the fence runs before the idempotency lookup, so a caller never acts on
	// evidence for a superseded identity just because its first write landed.
	if err := js.RecordProfileEvidence(ctx, observation("live-revision", 1)); !errors.Is(err, ErrProfileEvidenceStale) {
		t.Fatalf("replay after revision edit = %v, want stale", err)
	}
	if err := js.RecordProfileEvidence(ctx, observation("current-revision", 2)); err != nil {
		t.Fatalf("current revision evidence: %v", err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE institution_profiles SET tombstoned_at='2026-01-02T00:00:00Z' WHERE id='profile-revision-fence'`); err != nil {
		t.Fatal(err)
	}
	if err := js.RecordProfileEvidence(ctx, observation("after-tombstone", 2)); !errors.Is(err, ErrProfileEvidenceStale) {
		t.Fatalf("tombstoned profile evidence = %v, want stale", err)
	}
}

func TestGenerationFenceReleasesBoundHumanSlotUnlessInstitutionalEffectIsUnresolved(t *testing.T) {
	for _, tc := range []struct {
		name         string
		permitStatus string
		wantReleased bool
	}{
		{name: "no permit", wantReleased: true},
		{name: "settled permit", permitStatus: "settled", wantReleased: true},
		{name: "held permit", permitStatus: "held"},
		{name: "unknown completion", permitStatus: "unknown_completion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			js := testStore(t)
			ctx := context.Background()
			jobID, candidateID := seedJobAndCandidate(t, js, "fenced-slot")
			now := time.Now().UTC()
			claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
				CandidateID: candidateID, BrowserHolderGeneration: 7, JobAttemptRevision: 1,
				InstitutionProfileRevision: 1, RouteRevision: 1, MaterializationKind: "browser_tab",
				LeaseUntil: now.Add(time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
				AuthenticationClaimID: "claim-fenced-slot", LeaseID: "lease-fenced-slot",
				OwnerID: jobID, BrowserHolderGeneration: 7, LeaseUntil: now.Add(time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
			if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx,
				"claim-fenced-slot", jobID, 7, claim.BindingID, 9); err != nil {
				t.Fatal(err)
			}
			if _, err := js.S.DB().ExecContext(ctx,
				`UPDATE authentication_entry_leases SET state='human', human_owner_id=?, lease_until=NULL
				 WHERE authentication_claim_id='claim-fenced-slot'`, jobID); err != nil {
				t.Fatal(err)
			}
			if tc.permitStatus != "" {
				if _, err := js.S.DB().ExecContext(ctx, `
					INSERT INTO effect_permits
					  (id, job_id, job_attempt_revision, browser_holder_generation, safety_domain_id, effect_kind,
					   claim_id, binding_id, effect_ordinal, institutional_request_id, status, lease_until, created_at, updated_at)
					VALUES ('permit-fenced-slot', ?, 1, 7, 'domain-fenced-slot', 'institutional',
					        ?, ?, 1, 'request-fenced-slot', ?, ?, ?, ?)`,
					jobID, claim.ID, claim.BindingID, tc.permitStatus,
					now.Add(time.Minute).Format(time.RFC3339Nano), store.Now(), store.Now()); err != nil {
					t.Fatal(err)
				}
			}
			count, err := js.AbandonStaleMaterializations(ctx, 8)
			if err != nil {
				t.Fatal(err)
			}
			lease, ok, err := js.GetAuthenticationEntryLease(ctx, "claim-fenced-slot")
			if err != nil || !ok {
				t.Fatalf("lease=%+v found=%v err=%v", lease, ok, err)
			}
			gotClaim, err := js.GetMaterializationClaim(ctx, claim.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantReleased {
				// The occupancy ends at once, but the fenced session never
				// reported its tab, so the entry waits for the current
				// holder's reconcile (or the bounded fallback) before anyone
				// else may take it.
				if count != 1 || gotClaim.Phase != "abandoned" ||
					lease.State != AuthenticationEntryLeaseExpired || lease.OwnerBindingID != claim.BindingID ||
					lease.LeaseUntil == "" {
					t.Fatalf("fenced claim=%+v count=%d lease=%+v; want abandoned and waiting on its surface",
						gotClaim, count, lease)
				}
				if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
					AuthenticationClaimID: "claim-fenced-slot", LeaseID: "lease-next", OwnerID: "job-next",
					BrowserHolderGeneration: 8, LeaseUntil: now.Add(time.Minute),
				}); !errors.Is(err, ErrAuthenticationEntryLeaseBusy) {
					t.Fatalf("reserve before the reconcile err=%v, want busy", err)
				}
				if freed, err := js.SettleFencedEntrySurfaces(ctx, nil, true, time.Now().UTC()); err != nil || freed != 1 {
					t.Fatalf("reconcile without the tab freed %d, %v; want 1", freed, err)
				}
				if lease, _, err := js.GetAuthenticationEntryLease(ctx, "claim-fenced-slot"); err != nil ||
					lease.OwnerBindingID != "" || lease.OwnerTabHint != nil || lease.LeaseUntil != "" {
					t.Fatalf("lease after the reconcile = %+v, %v; want free", lease, err)
				}
			} else if count != 0 || gotClaim.Phase != "claimed" ||
				lease.State != AuthenticationEntryLeaseHuman || lease.OwnerBindingID != claim.BindingID {
				t.Fatalf("protected claim=%+v count=%d lease=%+v; want live claim and held slot",
					gotClaim, count, lease)
			}
		})
	}
}

// The sweep remains a backstop for slots stranded by a path that did not
// release a binding when its claim was abandoned (measured live 2026-09-23:
// a claim abandoned outside the fence left the institution held with six
// opened papers queued). A terminal claim cannot be in flight, so the slot
// is released at once; only §4.5's held institutional effect outranks that.
// A parked owner cannot use the terminal-owner sweep.
func TestExpireStrandedBoundAuthenticationEntryLeasesFreesLegacySlot(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	jobID, candidateID := seedJobAndCandidate(t, js, "stranded-slot")
	authorizeEffectPermitJob(t, js, jobID)
	now := time.Now().UTC()
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 7, JobAttemptRevision: 1,
		InstitutionProfileRevision: 1, RouteRevision: 1, MaterializationKind: "browser_tab",
		LeaseUntil: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-stranded-slot", LeaseID: "lease-stranded", OwnerID: jobID,
		BrowserHolderGeneration: 7, LeaseUntil: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx,
		"claim-stranded-slot", jobID, 7, claim.BindingID, 1); err != nil {
		t.Fatal(err)
	}
	// The live shape: bound, human-paced, no deadline at all.
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE authentication_entry_leases SET state='human', human_owner_id=?, lease_until=NULL
		  WHERE authentication_claim_id='claim-stranded-slot'`, jobID); err != nil {
		t.Fatal(err)
	}

	// A live claim keeps its institution, however late the sweep runs.
	late := now.Add(StrandedBoundEntryGrace + time.Hour)
	if freed, err := js.ExpireStrandedBoundAuthenticationEntryLeases(ctx, late); err != nil || freed != 0 {
		t.Fatalf("swept a live surface's slot: freed=%d err=%v", freed, err)
	}

	// Recreate a legacy stranded binding without running the fixed fence path.
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE materialization_claims SET phase='abandoned', updated_at=? WHERE id=?`,
		store.Now(), claim.ID); err != nil {
		t.Fatal(err)
	}
	stranded, ok, err := js.GetAuthenticationEntryLease(ctx, "claim-stranded-slot")
	if err != nil || !ok || stranded.State != AuthenticationEntryLeaseHuman ||
		stranded.OwnerBindingID != claim.BindingID || stranded.LeaseUntil != "" {
		t.Fatalf("legacy stranded lease = %+v ok=%v err=%v; want human with a bound owner",
			stranded, ok, err)
	}

	// §4.5 outranks the terminal claim: an in-flight institutional effect keeps
	// the slot, however late the sweep runs.
	if _, err := js.S.DB().ExecContext(ctx, `
		INSERT INTO effect_permits
		  (id, job_id, job_attempt_revision, browser_holder_generation, safety_domain_id, effect_kind,
		   claim_id, binding_id, effect_ordinal, institutional_request_id, status, lease_until, created_at, updated_at)
		VALUES ('permit-stranded-slot', ?, 1, 7, 'domain-stranded-slot', 'institutional',
		        ?, ?, 1, 'institutional-request-stranded-slot', 'held', ?, ?, ?)`,
		jobID, claim.ID, claim.BindingID, now.Add(time.Minute).Format(time.RFC3339Nano),
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if freed, err := js.ExpireStrandedBoundAuthenticationEntryLeases(ctx, late); err != nil || freed != 0 {
		t.Fatalf("swept a slot whose institutional effect is in flight: freed=%d err=%v", freed, err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE effect_permits SET status='settled' WHERE id='permit-stranded-slot'`); err != nil {
		t.Fatal(err)
	}

	// Nothing in flight and the claim already abandoned: released inside the
	// grace, not 30 minutes later.
	if freed, err := js.ExpireStrandedBoundAuthenticationEntryLeases(ctx, now.Add(time.Minute)); err != nil || freed != 1 {
		t.Fatalf("stranded slot with a terminal claim: freed=%d err=%v, want 1 at once", freed, err)
	}
	// Freed for real, and the sweep is idempotent.
	next, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-stranded-slot", LeaseID: "lease-stranded-next", OwnerID: "job-next",
		BrowserHolderGeneration: 8, LeaseUntil: late.Add(time.Minute),
	})
	if err != nil || next.OwnerID != "job-next" {
		t.Fatalf("reserve after release = %+v, %v", next, err)
	}
	if freed, err := js.ExpireStrandedBoundAuthenticationEntryLeases(ctx, late); err != nil || freed != 0 {
		t.Fatalf("sweep is not idempotent: freed=%d err=%v", freed, err)
	}
}

// The property that makes the grace safe, and the one it does NOT have.
//
// Safe: while papio is still driving a sign-in, the claim sits in a live phase
// and the first guard blocks the sweep outright, however late it runs. The
// sweep only ever reaches a binding whose claim is ALREADY abandoned, so it
// takes nothing from a paper the fence had not already re-parked.
//
// Not safe, and deliberately accepted: a researcher on a quiet MFA or OTP
// prompt after a worker reconnect has an abandoned claim and a live sign-in,
// and the extension's wall/login latches fire once per occurrence, so typing a
// code emits nothing. Renewal only exists for a `reserved` lease, so a
// converted `human` one goes quiet for 30 minutes and loses the slot to a
// sibling paper. Their sign-in still lands in their own browser; what they lose
// is the slot, which the fence had already orphaned.
// A renewal that comes from production rather than from the test's own hand.
// §4.5's human-paced renewal belongs to the RESERVED phase, not the human one:
// ApplyClaimObservation rejects wall_observed/login_started/mfa/challenge
// unless the lease is still `reserved` (claim_observation_apply.go's "no live
// reserved entry for this owner"). An earlier version of this test wrote
// updated_at with a raw UPDATE, so it asserted that the sweep respects a
// renewal without proving any renewal exists — it stayed green even with the
// renewal deleted from the reserve path. This drives the real reducer.
//
// It also pins the `reserved` arm of the sweep's state guard: with 'reserved'
// removed from that IN list, the release at the end never happens.
func TestStrandedBoundLeaseGraceRestartsOnObservedProgress(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	jobID, candidateID := seedJobAndCandidate(t, js, "stranded-renew")
	now := time.Now().UTC()
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, BrowserHolderGeneration: 7, JobAttemptRevision: 1,
		InstitutionProfileRevision: 1, RouteRevision: 1, MaterializationKind: "browser_tab",
		LeaseUntil: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
		AuthenticationClaimID: "claim-stranded-renew", LeaseID: "lease-renew", OwnerID: jobID,
		BrowserHolderGeneration: 7, LeaseUntil: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx,
		"claim-stranded-renew", jobID, 7, claim.BindingID, 1); err != nil {
		t.Fatal(err)
	}
	// A bound reservation can have no deadline, leaving the grace sweep as
	// a backstop if older code failed to retire the entry.
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE authentication_entry_leases SET lease_until=NULL
		  WHERE authentication_claim_id='claim-stranded-renew'`); err != nil {
		t.Fatal(err)
	}
	// Recreate an abandoned claim from older code with its lease still bound.
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE materialization_claims SET phase='abandoned', updated_at=? WHERE id=?`,
		store.Now(), claim.ID); err != nil {
		t.Fatal(err)
	}
	// Age both rows past the grace, so the sweep would fire on the next pass.
	stale := now.Add(-StrandedBoundEntryGrace - time.Minute).Format(time.RFC3339Nano)
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE authentication_entry_leases SET updated_at=?
		  WHERE authentication_claim_id='claim-stranded-renew'`, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE materialization_claims SET updated_at=? WHERE id=?`, stale, claim.ID); err != nil {
		t.Fatal(err)
	}

	// One real observation of the researcher still working through the wall.
	applied, err := js.ApplyClaimObservation(ctx, ApplyClaimObservationInput{
		JobID: jobID, AuthenticationClaimID: "claim-stranded-renew", BindingID: claim.BindingID,
		ObservationID: "obs-stranded-renew", GateOccurrenceID: "gate-stranded-renew",
		EventKind: "wall_observed", EventOrdinal: 1,
		FrameGeneration: 8, Generation: 8,
		LeaseUntil: now.Add(time.Minute), Now: now,
	})
	if err != nil || applied.Outcome != "applied" {
		t.Fatalf("wall_observed = %+v err=%v; want applied, so the renewal under test really ran",
			applied, err)
	}

	// Production moved updated_at, so the aged row is no longer stale.
	if freed, err := js.ExpireStrandedBoundAuthenticationEntryLeases(ctx,
		now.Add(time.Minute)); err != nil || freed != 0 {
		t.Fatalf("swept a sign-in that had just reported progress: freed=%d err=%v", freed, err)
	}

	// §4.5 outranks the timer in BOTH unresolved permit states, not just
	// `held`: an effect whose completion is unknown must keep the entry.
	if _, err := js.S.DB().ExecContext(ctx, `
		INSERT INTO effect_permits
		  (id, job_id, job_attempt_revision, browser_holder_generation, safety_domain_id, effect_kind,
		   claim_id, binding_id, effect_ordinal, institutional_request_id, status, lease_until, created_at, updated_at)
		VALUES ('permit-stranded-renew', ?, 1, 7, 'domain-stranded-renew', 'institutional',
		        ?, ?, 1, 'institutional-request-stranded-renew', 'unknown_completion', ?, ?, ?)`,
		jobID, claim.ID, claim.BindingID, now.Add(time.Minute).Format(time.RFC3339Nano),
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if freed, err := js.ExpireStrandedBoundAuthenticationEntryLeases(ctx,
		now.Add(StrandedBoundEntryGrace+2*time.Minute)); err != nil || freed != 0 {
		t.Fatalf("swept a slot whose effect completion is unknown: freed=%d err=%v", freed, err)
	}
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE effect_permits SET status='settled' WHERE id='permit-stranded-renew'`); err != nil {
		t.Fatal(err)
	}

	// A grace after the renewal, with nothing further reported: released.
	if freed, err := js.ExpireStrandedBoundAuthenticationEntryLeases(ctx,
		now.Add(StrandedBoundEntryGrace+2*time.Minute)); err != nil || freed != 1 {
		t.Fatalf("silent since the renewal: freed=%d err=%v, want 1", freed, err)
	}
}

// A claim_observation auth_returned that arrives after its lease already
// settled is a late return, not a forgery: the parallel legacy auth_returned
// frame (or an earlier applied observation) already promoted the entry, so
// there is nothing left to promote — but the return itself still happened
// and the claim is still live. Rejecting it discards drive evidence the
// follow-up paths read, which is how two live UNE Primo sign-ins stranded on
// 2026-09-23 with "no live reserved entry for this owner" while their tabs
// stood on the provider.
//
// The late path records evidence and journals the observation without
// touching the lease: it grants no slot (a rejected observation must never
// grant one), it only stops discarding facts.
func TestAuthReturnedLateReturnAppliesAfterLeaseSettles(t *testing.T) {
	ctx := context.Background()

	seed := func(t *testing.T, prefix string) (*Store, string, *MaterializationClaim, string) {
		t.Helper()
		js := testStore(t)
		jobID, candidateID := seedJobAndCandidate(t, js, prefix)
		claimID := prefix + "-profile-claim"
		now := time.Now().UTC()
		claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
			CandidateID: candidateID, BrowserHolderGeneration: 7, JobAttemptRevision: 1,
			InstitutionProfileRevision: 1, RouteRevision: 1, MaterializationKind: "browser_tab",
			LeaseUntil: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := js.S.DB().ExecContext(ctx,
			`UPDATE materialization_claims SET phase='navigated' WHERE id=?`, claim.ID); err != nil {
			t.Fatal(err)
		}
		if err := js.UpsertHumanGateObservation(ctx, HumanGateObservation{
			ID: "gate-" + prefix, GateType: HumanGateLogin,
			ScopeClass: string(HumanGateScopeAuthenticationClaim), ScopeKey: claimID,
			ObservationRevision: 1, Status: HumanGateOpen, DetailJSON: `{}`,
		}); err != nil {
			t.Fatal(err)
		}
		return js, jobID, claim, claimID
	}
	promote := func(t *testing.T, js *Store, prefix, claimID, leaseID, ownerID string) {
		t.Helper()
		now := time.Now().UTC()
		evidence := ProfileEvidenceObservation{
			ObservationID: "evidence-" + prefix + "-seed", BrowserHolderGeneration: 7,
			InstitutionProfileID: prefix + "-profile", InstitutionProfileRevision: 1,
			Verdict: ProfileEvidenceAuthReturned, Source: ProfileEvidenceAuthReturn,
			ProducerObservedAt: now.Add(-time.Second).Format(time.RFC3339Nano),
			DaemonReceivedAt:   now.Format(time.RFC3339Nano),
		}
		if err := js.RecordProfileEvidence(ctx, evidence); err != nil {
			t.Fatal(err)
		}
		if err := js.ConvertAuthenticationEntryLeaseToHuman(ctx, claimID, leaseID, ownerID, 7, evidence); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(t *testing.T, js *Store, jobID, claimID, bindingID, prefix string) ApplyClaimObservationResult {
		t.Helper()
		now := time.Now().UTC()
		applied, err := js.ApplyClaimObservation(ctx, ApplyClaimObservationInput{
			JobID: jobID, AuthenticationClaimID: claimID, BindingID: bindingID,
			ObservationID: "obs-" + prefix, GateOccurrenceID: "gate-" + prefix,
			EventKind: "auth_returned", EventOrdinal: 0,
			FrameGeneration: 7, Generation: 7,
			AuthReturnedEvidenceObservationID: "evidence-" + prefix,
			LeaseUntil:                        now.Add(time.Minute), Now: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		return applied
	}
	count := func(t *testing.T, js *Store, query, id string) int {
		t.Helper()
		var n int
		if err := js.S.DB().QueryRowContext(ctx, query, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	assertRecordedLive := func(t *testing.T, js *Store, jobID, claimID, claimRowID, prefix string) {
		t.Helper()
		if n := count(t, js, `SELECT COUNT(*) FROM profile_evidence WHERE observation_id=?`, "evidence-"+prefix); n != 1 {
			t.Fatalf("late auth_returned recorded %d evidence rows, want 1", n)
		}
		if n := count(t, js, `SELECT COUNT(*) FROM claim_observation_journal WHERE observation_id=?`, "obs-"+prefix); n != 1 {
			t.Fatalf("late auth_returned journaled %d rows, want 1", n)
		}
		var phase string
		if err := js.S.DB().QueryRowContext(ctx, `SELECT phase FROM materialization_claims WHERE id=?`, claimRowID).Scan(&phase); err != nil || phase != "navigated" {
			t.Fatalf("claim phase=%q err=%v; the late return must leave a live claim alone", phase, err)
		}
	}

	t.Run("human lease for this owner", func(t *testing.T) {
		js, jobID, claim, claimID := seed(t, "late-human")
		now := time.Now().UTC()
		if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
			AuthenticationClaimID: claimID, LeaseID: "lease-late-human", OwnerID: jobID,
			BrowserHolderGeneration: 7, LeaseUntil: now.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		promote(t, js, "late-human", claimID, "lease-late-human", jobID)
		applied := apply(t, js, jobID, claimID, claim.BindingID, "late-human")
		if applied.Outcome != "applied" {
			t.Fatalf("late auth_returned on a human lease = %+v; want applied", applied)
		}
		if applied.OwnerJobID != jobID {
			t.Fatalf("late auth_returned attributed to %q, want %q", applied.OwnerJobID, jobID)
		}
		assertRecordedLive(t, js, jobID, claimID, claim.ID, "late-human")
		lease, ok, err := js.GetAuthenticationEntryLease(ctx, claimID)
		if err != nil || !ok || lease.State != AuthenticationEntryLeaseHuman ||
			lease.HumanOwnerID != jobID || lease.LeaseID != "lease-late-human" {
			t.Fatalf("late return mutated the settled lease: %+v ok=%v err=%v", lease, ok, err)
		}
	})

	t.Run("expired lease owned by this owner", func(t *testing.T) {
		js, jobID, claim, claimID := seed(t, "late-expired")
		now := time.Now().UTC()
		if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
			AuthenticationClaimID: claimID, LeaseID: "lease-late-expired", OwnerID: jobID,
			BrowserHolderGeneration: 7, LeaseUntil: now.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := js.ExpireAuthenticationEntryLease(ctx, claimID, 7, "lease-late-expired", ClaimReleaseReservationDeadline); err != nil {
			t.Fatal(err)
		}
		applied := apply(t, js, jobID, claimID, claim.BindingID, "late-expired")
		if applied.Outcome != "applied" {
			t.Fatalf("late auth_returned on an expired lease = %+v; want applied", applied)
		}
		assertRecordedLive(t, js, jobID, claimID, claim.ID, "late-expired")
		lease, ok, err := js.GetAuthenticationEntryLease(ctx, claimID)
		if err != nil || !ok || lease.State != AuthenticationEntryLeaseExpired || lease.OwnerID != jobID {
			t.Fatalf("late return resurrected the expired lease: %+v ok=%v err=%v", lease, ok, err)
		}
	})

	t.Run("settled lease for another owner stays rejected", func(t *testing.T) {
		js, jobID, claim, claimID := seed(t, "late-stranger")
		now := time.Now().UTC()
		if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
			AuthenticationClaimID: claimID, LeaseID: "lease-late-stranger", OwnerID: "job-stranger",
			BrowserHolderGeneration: 7, LeaseUntil: now.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		promote(t, js, "late-stranger", claimID, "lease-late-stranger", "job-stranger")
		applied := apply(t, js, jobID, claimID, claim.BindingID, "late-stranger")
		if applied.Outcome != "rejected" {
			t.Fatalf("auth_returned against another owner's human lease = %+v; want rejected", applied)
		}
		if n := count(t, js, `SELECT COUNT(*) FROM claim_observation_journal WHERE observation_id=?`, "obs-late-stranger"); n != 0 {
			t.Fatalf("rejected observation journaled %d rows, want 0", n)
		}
	})
}

// TestRetireAuthenticationEntryLeaseAfterOwnerCloseFencesOnBinding covers
// owner_closed's lease-side effect in its owning package. Only
// internal/browser exercised it, so a regression could strand a dead sign-in
// slot — blocking every sibling at that institution — or clear another
// binding's occupancy, while this package stayed green.
func TestRetireAuthenticationEntryLeaseAfterOwnerCloseFencesOnBinding(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	seedInstitutionProfile(t, js, "profile-retire")
	if _, err := js.S.DB().ExecContext(ctx,
		`UPDATE institution_profiles SET authentication_claim_id='claim-retire' WHERE id='profile-retire'`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	evidence := ProfileEvidenceObservation{
		ObservationID: "retire-evidence", BrowserHolderGeneration: 7,
		InstitutionProfileID: "profile-retire", InstitutionProfileRevision: 1,
		Verdict: ProfileEvidenceAuthReturned, Source: ProfileEvidenceAuthReturn,
		ProducerObservedAt: now.Add(-time.Second).Format(time.RFC3339Nano),
		DaemonReceivedAt:   now.Format(time.RFC3339Nano),
	}
	if err := js.RecordProfileEvidence(ctx, evidence); err != nil {
		t.Fatal(err)
	}

	reserve := func(t *testing.T, leaseID, ownerID, bindingID string) {
		t.Helper()
		if _, err := js.ReserveAuthenticationEntryLease(ctx, AuthenticationEntryLeaseInput{
			AuthenticationClaimID: "claim-retire", LeaseID: leaseID, OwnerID: ownerID,
			BrowserHolderGeneration: 7, LeaseUntil: now.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := js.SetAuthenticationEntryLeaseOwnerBinding(ctx, "claim-retire", ownerID, 7, bindingID, 41); err != nil {
			t.Fatal(err)
		}
	}

	// An empty fence is a caller error, never a wildcard update.
	if err := js.RetireAuthenticationEntryLeaseAfterOwnerClose(ctx, "claim-retire", "", now); err == nil {
		t.Fatal("empty binding fence was accepted; want a refusal")
	}

	// A reserved occupancy: every durable field of the occupancy is cleared and
	// the lease drops to expired so a later request opens a fresh cycle.
	reserve(t, "lease-reserved", "job-reserved", "binding-reserved")
	if err := js.RetireAuthenticationEntryLeaseAfterOwnerClose(ctx, "claim-retire", "binding-reserved", now); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := js.GetAuthenticationEntryLease(ctx, "claim-retire")
	if err != nil || !ok {
		t.Fatalf("lease after reserved retirement = ok %v, %v", ok, err)
	}
	if lease.State != AuthenticationEntryLeaseExpired || lease.LeaseUntil != "" ||
		lease.OwnerBindingID != "" || lease.OwnerTabHint != nil || lease.EntitledAt != "" {
		t.Fatalf("retired reserved lease = %+v; want expired with no occupancy", lease)
	}

	// A human occupancy carrying entitlement: same retirement, and entitled_at
	// must not survive, or a sibling would resume on a dead sign-in.
	reserve(t, "lease-human", "job-human", "binding-human")
	if err := js.ConvertAuthenticationEntryLeaseToHuman(ctx, "claim-retire", "lease-human", "job-human", 7, evidence); err != nil {
		t.Fatal(err)
	}
	if err := js.MarkAuthenticationEntryLeaseEntitled(ctx, "claim-retire", "lease-human", "job-human", 7,
		now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if entitled, _, err := js.GetAuthenticationEntryLease(ctx, "claim-retire"); err != nil || entitled.EntitledAt == "" {
		t.Fatalf("entitled human lease = %+v, %v; want entitled_at set before retirement", entitled, err)
	}

	// A stale binding must not mutate the live occupancy at all.
	before, _, err := js.GetAuthenticationEntryLease(ctx, "claim-retire")
	if err != nil {
		t.Fatal(err)
	}
	if err := js.RetireAuthenticationEntryLeaseAfterOwnerClose(ctx, "claim-retire", "binding-reserved", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	after, _, err := js.GetAuthenticationEntryLease(ctx, "claim-retire")
	if err != nil {
		t.Fatal(err)
	}
	// OwnerTabHint is a fresh pointer per read, so compare the values.
	if before.OwnerTabHint != nil && after.OwnerTabHint != nil && *before.OwnerTabHint == *after.OwnerTabHint {
		before.OwnerTabHint, after.OwnerTabHint = nil, nil
	}
	if *after != *before {
		t.Fatalf("stale binding mutated the live lease: before %+v after %+v", before, after)
	}

	if err := js.RetireAuthenticationEntryLeaseAfterOwnerClose(ctx, "claim-retire", "binding-human", now); err != nil {
		t.Fatal(err)
	}
	lease, ok, err = js.GetAuthenticationEntryLease(ctx, "claim-retire")
	if err != nil || !ok {
		t.Fatalf("lease after human retirement = ok %v, %v", ok, err)
	}
	if lease.State != AuthenticationEntryLeaseExpired || lease.LeaseUntil != "" ||
		lease.OwnerBindingID != "" || lease.OwnerTabHint != nil || lease.EntitledAt != "" {
		t.Fatalf("retired human lease = %+v; want expired with no occupancy or entitlement", lease)
	}
}
