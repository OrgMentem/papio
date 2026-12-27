// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bundle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
)

func addBundleFile(t *testing.T, e *Exporter, id, role, name string) string {
	t.Helper()
	// The same digest is another acquisition's main PDF. Neither its identity
	// nor its candidate belongs to this acquisition's additional component.
	_, sha := secondReadyJob(t, e, "wr_extra_"+name, "%PDF-1.4\n"+name+"\n%%EOF")
	if err := e.Jobs.AddComponent(t.Context(), id, sha, role, 0, ""); err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestExportComponentSharedAcrossRoles(t *testing.T) {
	e, id, main := readyFixture(t)
	ctx := t.Context()
	sha := addBundleFile(t, e, id, job.ComponentSupplement, "shared")
	if err := e.Jobs.AddComponent(ctx, id, sha, job.ComponentAppendix, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Jobs.S.DB().ExecContext(ctx, `UPDATE artifacts SET path = 'old-store-path' WHERE sha256 = ?`, sha); err != nil {
		t.Fatal(err)
	}
	path, b, err := e.Export(ctx, id, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Components) != 3 || b.Artifact.SHA256 != main || b.Components[1].Role != job.ComponentAppendix || b.Components[2].Role != job.ComponentSupplement || b.Components[1].SHA256 != sha || b.Components[2].SHA256 != sha {
		t.Fatalf("roles lost: %+v", b.Components)
	}
	files, err := os.ReadDir(filepath.Join(filepath.Dir(path), "artifacts"))
	if err != nil || len(files) != 2 {
		t.Fatalf("want exactly two distinct PDFs: %v, %v", files, err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Jobs.S.DB().ExecContext(ctx, `DELETE FROM job_artifacts WHERE job_id = ? AND role = 'appendix'`, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Export(ctx, id, ""); !errors.Is(err, job.ErrConflict) {
		t.Fatalf("replacing a newer manifest with a missing role: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("prior manifest changed: %v", err)
	}
}

func TestExportComponentVerificationPrecedesWrites(t *testing.T) {
	for _, defect := range []string{"changed bytes", "size mismatch", "active content", "unsupported role"} {
		t.Run(defect, func(t *testing.T) {
			e, id, _ := readyFixture(t)
			ctx := t.Context()
			sha := addBundleFile(t, e, id, job.ComponentSupplement, "damaged")
			path, err := e.Artifacts.ArtifactPath(sha)
			if err != nil {
				t.Fatal(err)
			}
			switch defect {
			case "changed bytes":
				if err := os.Chmod(path, 0o600); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(path, []byte("%PDF-1.4\nchanged\n%%EOF"), 0o600)
			case "size mismatch":
				_, err = e.Jobs.S.DB().ExecContext(ctx, `UPDATE artifacts SET size_bytes = size_bytes + 1 WHERE sha256 = ?`, sha)
			case "active content":
				_, err = e.Jobs.S.DB().ExecContext(ctx, `UPDATE artifacts SET has_active_content = 1 WHERE sha256 = ?`, sha)
			case "unsupported role":
				err = e.Jobs.AddComponent(ctx, id, sha, job.ComponentHTMLFullText, 0, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "export")
			if _, _, err := e.Document(ctx, id); !errors.Is(err, ErrComponent) {
				t.Fatalf("document with %s: %v", defect, err)
			}
			if _, _, err := e.Export(ctx, id, dest); !errors.Is(err, ErrComponent) {
				t.Fatalf("export with %s: %v", defect, err)
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatalf("failed export touched destination: %v", err)
			}
		})
	}
}

func TestExportComponentFailureRollsBackEveryFile(t *testing.T) {
	e, id, _ := readyFixture(t)
	ctx := t.Context()
	sha := addBundleFile(t, e, id, job.ComponentAppendix, "methods")
	path, original, err := e.Export(ctx, id, "")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(filepath.Dir(path), "artifacts")
	partial := filepath.Join(artifacts, sha+".pdf")
	if err := os.Chmod(partial, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partial, []byte("%PDF"), 0o600); err != nil {
		t.Fatal(err)
	}
	extra := addBundleFile(t, e, id, job.ComponentSupplement, "tables")
	if _, err := e.Jobs.S.DB().ExecContext(ctx, `CREATE TRIGGER reject_bundle_component_update BEFORE UPDATE ON exports
		BEGIN SELECT RAISE(ABORT, 'injected ledger failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Export(ctx, id, ""); err == nil || !strings.Contains(err.Error(), "injected ledger failure") {
		t.Fatalf("expected ledger failure after copying %s: %v", extra, err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("old bundle not restored: %v", err)
	}
	if got, err := os.ReadFile(partial); err != nil || string(got) != "%PDF" {
		t.Fatalf("partial not restored: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(artifacts); err != nil || len(entries) != 2 {
		t.Fatalf("rollback left new files or backups: %v, %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), original.Artifact.Path)); err != nil {
		t.Fatalf("old main file lost: %v", err)
	}
}

func TestExportComponentCopyRechecksSource(t *testing.T) {
	e, id, _ := readyFixture(t)
	sha := addBundleFile(t, e, id, job.ComponentSupplement, "changed")
	source, err := e.Artifacts.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}
	exportPreMaterializeHook = func() {
		if err := os.Chmod(source, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(source, []byte("%PDF-1.4\ndamaged\n%%EOF"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { exportPreMaterializeHook = nil })
	dest := filepath.Join(t.TempDir(), "export")
	if _, _, err := e.Export(t.Context(), id, dest); err == nil || !strings.Contains(err.Error(), "copied artifact hash") {
		t.Fatalf("source changed after verification: %v", err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("partial export remains: %v", err)
	}
}

func TestExportComponentRejectsTamperedManifest(t *testing.T) {
	e, id, _ := readyFixture(t)
	addBundleFile(t, e, id, job.ComponentSupplement, "tamper")
	path, b, err := e.Export(t.Context(), id, "")
	if err != nil {
		t.Fatal(err)
	}
	b.Components[1].Role = job.ComponentAppendix
	data, err := EncodeDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protocol.DecodeAcquisitionBundle(data); err == nil {
		t.Fatal("stale digest accepted")
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Export(t.Context(), id, ""); err == nil || !strings.Contains(err.Error(), "provenance_digest") {
		t.Fatalf("replaced tampered manifest: %v", err)
	}
}
