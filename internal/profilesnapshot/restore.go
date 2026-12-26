// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package profilesnapshot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"papio/internal/config"
	"papio/internal/store"
)

// RestoreOptions names a snapshot and the new profile it becomes.
type RestoreOptions struct {
	Snapshot string
	// DataDir must not exist or must be an empty directory.
	DataDir string
	// ConfigPath must not exist.
	ConfigPath string
}

// MissingPath is a configured path that does not exist on this computer.
type MissingPath struct {
	Setting string `json:"setting"`
	Path    string `json:"path"`
}

// RestoreResult reports a restored profile and what still needs a person.
type RestoreResult struct {
	Snapshot     string `json:"snapshot"`
	DataDir      string `json:"data_dir"`
	Config       string `json:"config"`
	CreatedAt    string `json:"created_at"`
	PapioVersion string `json:"papio_version"`
	// SchemaVersion is the snapshot's schema; RestoredSchemaVersion is the
	// schema after this binary's migrations.
	SchemaVersion         int                     `json:"schema_version"`
	RestoredSchemaVersion int                     `json:"restored_schema_version"`
	Artifacts             int                     `json:"artifacts"`
	SkippedArtifacts      []string                `json:"skipped_artifacts"`
	RemovedSettings       []config.RemovedSetting `json:"removed_settings"`
	MissingPaths          []MissingPath           `json:"missing_paths"`
	// PendingFilesMissing counts files that waited for validation or review
	// and did not travel with the snapshot.
	PendingFilesMissing int `json:"pending_files_missing"`
	// UnconfirmedImports counts papers whose Zotero import had no confirmed
	// outcome when the snapshot was made.
	UnconfirmedImports int `json:"unconfirmed_imports"`

	// Loaded is the restored configuration, for the caller's credential check.
	Loaded config.Config `json:"-"`
}

// Restore builds the profile beside its destination, and moves it into place
// only when every check has passed. Nothing exists at DataDir or ConfigPath
// until then, and a failure removes what was built.
func Restore(ctx context.Context, opts RestoreOptions) (*RestoreResult, error) {
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, err
	}
	configPath, err := filepath.Abs(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(configPath); err == nil {
		return nil, refusef("the config %s already exists; restore creates a new profile and never replaces one. Name a new file with --config", configPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	noConfig, err := config.ReadSnapshot(configPath)
	if err != nil {
		return nil, err
	}
	emptyDir, err := checkDestination(dataDir)
	if err != nil {
		return nil, err
	}

	// The stage sits on the destination's volume, so the final move is one
	// rename. Missing parents are created only after verification.
	parent := filepath.Dir(dataDir)
	for {
		if info, err := os.Stat(parent); err == nil && info.IsDir() {
			break
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		} else if err == nil || filepath.Dir(parent) == parent {
			return nil, refusef("cannot create %s: %s is not a directory", dataDir, parent)
		}
		parent = filepath.Dir(parent)
	}
	stage, err := os.MkdirTemp(parent, ".papio-restore-*")
	if err != nil {
		return nil, refusef("cannot write to %s: %w", parent, err)
	}
	defer func() { _ = os.RemoveAll(stage) }()

	manifest, err := unpack(ctx, opts.Snapshot, stage, func(string) bool { return true })
	if err != nil {
		return nil, err
	}
	cfg, err := checkContents(ctx, stage, manifest)
	if err != nil {
		return nil, err
	}
	result := &RestoreResult{
		Snapshot: opts.Snapshot, DataDir: dataDir, Config: configPath,
		CreatedAt: manifest.CreatedAt, PapioVersion: manifest.PapioVersion, SchemaVersion: manifest.SchemaVersion,
		Artifacts: manifest.Artifacts(), SkippedArtifacts: append([]string{}, manifest.SkippedArtifacts...),
		RemovedSettings: append([]config.RemovedSetting{}, manifest.RemovedSettings...),
	}
	stagedData := filepath.Join(stage, "data")
	if err := os.MkdirAll(filepath.Join(stagedData, "artifacts"), 0o700); err != nil {
		return nil, err
	}
	if err := relocateData(ctx, stagedData, cfg.DataDir, dataDir, result); err != nil {
		return nil, err
	}
	for _, f := range manifest.Files {
		if filepath.Ext(f.Path) == ".pdf" && f.Path == dataPrefix+"artifacts/"+f.SHA256+".pdf" {
			// Published PDFs are read-only (artifact.Store.Promote).
			if err := os.Chmod(filepath.Join(stage, filepath.FromSlash(f.Path)), 0o400); err != nil {
				return nil, err
			}
		}
	}
	for _, dir := range []string{filepath.Join(stagedData, "artifacts"), stagedData} {
		if err := config.SyncDir(dir); err != nil {
			return nil, err
		}
	}
	relocateConfig(&cfg, dataDir)
	cfg.Path = configPath
	if _, err := cfg.Encode(); err != nil {
		return nil, refusef("this papio cannot use the snapshot's config: %w", err)
	}
	result.Loaded = cfg
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(dataDir), 0o700); err != nil {
		return nil, err
	}
	if emptyDir {
		// Remove refuses a directory that has gained a file since the check.
		if err := os.Remove(dataDir); err != nil {
			return nil, refusef("%s is no longer empty; nothing was restored: %w", dataDir, err)
		}
	}
	undo := func(cause error) error {
		if emptyDir {
			cause = errors.Join(cause, os.Mkdir(dataDir, 0o700))
		}
		return cause
	}
	if err := os.Rename(stagedData, dataDir); err != nil {
		return nil, undo(fmt.Errorf("moving the restored data into place: %w", err))
	}
	if err := config.SaveIfUnchanged(cfg, configPath, noConfig); err != nil {
		if errors.Is(err, config.ErrPublicationUncertain) {
			return nil, err // both parts are in place; only their durability is in doubt
		}
		// A profile without its config is not a restored profile.
		if backErr := os.Rename(dataDir, stagedData); backErr != nil {
			return nil, fmt.Errorf("saving %s failed (%w) and the restored data stayed in %s: %w", configPath, err, dataDir, backErr)
		}
		return nil, undo(fmt.Errorf("saving %s: %w", configPath, err))
	}
	result.MissingPaths = missingPaths(cfg)
	return result, config.SyncDir(filepath.Dir(dataDir))
}

// checkDestination reports whether dataDir is an existing empty directory.
func checkDestination(dataDir string) (bool, error) {
	info, err := os.Lstat(dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, refusef("%s is not a directory", dataDir)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return false, err
	}
	if len(entries) > 0 {
		return false, refusef("the data directory %s is not empty; restore only fills a new one. Name another with --data-dir", dataDir)
	}
	return true, nil
}

// relocateData migrates the staged database to this binary's schema and
// points it at its new directory.
func relocateData(ctx context.Context, staged, oldDir, newDir string, result *RestoreResult) (err error) {
	db, err := store.Open(ctx, staged)
	if err != nil {
		return fmt.Errorf("opening the restored database: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if result.RestoredSchemaVersion, err = db.UserVersion(ctx); err != nil {
		return err
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// artifact.Store derives the path from the digest, and so does this.
	prefix := filepath.Join(newDir, "artifacts") + string(filepath.Separator)
	if _, err := tx.ExecContext(ctx, `UPDATE artifacts SET path = ? || sha256 || '.pdf'`, prefix); err != nil {
		return err
	}
	for _, column := range []struct{ table, name string }{
		{"human_actions", "quarantine_path"},
		{"pdf_grabs", "quarantine_path"},
		{"artifact_publications", "quarantine_path"},
		{"exports", "path"},
	} {
		if err := relocateColumn(ctx, tx, column.table, column.name, oldDir, newDir); err != nil {
			return fmt.Errorf("relocating %s.%s: %w", column.table, column.name, err)
		}
	}
	// A cached Zotio plan is a file, sealed by a digest over absolute paths.
	// Neither the file nor the paths survive the move, and a row without its
	// file blocks the paper's import for good. Without the row the next
	// import plans again, after syncing the library to find an existing item.
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT job_id) FROM exports
		 WHERE kind = 'zotio_apply' AND json_valid(result_json)
		   AND json_extract(result_json, '$.status') IN ('in_progress', 'ambiguous')`).
		Scan(&result.UnconfirmedImports); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM exports WHERE kind = 'zotio_plan'`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	pending, err := queryStrings(ctx, db.DB(), pendingFilesSQL)
	if err != nil {
		return err
	}
	for _, file := range pending {
		if rel, inside := relativeTo(file, newDir); inside {
			file = filepath.Join(staged, filepath.FromSlash(rel))
		}
		if _, err := os.Lstat(file); err != nil {
			result.PendingFilesMissing++
		}
	}
	return nil
}

func relocateColumn(ctx context.Context, tx *sql.Tx, table, column, oldDir, newDir string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT `+column+` FROM `+table+` WHERE COALESCE(`+column+`, '') <> ''`) // #nosec G202 -- fixed names from relocateData
	if err != nil {
		return err
	}
	moves := map[string]string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			_ = rows.Close()
			return err
		}
		if rel, inside := relativeTo(value, oldDir); inside {
			moves[value] = filepath.Join(newDir, filepath.FromSlash(rel))
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for from, to := range moves {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET `+column+` = ? WHERE `+column+` = ?`, to, from); err != nil { // #nosec G202 -- fixed names from relocateData
			return err
		}
	}
	return nil
}

// relocateConfig points cfg at newDir, with every setting that named a path
// inside the old data directory.
func relocateConfig(cfg *config.Config, newDir string) {
	oldDir := cfg.DataDir
	move := func(field *string) {
		if rel, inside := relativeTo(*field, oldDir); inside {
			*field = filepath.Join(newDir, filepath.FromSlash(rel))
		}
	}
	move(&cfg.Browser.AdoptionRoot)
	move(&cfg.Filing.Folder)
	move(&cfg.Zotio.Executable)
	for i := range cfg.Library.Sources {
		move(&cfg.Library.Sources[i].Path)
	}
	cfg.DataDir = newDir
}

// missingPaths lists configured locations outside the data directory that a
// person has to create or correct on this computer.
func missingPaths(cfg config.Config) []MissingPath {
	missing := []MissingPath{}
	check := func(setting, path string) {
		if path == "" {
			return
		}
		full := config.ExpandHome(path)
		if _, err := os.Stat(full); err != nil {
			missing = append(missing, MissingPath{setting, path})
		}
	}
	check("browser.download_adoption_root", cfg.Browser.AdoptionRoot)
	check("filing.folder", cfg.Filing.Folder)
	if filepath.Base(cfg.Zotio.Executable) != cfg.Zotio.Executable {
		check("zotio.executable", cfg.Zotio.Executable)
	}
	for _, s := range cfg.Library.Sources {
		check("library.sources."+s.Name, s.Path)
	}
	return missing
}
