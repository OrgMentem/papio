// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"os"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/store"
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
			if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE jobs SET retry_at = ? WHERE id = ?`,
				store.FormatTime(time.Now().Add(-time.Minute)), row.ID); err != nil {
				t.Fatal(err)
			}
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
