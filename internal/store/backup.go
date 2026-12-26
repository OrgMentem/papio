// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// BackupTo writes a consistent, self-contained copy of the live database to
// dest, which must not exist. It reads through its own connection, so the copy
// is one WAL read transaction: writers keep committing while it runs, and the
// copy holds none of what they commit after it began. VACUUM INTO also leaves
// out the pages SQLite freed, so deleted rows do not travel with the copy.
func (s *Store) BackupTo(ctx context.Context, dest string) error {
	if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		return fmt.Errorf("backup destination %s already exists", dest)
	}
	src, err := sql.Open("sqlite", FileDSN(s.path, "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	src.SetMaxOpenConns(1)
	if _, err := src.ExecContext(ctx, "VACUUM INTO ?", dest); err != nil {
		return fmt.Errorf("copying the database: %w", err)
	}
	return os.Chmod(dest, 0o600)
}

// FileSchemaVersion reads the schema version of a closed database file without
// migrating it or creating files beside it.
func FileSchemaVersion(ctx context.Context, path string) (int, error) {
	db, err := sql.Open("sqlite", FileDSN(path, "mode=ro&immutable=1"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	var version int
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

// LatestSchemaVersion is the newest schema this binary can open.
func LatestSchemaVersion() (int, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return 0, err
	}
	latest := 0
	for _, entry := range entries {
		number, _, _ := strings.Cut(entry.Name(), "_")
		if n, err := strconv.Atoi(number); err == nil && strings.HasSuffix(entry.Name(), ".sql") {
			latest = max(latest, n)
		}
	}
	return latest, nil
}
