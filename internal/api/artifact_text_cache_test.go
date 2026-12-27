// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/pdf"
)

func readArtifactText(t *testing.T, router ipc.Router, params map[string]any) ArtifactTextResult {
	t.Helper()
	var result ArtifactTextResult
	if rpcErr := callMethod(t, router, "artifacts.text_v1", params, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	return result
}

func TestArtifactsTextCacheReusesOCRByHashAndReappliesLimits(t *testing.T) {
	system, id := readyZotioJobSystem(t, "TEXT0005")
	row, err := system.Jobs.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	sha := row.ArtifactSHA256
	system.PDFCapability = pdf.Capability{
		PDFToText: artifactTextTool(t, `printf '\f'`),
		PDFToPPM:  artifactTextTool(t, `for prefix; do :; done; printf png > "$prefix-1.png"`),
		Tesseract: artifactTextTool(t, `printf 'café paper'`),
	}
	router := Router(system)
	first := readArtifactText(t, router, map[string]any{"job_id": id, "max_bytes": 4})
	if first.Text != "caf" || !first.OCRUsed || !first.Truncated || first.Chars != 3 || first.LastPage != 1 {
		t.Fatalf("initial cut = %+v", first)
	}
	if err := os.Remove(system.PDFCapability.PDFToText); err != nil {
		t.Fatal(err)
	}
	bySHA := readArtifactText(t, router, map[string]any{"sha256": sha})
	if bySHA.Text != "café paper\f" || bySHA.Truncated || !bySHA.OCRUsed || bySHA.Chars != 11 || bySHA.PagesTotal != 1 {
		t.Fatalf("cached read by hash = %+v", bySHA)
	}
	if again := readArtifactText(t, router, map[string]any{"sha256": sha, "max_bytes": 4}); again != first {
		t.Fatalf("cache changed the UTF-8 cut: %+v vs %+v", again, first)
	}
	for _, params := range []map[string]any{
		{"sha256": sha, "max_bytes": 0}, {"sha256": sha, "max_bytes": pdf.MaxTextBytes + 1},
		{"sha256": sha, "first_page": 2}, {"sha256": strings.Repeat("../", 21) + "a"},
	} {
		if e := callMethod(t, router, "artifacts.text_v1", params, nil); e == nil || e.Code != "invalid_argument" {
			t.Fatalf("invalid cached request %v: %v", params, e)
		}
	}
	db := system.Store.DB()
	if _, err := db.ExecContext(t.Context(), `UPDATE jobs SET state = ? WHERE id = ?`, job.StateNeedsReview, id); err != nil {
		t.Fatal(err)
	}
	for selector, want := range map[string]string{"job_id": ArtifactTextJobStateClass, "sha256": ArtifactTextNotEligibleClass} {
		value := id
		if selector == "sha256" {
			value = sha
		}
		e := callMethod(t, router, "artifacts.text_v1", map[string]any{selector: value}, nil)
		if e == nil || detailClass(e.Detail) != want {
			t.Fatalf("warm %s lookup after revocation = %v", selector, e)
		}
	}

	// A new identity review can hold the same hash after the last eligible
	// job stops referencing it. A previous extraction cannot authorize it.
	if _, err := db.ExecContext(t.Context(), `UPDATE jobs SET artifact_sha256 = NULL WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM job_artifacts WHERE job_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO human_actions (job_id, kind, status, quarantine_path, quarantine_sha256, revision, created_at)
		SELECT id, 'verify_identity', 'open', '/quarantine/review.pdf', ?, 1, created_at FROM jobs WHERE id = ?`,
		sha, id); err != nil {
		t.Fatal(err)
	}
	e := callMethod(t, router, "artifacts.text_v1", map[string]any{"sha256": sha}, nil)
	if e == nil || detailClass(e.Detail) != ArtifactTextQuarantinedClass {
		t.Fatalf("warm lookup of a quarantined hash = %v", e)
	}
}

func TestArtifactsTextCacheSeparatesRangesAndProfiles(t *testing.T) {
	system, id := readyZotioJobSystem(t, "TEXT0006")
	if _, err := system.Store.DB().ExecContext(t.Context(), `UPDATE artifacts SET page_count = 2`); err != nil {
		t.Fatal(err)
	}
	system.PDFCapability = pdf.Capability{PDFToText: artifactTextTool(t, `case "$2-$4" in
1-2) printf 'one\ftwo\f' ;;
2-2) printf 'two\f' ;;
*) exit 1 ;;
esac`)}
	router := Router(system)
	whole := map[string]any{"job_id": id}
	page := map[string]any{"job_id": id, "first_page": 2, "last_page": 2}
	if full := readArtifactText(t, router, whole); full.Text != "one\ftwo\f" || full.PagesTotal != 2 {
		t.Fatalf("initial text = %+v", full)
	}
	if second := readArtifactText(t, router, page); second.Text != "two\f" || second.FirstPage != 2 || second.LastPage != 2 {
		t.Fatalf("page two = %+v", second)
	}
	system.PDFCapability.PDFToText = artifactTextTool(t, `printf 'other profile\f'`)
	if hit := readArtifactText(t, router, page); hit.Text != "two\f" {
		t.Fatalf("lost range cache = %+v", hit)
	}
	if cut := readArtifactText(t, router, map[string]any{"job_id": id, "max_bytes": 5}); cut.Text != "one\ft" || !cut.Truncated || cut.LastPage != 2 {
		t.Fatalf("byte cut across pages = %+v", cut)
	}
	system.Config.Path = filepath.Join(t.TempDir(), "another-profile.toml")
	if other := readArtifactText(t, router, page); other.Text != "other profile\f" {
		t.Fatalf("read a different profile's cached extraction: %+v", other)
	}
}

func TestArtifactsTextCacheCannotStandInForPublishedBytes(t *testing.T) {
	system, id := readyZotioJobSystem(t, "TEXT0007")
	system.PDFCapability = pdf.Capability{PDFToText: fakePDFToText(t)}
	row, err := system.Jobs.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	path, err := system.Artifacts.ArtifactPath(row.ArtifactSHA256)
	if err != nil {
		t.Fatal(err)
	}
	quarantine, err := system.Artifacts.QuarantineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	unpublished := filepath.Join(quarantine, "review.pdf")
	// The stored path is not authoritative, including after a data-dir move.
	if _, err := system.Store.DB().ExecContext(t.Context(), `UPDATE artifacts SET path = ? WHERE sha256 = ?`, unpublished, row.ArtifactSHA256); err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	params := map[string]any{"job_id": id}
	if got := readArtifactText(t, router, params); !strings.Contains(got.Text, path) || strings.Contains(got.Text, unpublished) {
		t.Fatalf("converter read the wrong path: %+v", got)
	}
	if err := os.Rename(path, unpublished); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unpublished, path); err != nil {
		t.Fatal(err)
	}
	refused := func() {
		t.Helper()
		if e := callMethod(t, router, "artifacts.text_v1", params, nil); e == nil || detailClass(e.Detail) != ArtifactTextNotEligibleClass {
			t.Fatalf("served stale text for an unpublished or corrupt artifact: %v", e)
		}
	}
	refused()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	refused()
	if err := os.WriteFile(path, []byte("unvalidated replacement"), 0o400); err != nil {
		t.Fatal(err)
	}
	refused()
}

func TestArtifactsTextCachePrivateBoundedAndCorruptionIsAMiss(t *testing.T) {
	system, id := readyZotioJobSystem(t, "TEXT0008")
	router := Router(system)
	params := map[string]any{"job_id": id}
	system.PDFCapability = pdf.Capability{PDFToText: artifactTextTool(t, `printf 'first\f'`)}
	dir := filepath.Join(system.Config.DataDir, textCacheDir)
	outside := t.TempDir()
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	if got := readArtifactText(t, router, params); got.Text != "first\f" {
		t.Fatal(got)
	}
	if files, err := os.ReadDir(outside); err != nil || len(files) != 0 {
		t.Fatalf("text leaked outside profile: %v, err=%v", files, err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	readArtifactText(t, router, params)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("cache files: %v, err=%v", files, err)
	}
	name := filepath.Join(dir, files[0].Name())
	for path, want := range map[string]os.FileMode{dir: 0o700, name: 0o600} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("expected private mode %o: info=%v, err=%v", want, info, err)
		}
	}
	external := filepath.Join(outside, "old-entry")
	if err := os.Rename(name, external); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, name); err != nil {
		t.Fatal(err)
	}
	system.PDFCapability.PDFToText = artifactTextTool(t, `printf 'second\f'`)
	if got := readArtifactText(t, router, params); got.Text != "second\f" {
		t.Fatalf("followed a cache symlink: %+v", got)
	}
	if raw, err := os.ReadFile(external); err != nil || !strings.Contains(string(raw), "first") {
		t.Fatalf("overwrote the symlink target: %v", err)
	}
	if err := os.Truncate(name, ipc.MaxResultBytes+1); err != nil {
		t.Fatal(err)
	}
	system.PDFCapability.PDFToText = artifactTextTool(t, `printf 'third\f'`)
	if got := readArtifactText(t, router, params); got.Text != "third\f" {
		t.Fatalf("accepted an oversized cache entry: %+v", got)
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(strings.Replace(string(raw), "third", "wrong", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readArtifactText(t, router, params); got.Text != "third\f" {
		t.Fatalf("accepted a damaged cache entry: %+v", got)
	}
}
