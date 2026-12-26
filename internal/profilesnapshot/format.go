// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package profilesnapshot writes, verifies and restores a whole papio profile
// as one file (ADR-0034). The file is a tar archive whose first entry,
// manifest.json, lists every other entry with its size and SHA-256:
//
//	manifest.json           papio-profile-snapshot/1
//	config.toml             the config without literal credentials
//	data/papio.db           one consistent copy of the database
//	data/artifacts/*.pdf    the validated PDFs the database names, once each
//	data/campaigns/*.json   campaign manifests
//	data/batches/*.json     batch manifests
//
// Entries under data/ keep their path relative to the data directory. Files
// awaiting validation, captures and logs are absent unless asked for. The
// digests detect damage; they do not authenticate who wrote the file.
package profilesnapshot

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"papio/internal/config"
	"papio/internal/store"
)

const (
	// Format is the manifest's format identifier.
	Format = "papio-profile-snapshot/1"
	// MinSchemaVersion is the oldest database schema a snapshot can hold: the
	// schema current when the format was introduced. Restore's queries may
	// assume every table that schema has.
	MinSchemaVersion = 66

	manifestName = "manifest.json"
	configName   = "config.toml"
	dataPrefix   = "data/"
	databaseName = dataPrefix + "papio.db"

	// maxManifestBytes bounds the one entry read into memory. An inventory
	// line is under 200 bytes, so this admits several hundred thousand files.
	maxManifestBytes = 128 << 20
)

// Refusal is an error whose text is written for the person who ran the
// command, so a caller may show it unchanged.
type Refusal struct{ err error }

func (r *Refusal) Error() string { return r.err.Error() }
func (r *Refusal) Unwrap() error { return r.err }

func refusef(format string, args ...any) error {
	return &Refusal{fmt.Errorf(format, args...)}
}

// File is one inventory line.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// CredentialReference is one integration's credential binding. The reference
// names a record in an OS store or an environment variable; it is not a
// secret and does not travel with one.
type CredentialReference struct {
	Target    string `json:"target"`
	Reference string `json:"reference"`
}

// Manifest describes a snapshot.
type Manifest struct {
	Format        string `json:"format"`
	CreatedAt     string `json:"created_at"`
	PapioVersion  string `json:"papio_version"`
	SchemaVersion int    `json:"schema_version"`

	IncludesDiagnostics bool `json:"includes_diagnostics"`
	IncludesQuarantine  bool `json:"includes_quarantine"`
	IncludesCommands    bool `json:"includes_commands"`

	// RemovedSettings names the config settings left out, never their values.
	RemovedSettings []config.RemovedSetting `json:"removed_settings"`
	Credentials     []CredentialReference   `json:"credentials"`
	// SkippedArtifacts are PDFs the database refers to whose bytes were
	// missing or damaged when the snapshot was made with SkipDamaged.
	SkippedArtifacts []string `json:"skipped_artifacts"`
	Files            []File   `json:"files"`
}

// Artifacts counts the PDFs the snapshot holds.
func (m *Manifest) Artifacts() int {
	n := 0
	for _, f := range m.Files {
		if strings.HasPrefix(f.Path, dataPrefix+"artifacts/") {
			n++
		}
	}
	return n
}

// Bytes sums the sizes of the inventory.
func (m *Manifest) Bytes() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// validate checks everything the manifest claims before any other entry is
// read, so a snapshot this binary cannot restore is refused first.
func (m *Manifest) validate() error {
	if m.Format != Format {
		return refusef("this is not a %s file (format %q); a newer papio may have written it", Format, m.Format)
	}
	latest, err := store.LatestSchemaVersion()
	if err != nil {
		return err
	}
	if m.SchemaVersion > latest {
		return refusef("the snapshot's database schema %d is newer than this papio supports (%d); update papio", m.SchemaVersion, latest)
	}
	if m.SchemaVersion < MinSchemaVersion {
		return refusef("the snapshot's database schema %d is older than the format allows (%d)", m.SchemaVersion, MinSchemaVersion)
	}
	seen := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		if err := validEntry(f); err != nil {
			return refusef("the snapshot inventory is invalid: %w", err)
		}
		// Folded, because two names that differ only in case are one file on
		// a case-insensitive volume.
		key := strings.ToLower(f.Path)
		if seen[key] {
			return refusef("the snapshot inventory lists %q twice", f.Path)
		}
		seen[key] = true
	}
	for _, required := range []string{configName, databaseName} {
		if !seen[required] {
			return refusef("the snapshot has no %s", required)
		}
	}
	for _, sha := range m.SkippedArtifacts {
		if !validDigest(sha) {
			return refusef("the snapshot lists an invalid skipped artifact %q", sha)
		}
	}
	return nil
}

func validDigest(sha string) bool {
	raw, err := hex.DecodeString(sha)
	return err == nil && len(raw) == 32 && strings.ToLower(sha) == sha
}

// validEntry accepts only names this format defines. Restore writes entries
// to disk by name, so an unexpected name is refused rather than ignored.
func validEntry(f File) error {
	if f.Size < 0 || !validDigest(f.SHA256) {
		return fmt.Errorf("%q has an invalid size or digest", f.Path)
	}
	if f.Path == configName || f.Path == databaseName {
		return nil
	}
	rel, ok := strings.CutPrefix(f.Path, dataPrefix)
	if !ok || !portableName(rel) {
		return fmt.Errorf("unexpected entry %q", f.Path)
	}
	dir, base := path.Split(rel)
	switch {
	case dir == "artifacts/":
		if base != f.SHA256+".pdf" {
			return fmt.Errorf("artifact %q does not carry its own digest as its name", f.Path)
		}
		return nil
	case dir == "campaigns/" || dir == "batches/":
		if strings.HasSuffix(base, ".json") {
			return nil
		}
	case dir == "" && (base == "daemon.log" || base == "native-host.log"),
		strings.HasPrefix(dir, "captures/"),
		strings.HasPrefix(dir, "quarantine/"):
		return nil
	}
	return fmt.Errorf("unexpected entry %q", f.Path)
}

// portableName reports whether rel is a plain relative slash path that names
// the same file on every platform.
func portableName(rel string) bool {
	if rel == "" || path.Clean(rel) != rel || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return false
	}
	return !strings.ContainsFunc(rel, func(r rune) bool { return r < 0x20 || r == 0x7f || strings.ContainsRune(`\:`, r) })
}

// IsRefusal reports whether err carries text meant for the person.
func IsRefusal(err error) bool {
	var refusal *Refusal
	return errors.As(err, &refusal)
}
