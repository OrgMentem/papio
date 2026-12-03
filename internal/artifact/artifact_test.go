// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package artifact

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// wantArtifactPerm is Promote's read-only mode as Stat reports it. Windows has
// no owner, group or other bits: Chmod(0o400) sets the read-only attribute,
// which Stat reports as 0444.
var wantArtifactPerm = func() os.FileMode {
	if runtime.GOOS == "windows" {
		return 0o444
	}
	return 0o400
}()

func TestPromoteIsAtomicIdempotentAndVerifiable(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.QuarantineDir("job_x")
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("%PDF-1.4 fixture body")
	temp := filepath.Join(q, "download.tmp")
	if err := os.WriteFile(temp, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, size, err := HashFile(temp)
	if err != nil || size != int64(len(body)) {
		t.Fatalf("hash: %v size=%d", err, size)
	}

	dest, created, err := s.Promote(temp, sha)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if !created {
		t.Fatal("first promotion reported reused artifact")
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatal("temp file survived promotion")
	}
	if err := s.Verify(sha); err != nil {
		t.Fatalf("verify: %v", err)
	}
	info, _ := os.Stat(dest)
	if info.Mode().Perm() != wantArtifactPerm {
		t.Fatalf("artifact mode = %v, want read-only %v", info.Mode().Perm(), wantArtifactPerm)
	}

	// Second promotion of identical content is a no-op (crash-recovery re-fetch).
	temp2 := filepath.Join(q, "download2.tmp")
	if err := os.WriteFile(temp2, body, 0o600); err != nil {
		t.Fatal(err)
	}
	dest2, created, err := s.Promote(temp2, sha)
	if err != nil || dest2 != dest {
		t.Fatalf("re-promote = %q, %v; want same path, no error", dest2, err)
	}
	if created {
		t.Fatal("re-promotion reported created artifact")
	}

	// Wrong-hash promotion is refused.
	temp3 := filepath.Join(q, "download3.tmp")
	_ = os.WriteFile(temp3, []byte("different"), 0o600)
	if _, created, err := s.Promote(temp3, sha); err == nil {
		t.Fatal("promoted mismatched content")
	} else if created {
		t.Fatal("mismatched promotion reported created artifact")
	}
	if err := s.Verify(sha); err != nil {
		t.Fatalf("failed second promotion damaged shared artifact: %v", err)
	}
}

func TestSyncPublished(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SyncPublished("not-a-sha"); err == nil || !strings.Contains(err.Error(), "invalid sha256") {
		t.Fatalf("SyncPublished(invalid hash) = %v, want invalid sha256 error", err)
	}

	q, err := s.QuarantineDir("job_sync")
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(q, "download.tmp")
	if err := os.WriteFile(temp, []byte("%PDF-1.4 sync fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	sha, _, err := HashFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SyncPublished(sha); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SyncPublished(unpublished hash) = %v, want file-not-found error", err)
	}
	dest, created, err := s.Promote(temp, sha)
	if err != nil || !created {
		t.Fatalf("Promote() created = %t, err = %v", created, err)
	}

	// Keep these subtests serial while they replace the package hooks.
	t.Run("flushes artifact and directory", func(t *testing.T) {
		var filePath, dirPath string
		origFile, origDir := syncFile, syncDir
		t.Cleanup(func() { syncFile, syncDir = origFile, origDir })
		syncFile = func(path string) error {
			filePath = path
			return origFile(path)
		}
		syncDir = func(path string) error {
			dirPath = path
			return origDir(path)
		}
		if err := s.SyncPublished(sha); err != nil {
			t.Fatalf("SyncPublished(promoted hash) = %v", err)
		}
		if filePath != dest || dirPath != filepath.Dir(dest) {
			t.Fatalf("flushed file %q and directory %q, want %q and %q", filePath, dirPath, dest, filepath.Dir(dest))
		}
	})

	for _, tt := range []struct {
		name string
		hook *func(string) error
	}{
		{"file flush fails", &syncFile},
		{"directory flush fails", &syncDir},
	} {
		t.Run(tt.name, func(t *testing.T) {
			injected := errors.New(tt.name)
			original := *tt.hook
			t.Cleanup(func() { *tt.hook = original })
			*tt.hook = func(string) error { return injected }
			if err := s.SyncPublished(sha); !errors.Is(err, injected) {
				t.Fatalf("SyncPublished() = %v, want wrapped %v", err, injected)
			}
		})
	}
}

func TestPromoteConcurrentlyConvergesForSameHash(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.QuarantineDir("job_x")
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("%PDF-1.4 fixture body")
	tempPaths := []string{
		filepath.Join(q, "download1.tmp"),
		filepath.Join(q, "download2.tmp"),
	}
	for _, tempPath := range tempPaths {
		if err := os.WriteFile(tempPath, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sha, _, err := HashFile(tempPaths[0])
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	type promotionResult struct {
		path    string
		created bool
	}
	results := make(chan promotionResult, len(tempPaths))
	errs := make(chan error, len(tempPaths))
	var wg sync.WaitGroup
	for _, tempPath := range tempPaths {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			<-start
			dest, created, err := s.Promote(path, sha)
			if err != nil {
				errs <- err
				return
			}
			results <- promotionResult{path: dest, created: created}
		}(tempPath)
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent promote: %v", err)
	}
	var dest string
	createdCount := 0
	for result := range results {
		if result.created {
			createdCount++
		}
		if dest == "" {
			dest = result.path
		} else if result.path != dest {
			t.Fatalf("promotion destinations = %q and %q, want one path", dest, result.path)
		}
	}
	if createdCount != 1 {
		t.Fatalf("created promotions = %d, want 1", createdCount)
	}
	if err := s.Verify(sha); err != nil {
		t.Fatalf("verify converged artifact: %v", err)
	}
}

var stagedFixtureBody = []byte("%PDF-1.4 fixture body")

// stagedFixture returns a store holding one quarantined fixture PDF and its
// SHA-256. It does only the staging: each test injects its own failure and
// makes its own assertions.
func stagedFixture(t *testing.T) (s *Store, temp, sha string) {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	q, err := s.QuarantineDir("job_x")
	if err != nil {
		t.Fatal(err)
	}
	temp = filepath.Join(q, "download.tmp")
	if err := os.WriteFile(temp, stagedFixtureBody, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, _, err = HashFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	return s, temp, sha
}

func TestPromoteRejectsCorruptExistingDestination(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		name := "hardlink"
		if fallback {
			name = "fallback"
		}
		t.Run(name, func(t *testing.T) {
			if fallback {
				original := linkFile
				linkFile = func(oldname, newname string) error {
					return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EOPNOTSUPP}
				}
				t.Cleanup(func() { linkFile = original })
			}
			for _, corrupt := range []string{"", "wrong content"} {
				t.Run("content="+corrupt, func(t *testing.T) {
					s, temp, sha := stagedFixture(t)
					dest, err := s.ArtifactPath(sha)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dest, []byte(corrupt), 0o600); err != nil {
						t.Fatal(err)
					}
					if _, created, err := s.Promote(temp, sha); err == nil || !strings.Contains(err.Error(), "existing artifact") || created {
						t.Fatalf("promotion = created %v, error %v; want corruption refusal", created, err)
					}
					if got, err := os.ReadFile(dest); err != nil || string(got) != corrupt {
						t.Fatalf("destination = %q, %v; want unchanged corrupt bytes", got, err)
					}
					if got, err := os.ReadFile(temp); err != nil || !bytes.Equal(got, stagedFixtureBody) {
						t.Fatalf("quarantine = %q, %v; want preserved valid bytes", got, err)
					}
				})
			}
		})
	}
}

func TestPromoteFallsBackWhenHardLinksUnsupported(t *testing.T) {
	s, temp, sha := stagedFixture(t)

	originalLink := linkFile
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EOPNOTSUPP}
	}
	t.Cleanup(func() { linkFile = originalLink })

	dest, created, err := s.Promote(temp, sha)
	if err != nil {
		t.Fatalf("promote without hard links: %v", err)
	}
	if !created {
		t.Fatal("fallback first promotion reported reused artifact")
	}
	if err := s.Verify(sha); err != nil {
		t.Fatalf("verify fallback artifact: %v", err)
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("fallback temp remains: %v", err)
	}

	duplicate := filepath.Join(filepath.Dir(temp), "duplicate.tmp")
	if err := os.WriteFile(duplicate, stagedFixtureBody, 0o600); err != nil {
		t.Fatal(err)
	}
	duplicateDest, created, err := s.Promote(duplicate, sha)
	if err != nil {
		t.Fatalf("fallback duplicate promote: %v", err)
	}
	if created {
		t.Fatal("fallback duplicate promotion reported created artifact")
	}
	if duplicateDest != dest {
		t.Fatalf("fallback duplicate destination = %q, want %q", duplicateDest, dest)
	}
	if _, err := os.Stat(duplicate); !os.IsNotExist(err) {
		t.Fatalf("fallback duplicate temp remains: %v", err)
	}
}

func TestPromoteSucceedsWhenTempCleanupFails(t *testing.T) {
	s, temp, sha := stagedFixture(t)

	origRemove := removeFile
	removeFile = func(name string) error {
		return errors.New("injected remove failure")
	}
	t.Cleanup(func() { removeFile = origRemove })

	dest, created, err := s.Promote(temp, sha)
	if err != nil {
		t.Fatalf("promote with cleanup failure: %v", err)
	}
	if !created {
		t.Fatal("promotion with cleanup failure reported reused artifact")
	}
	// Artifact must be published despite cleanup failure.
	if err := s.Verify(sha); err != nil {
		t.Fatalf("verify after cleanup failure: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat dest after cleanup failure: %v", err)
	}
	if info.Mode().Perm() != wantArtifactPerm {
		t.Fatalf("artifact mode = %v, want %v", info.Mode().Perm(), wantArtifactPerm)
	}
	// Temp duplicate remains because removal was injected to fail,
	// but promotion itself succeeded — caller must not treat this as failure.
	if _, err := os.Stat(temp); err != nil && !os.IsNotExist(err) {
		t.Fatalf("stat temp: %v", err)
	} else if os.IsNotExist(err) {
		t.Logf("temp was removed despite injected failure (hard-link accounting may have removed the name)")
	}
}

func TestPromotePrePublicationFailureLeavesNoDestination(t *testing.T) {
	s, temp, sha := stagedFixture(t)
	destPath, err := s.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}

	origChmod := chmodFile
	chmodFile = func(name string, mode os.FileMode) error {
		return errors.New("injected chmod failure")
	}
	t.Cleanup(func() { chmodFile = origChmod })

	if _, created, err := s.Promote(temp, sha); err == nil {
		t.Fatal("expected pre-publication chmod failure")
	} else if created {
		t.Fatal("pre-publication chmod failure reported created artifact")
	}
	if _, err := os.Stat(destPath); !os.IsNotExist(err) {
		t.Fatalf("destination exists after pre-publication failure: %v", err)
	}
}

func TestPromoteLinkFailureDoesNotClaimCreation(t *testing.T) {
	s, temp, sha := stagedFixture(t)
	dest, err := s.ArtifactPath(sha)
	if err != nil {
		t.Fatal(err)
	}

	originalLink := linkFile
	linkFile = func(oldname, newname string) error {
		return errors.New("injected link failure")
	}
	t.Cleanup(func() { linkFile = originalLink })

	if _, created, err := s.Promote(temp, sha); err == nil {
		t.Fatal("expected link failure")
	} else if created {
		t.Fatal("link failure reported created artifact")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("destination exists after link failure: %v", err)
	}
}

// An existing destination is reused only when its bytes are the expected
// artifact. The incoming quarantine bytes are good here, so the refusal comes
// from validateExisting, not from Promote's quarantine hash check.
func TestPromoteRefusesCorruptExistingDestination(t *testing.T) {
	hardLinks := func(oldname, newname string) error { return os.Link(oldname, newname) }
	noHardLinks := func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EOPNOTSUPP}
	}
	for _, link := range []struct {
		name string
		fn   func(string, string) error
	}{{"hard links", hardLinks}, {"no hard links", noHardLinks}} {
		for _, dest := range []struct {
			name string
			body []byte
		}{{"empty", nil}, {"wrong content", []byte("%PDF-1.4 corrupted destination")}} {
			t.Run(link.name+"/"+dest.name, func(t *testing.T) {
				s, temp, sha := stagedFixture(t)
				destPath, err := s.ArtifactPath(sha)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(destPath, dest.body, 0o600); err != nil {
					t.Fatal(err)
				}
				originalLink := linkFile
				linkFile = link.fn
				t.Cleanup(func() { linkFile = originalLink })

				got, created, err := s.Promote(temp, sha)
				if err == nil || !strings.Contains(err.Error(), "existing artifact") {
					t.Fatalf("Promote over corrupt destination = %q, %v; want a corruption error", got, err)
				}
				if created || got != "" {
					t.Fatalf("Promote reported path %q created=%v for a refused destination", got, created)
				}
				after, err := os.ReadFile(destPath)
				if err != nil || !bytes.Equal(after, dest.body) {
					t.Fatalf("destination changed: %q, %v", after, err)
				}
				kept, err := os.ReadFile(temp)
				if err != nil || !bytes.Equal(kept, stagedFixtureBody) {
					t.Fatalf("valid quarantine source lost: %q, %v", kept, err)
				}
			})
		}
	}
}

func TestConfineRegularFile(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "a.pdf")
	_ = os.WriteFile(inside, []byte("x"), 0o600)
	if err := ConfineRegularFile(root, inside); err != nil {
		t.Fatalf("regular file inside root rejected: %v", err)
	}
	// The escaping files must exist: a missing path errors out of Lstat
	// whether or not the containment check is there.
	sibling := t.TempDir()
	outside := filepath.Join(sibling, "escape.pdf")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"absolute outside": outside,
		"dot-dot spelling": filepath.Join(root, "..", filepath.Base(sibling), "escape.pdf"),
	} {
		if err := ConfineRegularFile(root, path); err == nil || !strings.Contains(err.Error(), "escapes root") {
			t.Fatalf("%s: err = %v, want an \"escapes root\" refusal", name, err)
		}
	}
	link := filepath.Join(root, "link.pdf")
	if err := os.Symlink(inside, link); err == nil {
		if err := ConfineRegularFile(root, link); err == nil {
			t.Fatal("symlink accepted")
		}
	}
	if err := ConfineRegularFile(root, root); err == nil {
		t.Fatal("directory accepted")
	}
}

// CleanQuarantine runs unattended on every terminal job transition
// (internal/app/app.go, internal/job/job.go), so it is a destructive call that
// nobody reviews per invocation. Its job-id guard is path-traversal protection
// on that call, which is why the invalid cases assert what SURVIVED, not just
// that an error came back.
func TestCleanQuarantineRemovesOnlyTheNamedJobDirectory(t *testing.T) {
	data := t.TempDir()
	s, err := New(data)
	if err != nil {
		t.Fatal(err)
	}

	target, err := s.QuarantineDir("job_target")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "download.tmp"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling, err := s.QuarantineDir("job_sibling")
	if err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(sibling, "download.tmp")
	if err := os.WriteFile(siblingFile, []byte("in flight"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A published artifact: the traversal target one directory up from any
	// per-job quarantine directory, and immutable by contract.
	body := []byte("%PDF-1.4 published")
	temp := filepath.Join(sibling, "publish.tmp")
	if err := os.WriteFile(temp, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sha, _, err := HashFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	published, _, err := s.Promote(temp, sha)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.CleanQuarantine("job_target"); err != nil {
		t.Fatalf("clean quarantine: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("quarantine directory survived cleanup: stat err = %v", err)
	}
	if _, err := os.Stat(siblingFile); err != nil {
		t.Fatalf("cleaning one job removed another job's quarantine file: %v", err)
	}

	// Idempotent: the terminal transition re-runs after crash recovery, and an
	// absent directory is the expected steady state, not an error.
	if err := s.CleanQuarantine("job_target"); err != nil {
		t.Fatalf("second cleanup of the same job: %v", err)
	}
	if err := s.CleanQuarantine("job_never_existed"); err != nil {
		t.Fatalf("cleanup of an absent job: %v", err)
	}

	// Invalid ids are refused before any removal happens. ".." is the one that
	// matters most: filepath.Join collapses it to the data directory itself, so
	// accepting it would turn one cleanup into os.RemoveAll(dataDir).
	for _, bad := range []string{"", ".", "..", "..\\artifacts", "../artifacts", "job/../..", "job\\..\\..", "/", "\\"} {
		if err := s.CleanQuarantine(bad); err == nil {
			t.Fatalf("accepted invalid job id %q", bad)
		}
	}
	for _, keep := range []string{
		published,
		filepath.Join(data, artifactsDir),
		filepath.Join(data, quarantineDir),
		sibling,
		siblingFile,
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("an invalid job id removed %s: %v", keep, err)
		}
	}
}
