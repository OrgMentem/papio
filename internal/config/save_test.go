// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSaveIfUnchangedRejectsStaleEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.toml")
	cfg := credentialConfig()
	missing, err := ReadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIfUnchanged(cfg, path, missing); err != nil {
		t.Fatal(err)
	}
	if err := SaveIfUnchanged(cfg, path, missing); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("creation raced snapshot: %v", err)
	}
	snapshot, err := ReadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := os.ReadFile(path)
	// Even comments count: they are an external edit, not a semantic no-op.
	external := append(append([]byte{}, old...), []byte("\n# operator edit\n")...)
	if err := os.WriteFile(path, external, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveIfUnchanged(cfg, path, snapshot); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("external bytes overwritten: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, external) {
		t.Fatal("external edit was lost")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := SaveIfUnchanged(cfg, path, snapshot); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("deleted config recreated: %v", err)
	}
	if err := SaveIfUnchanged(cfg, path, Snapshot{}); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("zero snapshot accepted: %v", err)
	}
	if err := SaveIfUnchanged(cfg, filepath.Join(t.TempDir(), "different.toml"), missing); !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("snapshot applied to another target: %v", err)
	}
}

func TestSaveBacksUpPreviousBytesBeforeReplacing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := credentialConfig()
	backup, err := SaveWithBackup(cfg, path)
	if err != nil || backup != "" {
		t.Fatalf("fresh save backup = %q, %v; want none", backup, err)
	}
	if _, err := os.Stat(BackupPath(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh save created a backup: %v", err)
	}
	old := []byte("# keep this comment\n" + string(mustRead(t, path)))
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(BackupPath(path), []byte("older"), 0o644); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	wantBackup, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	wantBackup = BackupPath(filepath.Join(wantBackup, "config.toml"))
	backup, err = SaveIfUnchangedWithBackup(cfg, path, snapshot)
	samePath := backup == wantBackup
	if runtime.GOOS == "windows" {
		samePath = strings.EqualFold(backup, wantBackup)
	}
	if err != nil || !samePath {
		t.Fatalf("backup = %q, %v; want %q", backup, err, wantBackup)
	}
	if got := mustRead(t, backup); !bytes.Equal(got, old) {
		t.Fatalf("backup = %q, want old bytes %q", got, old)
	}
	if info, err := os.Stat(backup); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %v, %v; want 0600", info, err)
	}
	if bytes.Contains(mustRead(t, path), []byte("keep this comment")) {
		t.Fatal("saved config kept the comment; the test premise is wrong")
	}
	// Saving identical bytes again writes no new backup and keeps the old one.
	backup, err = SaveWithBackup(cfg, path)
	if err != nil || backup != "" {
		t.Fatalf("no-op save backup = %q, %v; want none", backup, err)
	}
}

func TestSaveFailsWhenBackupCannotBeWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := credentialConfig()
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	old := append(mustRead(t, path), []byte("# edit\n")...)
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory at the backup path makes the rename onto it fail.
	if err := os.MkdirAll(filepath.Join(BackupPath(path), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveWithBackup(cfg, path); err == nil {
		t.Fatal("save succeeded without a backup")
	}
	if got := mustRead(t, path); !bytes.Equal(got, old) {
		t.Fatal("failed backup still replaced the config")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSavePublicationInterruptionPreservesPriorBytes(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{true: "existing", false: "absent"}[existing], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			cfg := credentialConfig()
			if existing {
				if err := Save(cfg, path); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(path)
			snapshot, err := ReadSnapshot(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Email = "replacement@example.test"
			interrupted := errors.New("publication interrupted")
			if err := save(cfg, path, &snapshot, func() error { return interrupted }); !errors.Is(err, interrupted) {
				t.Fatalf("interruption: %v", err)
			}
			after, err := os.ReadFile(path)
			if existing && (err != nil || !bytes.Equal(before, after)) || !existing && !errors.Is(err, os.ErrNotExist) {
				t.Fatal("interruption changed prior config")
			}
			assertNoConfigTemporaryFiles(t, filepath.Dir(path))
			if _, err := os.Stat(BackupPath(path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("interrupted save published a backup: %v", err)
			}
			if err := SaveIfUnchanged(cfg, path, snapshot); err != nil {
				t.Fatalf("retry: %v", err)
			}
		})
	}
}

func TestSaveDetectsExternalEditDuringStaging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := credentialConfig()
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Email = "replacement@example.test"
	if err := os.WriteFile(BackupPath(path), []byte("prior backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	external := []byte("access_mode='assisted'\n# concurrent edit during staging\n")
	err = save(cfg, path, &snapshot, func() error { return os.WriteFile(path, external, 0o600) })
	if !errors.Is(err, ErrConfigChanged) {
		t.Fatalf("edit not detected: %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(external, got) {
		t.Fatal("staged config replaced concurrent edit")
	}
	if backup, err := os.ReadFile(BackupPath(path)); err != nil || string(backup) != "prior backup" {
		t.Fatal("aborted save replaced the prior backup")
	}
	assertNoConfigTemporaryFiles(t, filepath.Dir(path))
}

// TestSaveFlushesTheDirectoryAfterTheRename pins the crash barrier: a save may
// not report success until the rename itself is on stable storage, because the
// credential commands clear their recovery journal on that success.
func TestSaveFlushesTheDirectoryAfterTheRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := credentialConfig()
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	cfg.Email = "replacement@example.test"

	t.Run("flushes after the new file is in place", func(t *testing.T) {
		var flushed []string
		restore := syncConfigDir
		t.Cleanup(func() { syncConfigDir = restore })
		syncConfigDir = func(dir string) error {
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(got, []byte("replacement@example.test")) {
				t.Errorf("directory flushed before the rename published the new config: %q, %v", got, err)
			}
			flushed = append(flushed, dir)
			return nil
		}
		if err := Save(cfg, path); err != nil {
			t.Fatal(err)
		}
		if len(flushed) != 1 {
			t.Fatalf("flushed directories = %v, want exactly the config directory", flushed)
		}
		flushedInfo, err := os.Stat(flushed[0])
		if err != nil {
			t.Fatal(err)
		}
		configInfo, err := os.Stat(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(flushedInfo, configInfo) {
			t.Fatalf("flushed %s, want the config directory %s", flushed[0], filepath.Dir(path))
		}
	})

	t.Run("a failed flush is an uncertain publication, not success", func(t *testing.T) {
		restore := syncConfigDir
		t.Cleanup(func() { syncConfigDir = restore })
		flushFailure := errors.New("flush failed")
		syncConfigDir = func(string) error { return flushFailure }
		snapshot, err := ReadSnapshot(path)
		if err != nil {
			t.Fatal(err)
		}
		err = SaveIfUnchanged(cfg, path, snapshot)
		if !errors.Is(err, ErrPublicationUncertain) || !errors.Is(err, flushFailure) {
			t.Fatalf("SaveIfUnchanged = %v, want ErrPublicationUncertain wrapping the flush failure", err)
		}
		if got, _ := os.ReadFile(path); !bytes.Contains(got, []byte("replacement@example.test")) {
			t.Fatalf("an uncertain publication must still leave the new config visible, got %q", got)
		}
	})
}

func assertNoConfigTemporaryFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".config-") {
			t.Fatalf("save left plaintext staging file %s", entry.Name())
		}
	}
}

func TestSaveRejectsNonregularDestination(t *testing.T) {
	dir := t.TempDir()
	cfg := credentialConfig()
	if _, err := ReadSnapshot(dir); err == nil {
		t.Fatal("snapshot accepted directory")
	}
	if err := Save(cfg, dir); err == nil {
		t.Fatal("save accepted directory")
	}
	path := filepath.Join(dir, "config.toml")
	target := filepath.Join(dir, "target.toml")
	old := []byte("must remain untouched")
	if err := os.WriteFile(target, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlink privilege is unavailable")
		}
		t.Fatal(err)
	}
	if _, err := ReadSnapshot(path); err == nil {
		t.Fatal("snapshot followed symlink")
	}
	if err := Save(cfg, path); err == nil {
		t.Fatal("save replaced symlink")
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, old) {
		t.Fatal("symlink target modified")
	}
}

func TestConfigLockProcessHelper(t *testing.T) {
	if os.Getenv("PAPIO_CONFIG_LOCK_HELPER") != "1" {
		return
	}
	file, err := lockConfig(os.Getenv("PAPIO_CONFIG_LOCK_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, _ = os.Stdout.WriteString("locked\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestSaveUsesCrossProcessLockAndRecoversAfterExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := credentialConfig()
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestConfigLockProcessHelper$")
	cmd.Env = append(os.Environ(), "PAPIO_CONFIG_LOCK_HELPER=1", "PAPIO_CONFIG_LOCK_PATH="+filepath.Join(filepath.Dir(snapshot.path), ".config.toml.lock"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	ready := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); ready <- line }()
	select {
	case line := <-ready:
		if line != "locked\n" {
			t.Fatalf("child did not lock: %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child lock timed out")
	}
	start := time.Now()
	if err := Save(cfg, path); !errors.Is(err, ErrConfigBusy) {
		t.Fatalf("Save skipped lock: %v", err)
	}
	if err := SaveIfUnchanged(cfg, path, snapshot); !errors.Is(err, ErrConfigBusy) {
		t.Fatalf("conditional save skipped lock: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("lock did not fail fast")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waited = true
	if err := SaveIfUnchanged(cfg, path, snapshot); err != nil {
		t.Fatalf("OS did not release crashed writer lock: %v", err)
	}
}

func TestConfigSnapshotResolvesParentAliases(t *testing.T) {
	dir := t.TempDir()
	actual := filepath.Join(dir, "actual")
	if err := os.Mkdir(actual, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(actual, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlink privilege is unavailable")
		}
		t.Fatal(err)
	}
	path := filepath.Join(actual, "nested", "config.toml")
	snapshot, err := ReadSnapshot(filepath.Join(alias, "nested", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIfUnchanged(credentialConfig(), path, snapshot); err != nil {
		t.Fatalf("alias snapshot disagrees: %v", err)
	}
}

func TestFoldConfigPathCaseAliases(t *testing.T) {
	if foldConfigPath(`C:\Cfg\CONFIG.TOML`) != foldConfigPath(`c:\cfg\config.toml`) {
		t.Fatal("ASCII case aliases differ")
	}
	// ToLower expands U+0130 into two runes; a fold must keep one rune and
	// must not merge it with plain "i".
	if got := foldConfigPath("İ.toml"); len([]rune(got)) != len([]rune("İ.toml")) {
		t.Fatalf("fold changed rune count: %q", got)
	}
	if foldConfigPath("İ.toml") == foldConfigPath("i.toml") {
		t.Fatal("U+0130 merged with i")
	}
	if foldConfigPath("ǅ") != foldConfigPath("ǆ") {
		t.Fatal("simple-fold orbit not canonical")
	}
}

func TestSaveIfUnchangedIgnoresPathSpellingWhenTargetsAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := credentialConfig()
	if err := Save(cfg, path); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ReadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	// Whatever spelling the snapshot carries, an aliasing target must compare
	// on content alone. On case-sensitive platforms the spelling is identical.
	snapshot.path = normalizeConfigTarget(snapshot.path)
	if err := SaveIfUnchanged(cfg, path, snapshot); err != nil && !errors.Is(err, ErrConfigChanged) {
		t.Fatal(err)
	} else if err != nil && normalizeConfigTarget(path) == normalizeConfigTarget(snapshot.path) {
		t.Fatalf("unchanged save rejected for aliasing path: %v", err)
	}
}
