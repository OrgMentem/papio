// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package profilesnapshot

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"papio/internal/artifact"
	"papio/internal/config"
	"papio/internal/store"
)

// CreateOptions describes one snapshot of a live profile.
type CreateOptions struct {
	Store     *store.Store
	Artifacts *artifact.Store
	// DataDir is the data directory Store and Artifacts live in.
	DataDir string
	// ConfigPath is the profile's config file. It is read from disk, never
	// taken from the running daemon, whose copy can hold resolved credentials.
	ConfigPath   string
	Output       string
	PapioVersion string

	IncludeDiagnostics bool
	IncludeQuarantine  bool
	IncludeCommands    bool
	// SkipDamaged leaves out, and lists, PDFs whose bytes are missing or no
	// longer match their digest. Without it such a PDF fails the snapshot.
	SkipDamaged bool
}

// Summary reports a written or verified snapshot.
type Summary struct {
	Path string `json:"path"`
	// SHA256 is the digest of the snapshot file itself.
	SHA256           string                  `json:"sha256"`
	Format           string                  `json:"format"`
	CreatedAt        string                  `json:"created_at"`
	PapioVersion     string                  `json:"papio_version"`
	SchemaVersion    int                     `json:"schema_version"`
	Files            int                     `json:"files"`
	Artifacts        int                     `json:"artifacts"`
	Bytes            int64                   `json:"bytes"`
	SkippedArtifacts int                     `json:"skipped_artifacts"`
	RemovedSettings  []config.RemovedSetting `json:"removed_settings"`
	// PendingFilesOmitted counts files that wait for validation or review
	// and are not in the snapshot.
	PendingFilesOmitted int `json:"pending_files_omitted"`
}

// source is one inventory entry and the file its bytes come from.
type source struct {
	File
	from string
}

// Create writes a verified snapshot to opts.Output, which must not exist.
//
// The order of the copies is the consistency argument. Campaign and batch
// manifests come first: they are written after the jobs they name, so a
// manifest that is older than the database only repeats a submission the
// database deduplicates, while a newer one would claim work the database does
// not hold. The database is one read transaction. The PDFs come last: a PDF
// is immutable, its row commits after its bytes are durable, and papio never
// deletes one that a job refers to, so every PDF the copy names is still there.
func Create(ctx context.Context, opts CreateOptions) (*Summary, error) {
	output, err := checkOutput(opts.Output, opts.DataDir)
	if err != nil {
		return nil, err
	}
	profile, err := os.OpenRoot(opts.DataDir)
	if err != nil {
		return nil, err
	}
	defer profile.Close()
	stage, err := os.MkdirTemp(filepath.Dir(output), ".papio-snapshot-*")
	if err != nil {
		return nil, refusef("cannot write to %s: %w", filepath.Dir(output), err)
	}
	defer func() { _ = os.RemoveAll(stage) }()

	manifest := &Manifest{
		Format: Format, CreatedAt: store.Now(), PapioVersion: opts.PapioVersion,
		IncludesDiagnostics: opts.IncludeDiagnostics, IncludesQuarantine: opts.IncludeQuarantine,
		IncludesCommands: opts.IncludeCommands, Credentials: []CredentialReference{}, SkippedArtifacts: []string{},
	}
	var sources []source
	add := func(name, from string) error {
		sha, size, err := artifact.HashFile(from)
		if err != nil {
			return err
		}
		sources = append(sources, source{File{Path: name, Size: size, SHA256: sha}, from})
		return nil
	}

	stagedConfig := filepath.Join(stage, configName)
	if err := stageConfig(opts, manifest, stagedConfig); err != nil {
		return nil, err
	}
	if err := add(configName, stagedConfig); err != nil {
		return nil, err
	}

	// stageLive copies a file that can change or vanish while the snapshot
	// runs. One that is gone was not part of the profile any more.
	stageLive := func(rel string) error {
		name := dataPrefix + filepath.ToSlash(rel)
		if !portableName(filepath.ToSlash(rel)) {
			return nil
		}
		staged := filepath.Join(stage, filepath.FromSlash(name))
		err := copyLive(ctx, profile, rel, staged)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return add(name, staged)
	}
	for _, dir := range []string{"campaigns", "batches"} {
		entries, err := fs.ReadDir(profile.FS(), dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".json") {
				if err := stageLive(filepath.Join(dir, entry.Name())); err != nil {
					return nil, err
				}
			}
		}
	}

	stagedDB := filepath.Join(stage, "papio.db")
	if err := opts.Store.BackupTo(ctx, stagedDB); err != nil {
		return nil, err
	}
	if err := add(databaseName, stagedDB); err != nil {
		return nil, err
	}
	if manifest.SchemaVersion, err = store.FileSchemaVersion(ctx, stagedDB); err != nil {
		return nil, err
	}
	refs, err := readReferences(ctx, stagedDB)
	if err != nil {
		return nil, err
	}
	for _, sha := range refs.artifacts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		from, err := opts.Artifacts.ArtifactPath(sha)
		if err != nil {
			return nil, err
		}
		from, err = filepath.Rel(opts.DataDir, from)
		if err != nil {
			return nil, err
		}
		got, size, err := hashStored(ctx, profile, from)
		if err != nil || got != sha {
			// A row no job refers to can precede its bytes: publication
			// records the row first. Only a referenced PDF is a loss.
			if !refs.required[sha] {
				continue
			}
			manifest.SkippedArtifacts = append(manifest.SkippedArtifacts, sha)
			continue
		}
		sources = append(sources, source{File{dataPrefix + "artifacts/" + sha + ".pdf", size, sha}, from})
	}
	if n := len(manifest.SkippedArtifacts); n > 0 && !opts.SkipDamaged {
		return nil, refusef("%d stored PDF(s) are missing or damaged, the first is %s; nothing was written. Use --skip-damaged to snapshot everything else", n, manifest.SkippedArtifacts[0])
	}
	pending := 0
	for _, file := range refs.pending {
		rel, inside := relativeTo(file, opts.DataDir)
		if _, err := os.Lstat(file); err != nil {
			continue
		}
		if !opts.IncludeQuarantine || !inside || !strings.HasPrefix(filepath.ToSlash(rel), "quarantine/") {
			pending++
			continue
		}
		if err := stageLive(filepath.FromSlash(rel)); err != nil {
			return nil, err
		}
	}
	if opts.IncludeDiagnostics {
		if err := stageDiagnostics(opts.DataDir, stageLive); err != nil {
			return nil, err
		}
	}

	for _, s := range sources {
		manifest.Files = append(manifest.Files, s.File)
	}
	archive := filepath.Join(stage, "archive")
	if err := writeArchive(ctx, profile, archive, manifest, sources); err != nil {
		return nil, err
	}
	// Read the finished file back the way restore will.
	summary, err := verifyIn(ctx, archive, filepath.Join(stage, "check"))
	if err != nil {
		return nil, fmt.Errorf("the new snapshot failed its own verification: %w", err)
	}
	if err := publishExclusive(archive, output); err != nil {
		return nil, err
	}
	summary.Path, summary.PendingFilesOmitted = output, pending
	return summary, nil
}

// checkOutput resolves the destination and refuses one that exists or lies in
// the data directory, where it would share the fate of what it protects.
func checkOutput(output, dataDir string) (string, error) {
	if output == "" || !filepath.IsAbs(output) {
		return "", refusef("the snapshot path must be absolute")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return "", refusef("cannot use %s: %w", filepath.Dir(output), err)
	}
	output = filepath.Join(parent, filepath.Base(output))
	if _, err := os.Lstat(output); err == nil {
		return "", refusef("%s already exists; a snapshot never replaces a file", output)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	data, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(data, output); err == nil && filepath.IsLocal(rel) {
		return "", refusef("%s is inside the data directory; choose a path outside %s", output, data)
	}
	return output, nil
}

func stageConfig(opts CreateOptions, manifest *Manifest, dest string) error {
	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return refusef("reading the config: %w", err)
	}
	if filepath.Clean(cfg.DataDir) != filepath.Clean(opts.DataDir) {
		return refusef("the config now names another data directory (%s) than the running daemon uses (%s); run 'papio daemon stop' and try again", cfg.DataDir, opts.DataDir)
	}
	portable, removed := cfg.Portable(opts.IncludeCommands)
	manifest.RemovedSettings = removed
	for _, binding := range portable.CredentialBindings() {
		if binding.Reference != "" {
			manifest.Credentials = append(manifest.Credentials, CredentialReference{binding.Target, binding.Reference})
		}
	}
	data, err := portable.Encode()
	if err != nil {
		return refusef("the config cannot be saved: %w", err)
	}
	return os.WriteFile(dest, data, 0o600)
}

func stageDiagnostics(dataDir string, stageLive func(string) error) error {
	for _, log := range []string{"daemon.log", "native-host.log"} {
		if err := stageLive(log); err != nil {
			return err
		}
	}
	root := filepath.Join(dataDir, "captures")
	return filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dataDir, file)
		if err != nil {
			return err
		}
		return stageLive(rel)
	})
}

// references is what the database says must accompany it.
type references struct {
	artifacts []string        // every artifact row, sorted
	required  map[string]bool // artifacts a job, filing or watch refers to
	pending   []string        // files awaiting validation or review
}

const requiredArtifactsSQL = `
	SELECT artifact_sha256 FROM job_artifacts
	UNION SELECT artifact_sha256 FROM jobs WHERE COALESCE(artifact_sha256, '') <> ''
	UNION SELECT artifact_sha256 FROM managed_filings
	UNION SELECT artifact_sha256 FROM publication_watches`

// pendingFilesSQL names the only copies of files papio still has work to do on.
const pendingFilesSQL = `
	SELECT quarantine_path FROM human_actions WHERE status = 'open' AND quarantine_path <> ''
	UNION SELECT quarantine_path FROM pdf_grabs
	  WHERE quarantine_path <> '' AND state IN ('awaiting_file','quarantined','identified','parked_no_identifier')
	UNION SELECT quarantine_path FROM artifact_publications`

func readReferences(ctx context.Context, dbPath string) (references, error) {
	db, err := sql.Open("sqlite", store.FileDSN(dbPath, "mode=ro&immutable=1"))
	if err != nil {
		return references{}, err
	}
	defer func() { _ = db.Close() }()
	refs := references{required: map[string]bool{}}
	required, err := queryStrings(ctx, db, requiredArtifactsSQL)
	if err != nil {
		return refs, err
	}
	for _, sha := range required {
		refs.required[sha] = true
	}
	all, err := queryStrings(ctx, db, `SELECT sha256 FROM artifacts`)
	if err != nil {
		return refs, err
	}
	refs.artifacts = slices.Compact(slices.Sorted(slices.Values(append(all, required...))))
	refs.pending, err = queryStrings(ctx, db, pendingFilesSQL)
	return refs, err
}

func queryStrings(ctx context.Context, db *sql.DB, query string) ([]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

func writeArchive(ctx context.Context, profile *os.Root, dest string, manifest *Manifest, sources []source) (err error) {
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	tw := tar.NewWriter(out)
	now := time.Now().UTC().Truncate(time.Second)
	entry := func(name string, size int64, body io.Reader) error {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: 0o600, ModTime: now}); err != nil {
			return err
		}
		_, err := io.Copy(tw, contextReader{ctx, body})
		return err
	}
	if err := entry(manifestName, int64(len(encoded)), strings.NewReader(string(encoded))); err != nil {
		return err
	}
	for _, s := range sources {
		if err := func() error {
			open := os.Open
			if !filepath.IsAbs(s.from) {
				open = profile.Open
			}
			in, err := open(s.from)
			if err != nil {
				return err
			}
			defer func() { _ = in.Close() }()
			return entry(s.Path, s.Size, in)
		}(); err != nil {
			return fmt.Errorf("adding %s: %w", s.Path, err)
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return out.Sync()
}

func hashStored(ctx context.Context, profile *os.Root, name string) (string, int64, error) {
	in, err := profile.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, contextReader{ctx, in})
	return fmt.Sprintf("%x", hash.Sum(nil)), n, err
}

// copyLive copies the regular file at from. A symlink is refused, so a link
// planted in the data directory cannot pull in a file from elsewhere.
func copyLive(ctx context.Context, profile *os.Root, from, to string) error {
	info, err := profile.Lstat(from)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", from)
	}
	in, err := profile.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, contextReader{ctx, in})
	return errors.Join(err, out.Close())
}

// publishExclusive gives the finished file its name without replacing a file
// that took the name meanwhile. A volume that lacks hard links cannot
// publish atomically with this method; never replace a racing writer.
func publishExclusive(from, to string) error {
	err := os.Link(from, to)
	if errors.Is(err, fs.ErrExist) {
		return refusef("%s already exists; a snapshot never replaces a file", to)
	}
	if err != nil {
		return err
	}
	return config.SyncDir(filepath.Dir(to))
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// relativeTo returns the slash path of file under dir. Both may come from
// another platform, so either separator is accepted.
func relativeTo(file, dir string) (string, bool) {
	slash := func(s string) string { return strings.ReplaceAll(s, `\`, "/") }
	if !strings.Contains(dir, `\`) {
		slash = func(s string) string { return s }
	}
	base := strings.TrimRight(slash(dir), "/")
	rel, ok := strings.CutPrefix(slash(file), base+"/")
	return rel, ok && base != "" && portableName(rel)
}
