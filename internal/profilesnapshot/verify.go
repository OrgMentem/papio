// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package profilesnapshot

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"papio/internal/artifact"
	"papio/internal/config"
	"papio/internal/store"
)

// Verify checks a snapshot completely and changes nothing: every entry's
// digest, the schema version, the database's integrity, and that each PDF the
// database refers to is present or listed as skipped.
func Verify(ctx context.Context, path string) (*Summary, error) {
	stage, err := os.MkdirTemp("", "papio-snapshot-verify-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	return verifyIn(ctx, path, stage)
}

func verifyIn(ctx context.Context, path, stage string) (*Summary, error) {
	manifest, err := unpack(ctx, path, stage, func(name string) bool {
		return name == configName || name == databaseName
	})
	if err != nil {
		return nil, err
	}
	if _, err := checkContents(ctx, stage, manifest); err != nil {
		return nil, err
	}
	sha, _, err := artifact.HashFile(path)
	if err != nil {
		return nil, err
	}
	return &Summary{
		Path: path, SHA256: sha, Format: manifest.Format, CreatedAt: manifest.CreatedAt,
		PapioVersion: manifest.PapioVersion, SchemaVersion: manifest.SchemaVersion,
		Files: len(manifest.Files), Artifacts: manifest.Artifacts(), Bytes: manifest.Bytes(),
		SkippedArtifacts: len(manifest.SkippedArtifacts), RemovedSettings: manifest.RemovedSettings,
	}, nil
}

// unpack reads the whole archive, checks every entry against the inventory,
// and writes those keep selects below stage.
func unpack(ctx context.Context, path, stage string, keep func(string) bool) (*Manifest, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, refusef("cannot read the snapshot: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, refusef("%s is not a regular file", path)
	}
	in, err := os.Open(path)
	if err != nil {
		return nil, refusef("cannot read the snapshot: %w", err)
	}
	defer func() { _ = in.Close() }()
	tr := tar.NewReader(contextReader{ctx, in})
	// damaged keeps a cancelled read from being reported as a bad file.
	damaged := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return refusef("the snapshot is damaged or is not a papio snapshot: %w", err)
	}

	header, err := tr.Next()
	if err != nil {
		return nil, damaged(err)
	}
	if header.Name != manifestName || header.Typeflag != tar.TypeReg || header.Size > maxManifestBytes {
		return nil, refusef("%s is not a papio snapshot: it does not begin with a manifest", path)
	}
	var manifest Manifest
	if err := json.NewDecoder(tr).Decode(&manifest); err != nil {
		return nil, damaged(err)
	}
	if err := manifest.validate(); err != nil {
		return nil, err
	}
	expected := make(map[string]File, len(manifest.Files))
	for _, f := range manifest.Files {
		expected[f.Path] = f
	}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, damaged(err)
		}
		want, ok := expected[header.Name]
		if !ok || header.Typeflag != tar.TypeReg {
			return nil, refusef("the snapshot holds %q, which its inventory does not list", header.Name)
		}
		delete(expected, header.Name)
		if header.Size != want.Size {
			return nil, refusef("the snapshot is damaged: %s has size %d, want %d", want.Path, header.Size, want.Size)
		}
		dest := ""
		if keep(want.Path) {
			dest = filepath.Join(stage, filepath.FromSlash(want.Path))
		}
		got, err := copyHashed(tr, dest)
		if err != nil {
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				return nil, err // this computer's disk, not the snapshot
			}
			return nil, damaged(err)
		}
		if got != want.SHA256 {
			return nil, refusef("the snapshot is damaged: %s does not match its digest", want.Path)
		}
	}
	for name := range expected {
		return nil, refusef("the snapshot is damaged: %s is missing", name)
	}
	return &manifest, nil
}

// copyHashed returns the digest of r, writing it to dest unless dest is empty.
func copyHashed(r io.Reader, dest string) (string, error) {
	h := sha256.New()
	if dest == "" {
		_, err := io.Copy(h, r)
		return hex.EncodeToString(h.Sum(nil)), err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return "", err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(io.MultiWriter(out, h), r)
	if err == nil {
		err = out.Sync()
	}
	return hex.EncodeToString(h.Sum(nil)), errors.Join(err, out.Close())
}

// checkContents checks what digests cannot: that the parts agree with each
// other and that this binary can use them.
func checkContents(ctx context.Context, stage string, manifest *Manifest) (config.Config, error) {
	cfg, err := config.Load(filepath.Join(stage, configName))
	if err != nil {
		return cfg, refusef("this papio cannot use the snapshot's config: %w", err)
	}
	if _, removed := cfg.Portable(true); len(removed) > 0 {
		return cfg, refusef("the snapshot's config holds a literal credential for %s, which papio never writes", removed[0].Setting)
	}
	dbPath := filepath.Join(stage, filepath.FromSlash(databaseName))
	version, err := store.FileSchemaVersion(ctx, dbPath)
	if err != nil {
		return cfg, refusef("the snapshot's database cannot be read: %w", err)
	}
	if version != manifest.SchemaVersion {
		return cfg, refusef("the snapshot's database has schema %d but its manifest says %d", version, manifest.SchemaVersion)
	}
	if err := checkIntegrity(ctx, dbPath); err != nil {
		return cfg, err
	}
	refs, err := readReferences(ctx, dbPath)
	if err != nil {
		return cfg, refusef("the snapshot's database cannot be read: %w", err)
	}
	known := make(map[string]bool, len(refs.artifacts))
	for _, sha := range refs.artifacts {
		known[sha] = true
	}
	present := map[string]bool{}
	for _, sha := range manifest.SkippedArtifacts {
		present[sha] = true
	}
	for _, f := range manifest.Files {
		if !strings.HasPrefix(f.Path, dataPrefix+"artifacts/") {
			continue
		}
		if !known[f.SHA256] {
			return cfg, refusef("the snapshot holds PDF %s, which its database does not know", f.SHA256)
		}
		present[f.SHA256] = true
	}
	for sha := range refs.required {
		if !present[sha] {
			return cfg, refusef("the snapshot's database refers to PDF %s, which the snapshot does not hold", sha)
		}
	}
	return cfg, nil
}

func checkIntegrity(ctx context.Context, dbPath string) error {
	db, err := sql.Open("sqlite", store.FileDSN(dbPath, "mode=ro&immutable=1"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return refusef("the snapshot's database cannot be read: %w", err)
	}
	if result != "ok" {
		return refusef("the snapshot's database is damaged: %s", result)
	}
	return nil
}
