// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/hook"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/resolver"
	"papio/internal/store"
	"papio/internal/work"
)

// prepareValidatedPublication journals a validated main PDF for a job in
// validating, as validateCandidate leaves it when promotion has not finished.
// leaseOwner, when set, binds the journal to a lease that has since ended, as
// a browser adoption that died does.
func prepareValidatedPublication(t *testing.T, svc *Service, jobs *job.Store, name, leaseOwner string) (row *job.Row, body []byte, tempPath, dest string) {
	t.Helper()
	row, candidate, body, tempPath, sha := seedValidatingCandidate(t, svc, jobs, "wr_"+name, name, name)
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	candidateID := candidate.ID
	var owner *string
	if leaseOwner != "" {
		owner = &leaseOwner
		if claimed, err := jobs.Claim(context.Background(), row.ID, leaseOwner, time.Minute); err != nil || claimed == nil {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		defer func() {
			if err := jobs.Release(context.Background(), row.ID, leaseOwner); err != nil {
				t.Fatal(err)
			}
		}()
	}
	if err := jobs.PreparePublication(context.Background(), job.PublicationInput{
		ID: "publication_" + name, JobID: row.ID, CandidateID: &candidateID,
		Role: job.PublicationRoleMain, SHA256: sha, QuarantinePath: tempPath, LeaseOwner: owner,
		Artifact: job.Artifact{
			SHA256: sha, SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
		},
		FromState: job.StateValidating, ToState: job.StateReady,
		TransitionDetail: map[string]any{"candidate_id": candidate.ID, "sha256": sha},
	}); err != nil {
		t.Fatal(err)
	}
	return row, body, tempPath, dest
}

// Deferring a publication parks its validating job in retry_wait, but the
// journal still records the validating -> ready transition. Once the
// filesystem heals, every recovery path must finalize that same intent; a
// conflict here stopped the worker and then every later daemon start.
func TestDeferredPublicationFinalizesAfterFilesystemHeals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		owner   string
		recover func(context.Context, *Service, *job.Store, string) error
	}{
		{"startup", "", func(ctx context.Context, svc *Service, _ *job.Store, _ string) error {
			return svc.RecoverPreparedPublications(ctx)
		}},
		{"maintenance", "", func(ctx context.Context, svc *Service, _ *job.Store, _ string) error {
			return svc.PreparedPublicationRecovery().RunDue(ctx)
		}},
		{"jobs retry", "", func(ctx context.Context, svc *Service, jobs *job.Store, id string) error {
			if err := jobs.Retry(ctx, id); err != nil {
				t.Fatal(err)
			}
			return svc.RecoverPreparedPublications(ctx)
		}},
		{"startup after adoption", "adopter", func(ctx context.Context, svc *Service, _ *job.Store, _ string) error {
			return svc.RecoverPreparedPublications(ctx)
		}},
		{"worker", "", func(ctx context.Context, svc *Service, jobs *job.Store, id string) error {
			svc.Fetch = fakeDownload(new(int))
			svc.Validate = passValidation()
			row, err := jobs.Claim(ctx, id, "deferral-worker", time.Minute)
			if err != nil || row == nil {
				t.Fatalf("claim = %+v, %v; want the parked job", row, err)
			}
			return svc.Process(ctx, row)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, jobs := newTestService(t)
			row, _, _, dest := prepareValidatedPublication(t, svc, jobs, "deferral_heals", tc.owner)
			// A directory at the destination makes its presence unknown.
			if err := os.MkdirAll(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
				t.Fatalf("deferral: %v", err)
			}
			if parked, err := jobs.Get(ctx, row.ID); err != nil || parked.State != job.StateRetryWait {
				t.Fatalf("parked = %+v, %v; want retry_wait", parked, err)
			}
			if err := os.Remove(dest); err != nil {
				t.Fatal(err)
			}
			makeRetryDue(t, jobs, row.ID)
			if err := tc.recover(ctx, svc, jobs, row.ID); err != nil {
				t.Fatalf("recovery after the filesystem heals: %v", err)
			}
			if got, err := jobs.Get(ctx, row.ID); err != nil || got.State != job.StateReady {
				t.Fatalf("job = %+v, %v; want ready", got, err)
			}
			if prepared, err := jobs.PreparedPublications(ctx, row.ID); err != nil || len(prepared) != 0 {
				t.Fatalf("journal = %+v, %v; want it consumed", prepared, err)
			}
		})
	}
}

// One publication whose bytes cannot be promoted (here a quarantine file cut
// short by a power loss) must not stop daemon startup, nor the recovery of the
// publications after it.
func TestRecoverPreparedPublicationsSurvivesUnpromotableQuarantine(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	broken, body, tempPath, _ := prepareValidatedPublication(t, svc, jobs, "unpromotable", "")
	healthy, _, _, _ := prepareValidatedPublication(t, svc, jobs, "promotable", "")
	if err := os.WriteFile(tempPath, body[:len(body)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Errorf("startup recovery stopped on one unpromotable file: %v", err)
	}
	if got, err := jobs.Get(ctx, healthy.ID); err != nil || got.State != job.StateReady {
		t.Errorf("healthy job = %+v, %v; want ready", got, err)
	}
	if prepared, err := jobs.PreparedPublications(ctx, broken.ID); err != nil || len(prepared) != 1 {
		t.Errorf("broken journal = %+v, %v; want it kept", prepared, err)
	}
	parked, err := jobs.Get(ctx, broken.ID)
	if err != nil || parked.State != job.StateRetryWait || parked.RetryAt == "" {
		t.Fatalf("broken job = %+v, %v; want retry_wait with a backoff", parked, err)
	}

	// The worker that picks the job up after the backoff must defer it too.
	makeRetryDue(t, jobs, broken.ID)
	svc.Fetch = fakeDownload(new(int))
	svc.Validate = passValidation()
	claimed, err := jobs.Claim(ctx, broken.ID, "worker", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if err := svc.Process(ctx, claimed); err != nil {
		t.Errorf("the worker stopped on one unpromotable file: %v", err)
	}

	// With the bytes back, the same journal completes.
	if err := os.WriteFile(tempPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := jobs.Get(ctx, broken.ID); err != nil || got.State != job.StateReady {
		t.Fatalf("job = %+v, %v; want ready once its bytes are back", got, err)
	}
}

// A publication this pass cannot settle must not park the job of a live
// worker, whose lease the park would clear.
func TestRecoverPreparedPublicationsLeavesLeasedJobAlone(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	row, body, tempPath, _ := prepareValidatedPublication(t, svc, jobs, "leased", "")
	if err := os.WriteFile(tempPath, body[:len(body)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if claimed, err := jobs.Claim(ctx, row.ID, "live-worker", time.Minute); err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
		t.Errorf("maintenance: %v", err)
	}
	if got, err := jobs.Get(ctx, row.ID); err != nil || got.State != job.StateValidating || got.LeaseOwner != "live-worker" {
		t.Fatalf("job = %+v, %v; want it still validating under its worker", got, err)
	}
}

// A journal whose own bytes are gone cannot be discarded while another job's
// acquisition edge owns the digest, even when that artifact file is gone too.
// The refusal keeps the metadata, and it must not stop daemon startup.
func TestRecoverPreparedPublicationsSurvivesDiscardRefusal(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	owner, body, _, dest := prepareValidatedPublication(t, svc, jobs, "shared_digest", "")
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := jobs.Get(ctx, owner.ID); err != nil || got.State != job.StateReady {
		t.Fatalf("owner = %+v, %v; want ready", got, err)
	}
	row, candidate, _, tempPath, _ := seedValidatingCandidate(t, svc, jobs, "wr_shared_digest_second", "second", "shared_digest")
	candidateID := candidate.ID
	if err := jobs.PreparePublication(ctx, job.PublicationInput{
		ID: "publication_shared_digest_second", JobID: row.ID, CandidateID: &candidateID,
		Role: job.PublicationRoleMain, SHA256: filepath.Base(strings.TrimSuffix(dest, ".pdf")), QuarantinePath: tempPath,
		Artifact: job.Artifact{
			SHA256: filepath.Base(strings.TrimSuffix(dest, ".pdf")), SizeBytes: int64(len(body)), MIME: "application/pdf", PageCount: 1, Path: dest, IdentityResult: "pass",
		},
		FromState: job.StateValidating, ToState: job.StateReady,
		TransitionDetail: map[string]any{"candidate_id": candidate.ID},
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{tempPath, dest} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.RecoverPreparedPublications(ctx); err != nil {
		t.Fatalf("startup recovery stopped on one refused discard: %v", err)
	}
	if prepared, err := jobs.PreparedPublications(ctx, row.ID); err != nil || len(prepared) != 1 {
		t.Fatalf("journal = %+v, %v; want it kept", prepared, err)
	}
}

// The worker's own first promotion failure defers the publication instead of
// ending the worker, stays visible to doctor, and logs only once.
func TestProcessDefersItsOwnUnpromotablePublication(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.Resolvers = []ResolverEntry{{
		Adapter: &fakeResolver{name: "fixture", cands: []resolver.Candidate{
			conclusiveQueueCandidate("https://example.test/first-promotion.pdf", 1),
		}},
		Policy: svc.Config.Sources["fixture"],
	}}
	id, err := svc.Submit(ctx, doiRequest("wr_first_promotion"))
	if err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var sha string
	svc.Fetch = fakeDownload(new(int))
	svc.Validate = func(ctx context.Context, path, hint string, target work.Work) (pdf.ValidationReport, error) {
		// A directory at the destination makes promotion fail.
		body, err := os.ReadFile(path)
		if err != nil {
			return pdf.ValidationReport{}, err
		}
		sum := sha256.Sum256(body)
		sha = hex.EncodeToString(sum[:])
		dest, err := svc.Artifacts.ArtifactPath(sha)
		if err != nil {
			return pdf.ValidationReport{}, err
		}
		if err := os.MkdirAll(dest, 0o700); err != nil {
			return pdf.ValidationReport{}, err
		}
		return passValidation()(ctx, path, hint, target)
	}
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)
	claimed, err := jobs.Claim(ctx, row.ID, "worker", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if err := svc.Process(ctx, claimed); err != nil {
		t.Fatalf("the worker stopped on its own unmovable file: %v", err)
	}
	if got, err := jobs.Get(ctx, row.ID); err != nil || got.State != job.StateRetryWait {
		t.Fatalf("job = %+v, %v; want retry_wait", got, err)
	}
	if prepared, err := jobs.PreparedPublications(ctx, row.ID); err != nil || len(prepared) != 1 {
		t.Fatalf("journal = %+v, %v; want it kept", prepared, err)
	}
	recovery := svc.PreparedPublicationRecovery()
	if err := recovery.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if recovery.MaintenanceFailure() == nil {
		t.Fatal("a deferred publication is invisible to doctor")
	}
	if n := strings.Count(logged.String(), "deferring prepared publication"); n != 1 {
		t.Fatalf("deferral logged %d times, want once:\n%s", n, logged.String())
	}
	dest, err := svc.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := recovery.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := jobs.Get(ctx, row.ID); err != nil || got.State != job.StateReady {
		t.Fatalf("job = %+v, %v; want ready", got, err)
	}
	if err := recovery.MaintenanceFailure(); err != nil {
		t.Fatalf("doctor still degraded: %v", err)
	}
}

// A paper that maintenance files gets its on_ready hook without a restart.
func TestMaintenanceFiledPublicationRunsReadyHook(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	svc.ReadyHook = &hook.Runner{Command: "true", Timeout: time.Second}
	row, _, _, _ := prepareValidatedPublication(t, svc, jobs, "maintenance_hook", "")
	if err := svc.PreparedPublicationRecovery().RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	defer svc.hookWG.Wait()
	events, err := jobs.Events(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event["kind"] == "hook.on_ready_dispatched" {
			return
		}
	}
	t.Fatalf("no on_ready dispatch in %+v", events)
}

// A cancel from another process that lands before the deferred identity review
// is a conflict Process accepts, not a failure that stops the daemon.
func TestCancelBeforeDeferredIdentityReviewIsAccepted(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	row, candidate, _, path, digest := seedTitleOnlyValidatingCandidate(
		t, svc, jobs, "wr_cancel_review", "cancel-review", "cancel-review")
	if err := jobs.Cancel(ctx, row.ID, job.TerminalReasonCancelledByUser); err != nil {
		t.Fatal(err)
	}
	err := svc.materializeDeferredIdentityReview(ctx, row.ID, &conclusiveIdentityReview{
		binding: job.HumanActionBinding{CandidateID: candidate.ID, QuarantinePath: path, QuarantineSHA256: digest},
	})
	if err := svc.settleCancelledPass(ctx, row.ID, err); err != nil {
		t.Fatalf("cancel reported as a processor failure: %v", err)
	}
}

// makeRetryDue lets a worker claim a parked job now.
func makeRetryDue(t *testing.T, jobs *job.Store, id string) {
	t.Helper()
	if _, err := jobs.S.DB().ExecContext(context.Background(), `UPDATE jobs SET retry_at = ? WHERE id = ?`,
		store.FormatTime(time.Now().Add(-time.Minute)), id); err != nil {
		t.Fatal(err)
	}
}
