// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/work"
)

func landSupplement(t *testing.T, svc *Service, id, name string, body []byte) string {
	t.Helper()
	dir := filepath.Join(componentAdoptionDir(t, svc, id), protocol.SupplementComponentsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func supplementPDF(marker string) []byte {
	return append([]byte("%PDF-1.4\n"+marker+"\n"), append(make([]byte, 512), []byte("\n%%EOF")...)...)
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("landing copy %s remains: %v", path, err)
	}
}

func TestAdoptBrowserSupplementFilesOnceAndClearsTheLanding(t *testing.T) {
	svc, jobs, id := readyComponentService(t, "wr_supplement_files")
	ctx := context.Background()
	first := landSupplement(t, svc, id, "supplement-01.pdf", supplementPDF("one"))
	if err := svc.AdoptBrowserSupplement(ctx, id, "supplement-01.pdf"); err != nil {
		t.Fatal(err)
	}
	assertComponentCount(t, jobs, id, 2)
	assertGone(t, first)

	again := landSupplement(t, svc, id, "supplement-02.pdf", supplementPDF("one"))
	if err := svc.AdoptBrowserSupplement(ctx, id, "supplement-02.pdf"); !errors.Is(err, ErrSupplementDuplicate) {
		t.Fatalf("duplicate = %v", err)
	}
	assertComponentCount(t, jobs, id, 2)
	assertGone(t, again)
	row, err := jobs.Get(ctx, id)
	if err != nil || row.State != job.StateReady {
		t.Fatalf("job = %+v, %v", row, err)
	}
}

func TestAdoptBrowserSupplementRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("not a pdf", func(t *testing.T) {
		svc, jobs, id := readyComponentService(t, "wr_supplement_html")
		svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
			return pdf.ValidationReport{Payload: pdf.PayloadReport{OK: false}}, nil
		}
		path := landSupplement(t, svc, id, "s.pdf", []byte("<html>Sign in</html>"))
		assertComponentRefusal(t, svc, jobs, id, svc.AdoptBrowserSupplement(ctx, id, "s.pdf"), ErrComponentRejected)
		assertGone(t, path)
	})
	t.Run("over the per-file limit", func(t *testing.T) {
		svc, jobs, id := readyComponentService(t, "wr_supplement_large")
		svc.Config.Fetch.MaxBytes = 100
		path := landSupplement(t, svc, id, "s.pdf", supplementPDF("large"))
		assertComponentRefusal(t, svc, jobs, id, svc.AdoptBrowserSupplement(ctx, id, "s.pdf"), ErrSupplementLimit)
		assertGone(t, path)
	})
	t.Run("missing file", func(t *testing.T) {
		svc, jobs, id := readyComponentService(t, "wr_supplement_missing")
		landSupplement(t, svc, id, "other.pdf", supplementPDF("other"))
		assertComponentRefusal(t, svc, jobs, id, svc.AdoptBrowserSupplement(ctx, id, "s.pdf"), fs.ErrNotExist)
	})
	t.Run("path outside the landing directory", func(t *testing.T) {
		svc, jobs, id := readyComponentService(t, "wr_supplement_path")
		for _, name := range []string{"../s.pdf", "/etc/s.pdf", "..", ""} {
			assertComponentRefusal(t, svc, jobs, id, svc.AdoptBrowserSupplement(ctx, id, name), ErrComponentPath)
		}
	})
	t.Run("symlinked landing directory", func(t *testing.T) {
		svc, jobs, id := readyComponentService(t, "wr_supplement_symlink")
		outside := t.TempDir()
		target := filepath.Join(outside, "s.pdf")
		if err := os.WriteFile(target, supplementPDF("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(componentAdoptionDir(t, svc, id), protocol.SupplementComponentsDir)); err != nil {
			t.Fatal(err)
		}
		assertComponentRefusal(t, svc, jobs, id, svc.AdoptBrowserSupplement(ctx, id, "s.pdf"), ErrComponentPath)
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("a file outside the landing directory was touched: %v", err)
		}
	})
}

func TestSupplementAllowanceCountsWhatTheJobHolds(t *testing.T) {
	svc, jobs, id := readyComponentService(t, "wr_supplement_allowance")
	ctx := context.Background()
	for i := range config.MaxSupplementsPerJob {
		count, bytes, err := svc.SupplementAllowance(ctx, id)
		if err != nil || count != int64(config.MaxSupplementsPerJob-i) || bytes <= 0 || (i > 0 && bytes >= config.MaxSupplementBytesPerJob) {
			t.Fatalf("after %d: count=%d bytes=%d err=%v", i, count, bytes, err)
		}
		landSupplement(t, svc, id, "s.pdf", supplementPDF(string(rune('a'+i))))
		if err := svc.AdoptBrowserSupplement(ctx, id, "s.pdf"); err != nil {
			t.Fatal(err)
		}
	}
	landSupplement(t, svc, id, "s.pdf", supplementPDF("one too many"))
	if err := svc.AdoptBrowserSupplement(ctx, id, "s.pdf"); !errors.Is(err, ErrSupplementLimit) {
		t.Fatalf("over the count = %v", err)
	}
	assertComponentCount(t, jobs, id, 1+config.MaxSupplementsPerJob)
}
