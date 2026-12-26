// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/work"
)

const forgetBody = "%PDF-1.4\nforget fixture\n%%EOF"

func fileExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

func storedPDF(t *testing.T, svc *Service, id string) (sha, path string) {
	t.Helper()
	row, err := svc.Jobs.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	path, err = svc.Artifacts.ArtifactPath(row.ArtifactSHA256)
	if err != nil {
		t.Fatal(err)
	}
	return row.ArtifactSHA256, path
}

func execSQL(t *testing.T, svc *Service, query string, args ...any) {
	t.Helper()
	if _, err := svc.Jobs.S.DB().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func countSQL(t *testing.T, svc *Service, query string, args ...any) int {
	t.Helper()
	var n int
	if err := svc.Jobs.S.DB().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestForgetKeepsPublishedFilesEvenAfterLastJob(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	first := readyManagedFixture(t, svc, "wr_shared_a", forgetBody)
	second := readyManagedFixture(t, svc, "wr_shared_b", forgetBody)
	sha, path := storedPDF(t, svc, first)

	result, err := svc.ForgetJob(ctx, first, job.ForgetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.PreviousState != job.StateReady {
		t.Fatalf("first forget = %+v", result)
	}
	if err := svc.Artifacts.Verify(sha); err != nil {
		t.Fatalf("shared artifact did not survive: %v", err)
	}
	row, err := jobs.Get(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != job.StateCancelled || row.TerminalReason != string(job.TerminalReasonForgotten) ||
		row.Work.DOI != "" || row.Work.Title != "" || row.ArtifactSHA256 != "" {
		t.Fatalf("tombstone = %+v", row)
	}
	listed, err := jobs.List(ctx, "", 10)
	if err != nil || len(listed) != 1 || listed[0].ID != second {
		t.Fatalf("listed jobs = %+v, %v", listed, err)
	}

	result, err = svc.ForgetJob(ctx, second, job.ForgetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !fileExists(t, path) {
		t.Fatal("forget removed the last published copy")
	}
	if n := countSQL(t, svc, `SELECT count(*) FROM identifiers`); n != 0 {
		t.Fatalf("%d identifiers remain", n)
	}
	again, err := svc.ForgetJob(ctx, second, job.ForgetOptions{})
	if err != nil || again.Changed {
		t.Fatalf("repeated forget = %+v, %v", again, err)
	}
}

func TestForgetReportsAndSparesManagedFolderCopy(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)
	svc.ManagedFilingFolder = filepath.Join(t.TempDir(), "collection")
	id := readyManagedFixture(t, svc, "wr_filed", forgetBody)
	if err := svc.queueManagedFiling(ctx, id); err != nil {
		t.Fatal(err)
	}
	filed, err := svc.fileManaged(ctx, id, svc.ManagedFilingFolder, true)
	if err != nil || filed.State != "filed" {
		t.Fatalf("filing = %+v, %v", filed, err)
	}
	result, err := svc.ForgetJob(ctx, id, job.ForgetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.RemainingCopies) != 1 || result.RemainingCopies[0] != filed.ReceiptPath || !fileExists(t, filed.ReceiptPath) {
		t.Fatalf("forget = %+v; receipt %s", result, filed.ReceiptPath)
	}
	if err := svc.RetryManagedFiling(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestForgottenRequestIDStartsAFreshJob(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_reuse", job.StateResolving)
	if _, err := svc.ForgetJob(ctx, id, job.ForgetOptions{}); err != nil {
		t.Fatal(err)
	}
	w := work.Work{DOI: "10.1000/other", Title: "A New Title"}
	fresh, err := jobs.CreateRequest(ctx, "wr_reuse", w, "", "", job.Policy{AccessMode: "conservative", FetchMaxBytes: 1}, nil, job.PrincipalCLI)
	if err != nil || fresh == id {
		t.Fatalf("resubmission = %s, %v", fresh, err)
	}
	row, err := jobs.Get(ctx, fresh)
	if err != nil || row.Work.Title != w.Title || row.Work.DOI != w.DOI {
		t.Fatalf("fresh job = %+v, %v", row, err)
	}
	tombstone, err := jobs.Get(ctx, id)
	if err != nil || tombstone.Work.Title != "" || tombstone.Work.DOI != "" {
		t.Fatalf("tombstone regained an identity: %+v, %v", tombstone, err)
	}
	if err := jobs.Retry(ctx, id); !errors.Is(err, job.ErrConflict) {
		t.Fatalf("retry of a tombstone = %v", err)
	}
}

func TestForgetWaitsForARunningZoteroImport(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(t)
	id := readyManagedFixture(t, svc, "wr_import", forgetBody)
	_, path := storedPDF(t, svc, id)
	execSQL(t, svc, `INSERT INTO exports(job_id, kind, idempotency_key, result_json, created_at) VALUES(?, 'zotio_apply', 'k', '{"status":"in_progress"}', ?)`, id, store.Now())
	if _, err := svc.ForgetJob(ctx, id, job.ForgetOptions{}); !errors.Is(err, job.ErrConflict) || !fileExists(t, path) {
		t.Fatalf("forget = %v", err)
	}
}

func TestForgetDoesNotFollowTemporaryDirectoryIntoLinkedFiles(t *testing.T) {
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_linked", job.StateResolving)
	staging := filepath.Join(svc.Config.DataDir, "zotio", "staging")
	linked := filepath.Join(staging, id, "paper.pdf")
	if err := os.MkdirAll(filepath.Dir(linked), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(linked, []byte(forgetBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("zotio", "staging"), filepath.Join(svc.Config.DataDir, suppliedPDFDirName)); err != nil {
		t.Skip(err)
	}
	if _, err := svc.ForgetJob(context.Background(), id, job.ForgetOptions{}); err != nil {
		t.Fatal(err)
	}
	if !fileExists(t, linked) {
		t.Fatal("forget followed staging symlink and removed a linked file")
	}
}

func TestRetentionOnlyCleansExpiredHistoryAndTemporaryFiles(t *testing.T) {
	ctx := context.Background()
	svc, jobs := newTestService(t)
	id := createFilingStateJob(t, jobs, "wr_expired", job.StateResolving)
	if err := svc.CancelJob(ctx, id, job.TerminalReasonCancelledByUser); err != nil {
		t.Fatal(err)
	}
	old := store.FormatTime(svc.Now().Add(-48 * time.Hour))
	execSQL(t, svc, `UPDATE jobs SET updated_at=? WHERE id=?`, old, id)
	temp := filepath.Join(svc.Config.DataDir, suppliedPDFDirName, id, "paper.pdf")
	linked := filepath.Join(svc.Config.DataDir, "zotio", "staging", id, "paper.pdf")
	for _, p := range []string{temp, linked} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(forgetBody), 0600); err != nil {
			t.Fatal(err)
		}
	}
	svc.Config.Retention.HistoryDays = 1
	if err := svc.RetentionSweeper().RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if fileExists(t, temp) || !fileExists(t, linked) {
		t.Fatal("retention must remove only temporary files")
	}
}
