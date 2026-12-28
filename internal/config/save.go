// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	toml "github.com/pelletier/go-toml/v2"
)

var (
	// ErrConfigChanged means a staged edit was based on different file bytes.
	ErrConfigChanged = errors.New("configuration changed; reload it before saving")
	// ErrConfigBusy means another Papio writer holds the publication lock.
	ErrConfigBusy = errors.New("configuration is being saved by another process; retry")
	// ErrPublicationUncertain means the new file replaced the old one but its
	// directory entry could not be flushed to stable storage. The new content
	// is visible now and a power loss may still bring the old content back.
	// Callers that hold recovery state for the new content must keep it.
	ErrPublicationUncertain = errors.New("configuration was replaced, but could not be confirmed on stable storage")
)

// syncConfigDir is the seam for the directory flush after the rename.
var syncConfigDir = SyncDir

// Snapshot is a content fingerprint for a particular config path. It contains
// no plaintext secrets. Only ReadSnapshot can produce a usable snapshot.
// Detecting edits does not claim to lock out non-cooperating external editors.
type Snapshot struct {
	path   string
	exists bool
	digest [sha256.Size]byte
}

// ReadSnapshot observes current bytes (or absence) without parsing or modifying
// them. SaveIfUnchanged later compares the same observation under the save lock.
func ReadSnapshot(path string) (Snapshot, error) {
	path, err := configTarget(path)
	if err != nil {
		return Snapshot{}, err
	}
	return readSnapshot(path, nil)
}

// When requested, retain the exact bytes hashed through the checked descriptor.
func readSnapshot(path string, content *bytes.Buffer) (Snapshot, error) {
	s := Snapshot{path: path}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	if !info.Mode().IsRegular() {
		return Snapshot{}, errors.New("config destination must be a regular file, not a symlink or directory")
	}
	file, err := os.Open(path)
	if err != nil {
		return Snapshot{}, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return Snapshot{}, err
	}
	if !os.SameFile(info, opened) {
		return Snapshot{}, ErrConfigChanged
	}
	// Read through the checked file descriptor, not a second path lookup.
	h := sha256.New()
	var dst io.Writer = h
	if content != nil {
		dst = io.MultiWriter(h, content)
	}
	if _, err := io.Copy(dst, file); err != nil {
		return Snapshot{}, err
	}
	current, err := os.Lstat(path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(opened, current) {
		return Snapshot{}, ErrConfigChanged
	}
	s.exists = true
	copy(s.digest[:], h.Sum(nil))
	return s, nil
}

// Save validates and atomically publishes a config, serialized with all other
// Papio config writers. Temporary/final file modes retain their prior behavior.
// Use SaveIfUnchanged for a read-modify-write operation such as migration.
// It backs up an existing file like SaveWithBackup, discarding the report.
func Save(cfg Config, path string) error {
	_, err := saveBackup(cfg, path, nil, nil)
	return err
}

// SaveWithBackup is Save that also reports the backup path ("" when none).
func SaveWithBackup(cfg Config, path string) (string, error) {
	return saveBackup(cfg, path, nil, nil)
}

// SaveIfUnchanged publishes only if current bytes/existence still match the
// snapshot. Failed publication keeps the prior config. An external edit
// observed while staging is checked again just before rename; external
// programs are not required to honor Papio's lock.
//
// The save re-encodes the config from the struct, so comments and layout in an
// existing file are lost. Before replacing an existing file whose bytes differ,
// the previous bytes are written to BackupPath(path) (mode 0600, replacing any
// older backup) through a temp file and rename. If that backup cannot be
// written, the save fails and the config is untouched. The backup is
// plaintext: it may hold literal legacy secrets. Mode 0600 matches the
// original file, so it adds no exposure to other local users, but it is a
// second copy that the user must delete when they migrate secrets. A fresh
// file, or an unchanged one, creates no backup.
func SaveIfUnchanged(cfg Config, path string, snapshot Snapshot) error {
	_, err := saveBackup(cfg, path, &snapshot, nil)
	return err
}

// SaveIfUnchangedWithBackup is SaveIfUnchanged that also reports the backup
// path ("" when none was written).
func SaveIfUnchangedWithBackup(cfg Config, path string, snapshot Snapshot) (string, error) {
	return saveBackup(cfg, path, &snapshot, nil)
}

// BackupPath is where a save keeps the previous bytes of the config at path.
func BackupPath(path string) string { return path + ".bak" }

// stageConfig returns a closed, flushed temporary file for the caller to rename.
func stageConfig(dir, pattern string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// beforePublish is an internal test seam for interruption and edit oracles.
func save(cfg Config, path string, expected *Snapshot, beforePublish func() error) error {
	_, err := saveBackup(cfg, path, expected, beforePublish)
	return err
}

func saveBackup(cfg Config, path string, expected *Snapshot, beforePublish func() error) (string, error) {
	cfg = cfg.clone()
	if _, err := cfg.RequireAccessMode(); err != nil {
		return "", err
	}
	if err := cfg.validate(); err != nil {
		return "", err
	}
	data, err := toml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encoding config: %w", err)
	}
	path, err = configTarget(path)
	if err != nil {
		return "", err
	}
	if expected != nil && (expected.path == "" || normalizeConfigTarget(expected.path) != normalizeConfigTarget(path)) {
		return "", ErrConfigChanged
	}
	dir := filepath.Dir(path)
	_, statErr := os.Stat(dir)
	created := errors.Is(statErr, os.ErrNotExist)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// Tighten only what papio owns: a directory it just created, or its own
	// default config directory. A user-supplied --config path may live in $HOME,
	// the working directory or a shared directory, whose mode is not ours to change.
	if created || isDefaultConfigDir(dir) {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	}
	lock, err := lockConfig(filepath.Join(dir, "."+normalizeConfigTarget(filepath.Base(path))+".lock"))
	if err != nil {
		return "", err
	}
	defer lock.Close() // OS releases the lock even if the process exits.
	var old bytes.Buffer
	initial, err := readSnapshot(path, &old)
	if err != nil {
		return "", err
	}
	if expected != nil && (initial.exists != expected.exists || initial.digest != expected.digest) {
		return "", ErrConfigChanged
	}
	name, err := stageConfig(dir, ".config-*.tmp", data)
	if err != nil {
		return "", err
	}
	defer os.Remove(name)
	// Finish both slow writes before checking for an external edit.
	var stagedBackup string
	if initial.exists && !bytes.Equal(old.Bytes(), data) {
		stagedBackup, err = stageConfig(dir, ".config-bak-*.tmp", old.Bytes())
		if err != nil {
			return "", fmt.Errorf("saving previous config to %s: %w", BackupPath(path), err)
		}
		defer os.Remove(stagedBackup)
	}
	if beforePublish != nil {
		if err := beforePublish(); err != nil {
			return "", err
		}
	}
	current, err := readSnapshot(path, nil)
	if err != nil {
		return "", err
	}
	if current != initial {
		return "", ErrConfigChanged
	}
	backup := ""
	if stagedBackup != "" {
		dest := BackupPath(path)
		if err := os.Rename(stagedBackup, dest); err != nil {
			return "", fmt.Errorf("saving previous config to %s: %w", dest, err)
		}
		backup = dest
	}
	if err := os.Rename(name, path); err != nil {
		return backup, err
	}
	// The temporary file's data is durable, but the rename lives in the
	// directory. Until the directory is flushed a power loss can restore the
	// old config after this function has reported success.
	if err := syncConfigDir(dir); err != nil {
		return backup, fmt.Errorf("%w: %w", ErrPublicationUncertain, err)
	}
	return backup, nil
}

// isDefaultConfigDir reports whether dir is the papio config directory
// returned by Dir, comparing by file identity so symlinked spellings match.
func isDefaultConfigDir(dir string) bool {
	want, err := os.Stat(Dir())
	if err != nil {
		return false
	}
	got, err := os.Stat(dir)
	if err != nil {
		return false
	}
	return os.SameFile(want, got)
}

// foldConfigPath maps every case alias of a path onto one canonical spelling by
// replacing each rune with the smallest member of its Unicode simple-fold
// orbit. Unlike strings.ToLower it never expands a rune ('İ' stays one rune).
func foldConfigPath(path string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < least {
				least = f
			}
		}
		return least
	}, path)
}

// configTarget folds relative paths and symlinked parent-directory aliases onto
// one lock path, while the final component must itself remain a regular file.
func configTarget(path string) (string, error) {
	if path == "" {
		path = filepath.Join(Dir(), "config.toml")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(absolute)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Join(resolved, filepath.Base(absolute)), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", err
		}
		missing = append(missing, filepath.Base(dir))
		dir = parent
	}
}
