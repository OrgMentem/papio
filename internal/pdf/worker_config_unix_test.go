// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
//go:build !windows

package pdf

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The verdict on a PDF must not wait on, or write to, pdfcpu's per-user files.
// Opening a FIFO with no writer blocks forever, so a worker that reads the
// config file spends its whole deadline and never reaches the PDF.
func TestStructuralWorkerIgnoresUserConfigDirectory(t *testing.T) {
	path := writeRealPDF(t)
	attached := attachedPDF(t)
	worker, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(config, "pdfcpu")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "config.yml"), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := ValidateStructural(t.Context(), worker, path, StructuralOptions{})
	if err != nil || !report.Valid || report.Pages != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	report, err = SanitizeEmbeddedFiles(t.Context(), worker, attached, filepath.Join(t.TempDir(), "clean.pdf"), StructuralOptions{})
	if err != nil || !report.Valid || report.Pages != 2 {
		t.Fatalf("sanitized report=%+v err=%v", report, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("worker wrote to the config directory: %v err=%v", entries, err)
	}
}
