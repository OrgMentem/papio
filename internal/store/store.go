// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package store owns the SQLite database: WAL, foreign keys, busy timeout,
// a single writer connection, numbered transactional migrations gated on
// PRAGMA user_version, startup integrity check, and append-only redacted
// events. Each Store caps its own pool at one connection so writes serialize
// in-process. The daemon additionally holds the data-directory instance lock
// for its whole life; `papio init` and `papio mcp` open the store in-process
// through bootstrap and do not take that lock.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// migrations is the migration set migrate reads. Tests replace it with a
// fixture set; production always reads the embedded files.
var migrations fs.FS = migrationFS

// Store wraps the single-writer database handle.
type Store struct {
	db   *sql.DB
	path string
}

// OpenTrace observes the two steps of Open that can take a long time on a
// large database, so a daemon can tell whoever waits for it that it is busy
// rather than hung. Both hooks run on the goroutine that called Open.
type OpenTrace struct {
	// Migrating runs once, before the first pending migration is applied,
	// with the schema version the database is at and the one it is moving to.
	// It does not run when the database is already current.
	Migrating func(from, to int)
	// Checking runs before the integrity check, which reads the whole file.
	Checking func()
}

type openTraceKey struct{}

// WithOpenTrace returns a context under which Open reports to trace.
func WithOpenTrace(ctx context.Context, trace *OpenTrace) context.Context {
	return context.WithValue(ctx, openTraceKey{}, trace)
}

func openTraceFrom(ctx context.Context) *OpenTrace {
	trace, _ := ctx.Value(openTraceKey{}).(*OpenTrace)
	return trace
}

// connectionPragmas configures every connection of a store.
const connectionPragmas = "_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"

// Open creates/opens the database at dir/papio.db, applies migrations, and
// verifies integrity. The connection pool is capped at one connection so all
// writes serialize in-process.
func Open(ctx context.Context, dir string) (*Store, error) {
	return open(ctx, dir, 0)
}

// open is the startup path with an optional migration ceiling. A non-zero
// ceiling models an older guard-capable binary while the current migration
// files are present in this source tree.
func open(ctx context.Context, dir string, migrationCeiling int) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating data dir: %w", err)
	}
	path := filepath.Join(dir, "papio.db")
	db, err := sql.Open("sqlite", FileDSN(path, connectionPragmas))
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	if err := s.migrate(ctx, migrationCeiling); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := ensurePdfGrabActiveSourceIndex(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if trace := openTraceFrom(ctx); trace != nil && trace.Checking != nil {
		trace.Checking()
	}
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		_ = db.Close()
		if err != nil {
			return nil, fmt.Errorf("integrity check on %s failed: %w", path, err)
		}
		return nil, fmt.Errorf("integrity check on %s returned %q, want \"ok\"", path, integrity)
	}
	return s, nil
}

// Close closes the handle.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle for package-internal query helpers elsewhere in papio.
func (s *Store) DB() *sql.DB { return s.db }

// Path returns the database file path (for doctor/backup).
func (s *Store) Path() string { return s.path }

// IntegrityCheck verifies the live database. Open already runs it once; doctor
// uses this method for an explicit readiness report.
func (s *Store) IntegrityCheck(ctx context.Context) error {
	var result string
	if err := s.db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("integrity_check: %s", result)
	}
	return nil
}

// ensurePdfGrabActiveSourceIndex creates the at-most-one-active-capture-per-paper
// index when the data allows it, and leaves it absent when it does not.
//
// The index is unusual in that it entered the schema through an in-place edit of
// an already-applied migration (0025) rather than a new one, so whether a
// database has it does not follow from its schema version. Databases predating
// that edit also predate the existence check in Allocate, so they can hold
// several active captures for one paper — and a plain CREATE UNIQUE INDEX over
// those rows fails, which inside migration 0038's transaction would mean
// Store.Open refusing to open the database and papio not starting at all.
//
// Deciding the collision here is not an option: a duplicate may be
// 'quarantined', holding the only copy of a paper's bytes, and guessing which of
// two captures is real is exactly what this project must never do. So a
// collision leaves the index absent, which is the state that database was
// already in, and papio doctor reports it with the remedy. Every other database
// — every fresh install, and every legacy one without duplicates — gets the
// constraint.
func ensurePdfGrabActiveSourceIndex(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		CREATE UNIQUE INDEX IF NOT EXISTS pdf_grabs_active_source
		  ON pdf_grabs(url_host, title)
		  WHERE state IN ('awaiting_file','quarantined','identified','parked_no_identifier')`)
	if err == nil {
		return nil
	}
	// Only the duplicate collision is tolerated. Anything else — a missing
	// table, a corrupt file — is a real failure to open.
	if strings.Contains(err.Error(), "UNIQUE constraint failed") ||
		strings.Contains(err.Error(), "constraint failed") {
		return nil
	}
	return fmt.Errorf("creating pdf_grabs_active_source: %w", err)
}

// migrate applies numbered migrations above the current user_version, each in
// its own transaction, then bumps user_version inside that transaction.
//
// Two processes can open an old database together: `papio mcp` and
// `papio init` open the store without the daemon's instance lock. Each
// migration therefore takes SQLite's writer lock first and re-reads
// user_version under it, and skips itself when another opener already applied
// it. Replaying a migration that happens to be repeatable would set
// user_version back, and the next one that is not repeatable would then fail
// on every later open.
func (s *Store) migrate(ctx context.Context, migrationCeiling int) error {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return fmt.Errorf("reading embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return fmt.Errorf("no embedded migrations")
	}
	latestName := names[len(names)-1]
	latest, err := strconv.Atoi(strings.SplitN(latestName, "_", 2)[0])
	if err != nil {
		return fmt.Errorf("migration %s: expected NNNN_name.sql", latestName)
	}
	if migrationCeiling > 0 && migrationCeiling < latest {
		latest = migrationCeiling
	}

	var current int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("reading user_version: %w", err)
	}
	if current > latest {
		return newerSchemaError(current, latest)
	}
	if current == latest {
		return nil
	}
	if trace := openTraceFrom(ctx); trace != nil && trace.Migrating != nil {
		trace.Migrating(current, latest)
	}
	// Only migrations begin with the writer lock; the store's own handle keeps
	// SQLite's deferred transactions.
	db, err := sql.Open("sqlite", FileDSN(s.path, connectionPragmas+"&_txlock=immediate"))
	if err != nil {
		return fmt.Errorf("opening %s for migration: %w", s.path, err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	for _, name := range names {
		num, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: expected NNNN_name.sql", name)
		}
		if num > latest {
			continue
		}
		if num <= current {
			continue
		}
		body, err := fs.ReadFile(migrations, "migrations/"+name)
		if err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("applying %s: %w", name, err)
		}
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
			return abortMigration(tx, "reading user_version for "+name, err)
		}
		if current > latest {
			_ = tx.Rollback()
			return newerSchemaError(current, latest)
		}
		if num <= current {
			_ = tx.Rollback()
			continue
		}
		if num != current+1 {
			_ = tx.Rollback()
			return fmt.Errorf("migration gap: at version %d, next file is %s", current, name)
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			return abortMigration(tx, "applying "+name, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", num)); err != nil {
			return abortMigration(tx, "bumping user_version for "+name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing %s: %w", name, err)
		}
		current = num
	}
	return nil
}

func newerSchemaError(current, latest int) error {
	return fmt.Errorf(
		"database schema version %d is newer than this binary supports (%d); refusing to open",
		current,
		latest,
	)
}

// abortMigration rolls back a migration's transaction after step failed with
// err, and says what became of the migration.
//
// database/sql rolls a transaction back by itself as soon as its context
// ends, so after a cancelled startup the explicit Rollback finds the
// transaction done and returns sql.ErrTxDone. SQLite can also end the
// transaction on interrupt before database/sql marks it done, in which case
// Rollback reports SQLITE_ERROR with "no transaction is active". Both mean
// rollback already happened after an interrupted startup. Any other rollback
// error leaves the schema state ambiguous and must remain visible.
func abortMigration(tx *sql.Tx, step string, err error) error {
	interrupted := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		var sqliteErr *sqlite.Error
		alreadyRolledBack := interrupted && errors.As(rbErr, &sqliteErr) &&
			sqliteErr.Code() == sqlite3.SQLITE_ERROR &&
			strings.Contains(sqliteErr.Error(), "cannot rollback - no transaction is active")
		if !alreadyRolledBack {
			return fmt.Errorf("%s: %w (rollback also failed: %w)", step, err, rbErr)
		}
	}
	if interrupted {
		return fmt.Errorf("%s: interrupted and rolled back; the next start applies it again: %w", step, err)
	}
	return fmt.Errorf("%s: %w", step, err)
}

// UserVersion returns the applied schema version.
func (s *Store) UserVersion(ctx context.Context) (int, error) {
	var v int
	err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}

// TimeLayout is the one text form of every timestamp the store writes: UTC
// RFC 3339 with exactly nine fractional digits, so every value is 30 bytes
// wide. SQLite compares TEXT byte by byte, and only a fixed-width form makes
// that order the time order. time.RFC3339Nano trims trailing fraction zeros,
// and trimmed values misorder within a second: "…:05Z" sorts after
// "…:05.1Z" because 'Z' > '.', and "…:05.59561Z" sorts after the later
// "…:05.595612Z". Migration 0056 rewrote the rows written before this form.
// Parse stored values with time.RFC3339Nano, which accepts every width.
const TimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

// FormatTime renders t in TimeLayout. Every Go value that is written to a
// timestamp column, or bound against one in a comparison, goes through it.
func FormatTime(t time.Time) string { return t.UTC().Format(TimeLayout) }

// Now formats the current instant in TimeLayout.
func Now() string { return FormatTime(time.Now()) }

// AppendEvent writes one append-only event. Detail must already be redacted;
// this is enforced by convention at call sites plus the redact package, since
// the store cannot distinguish a secret from a string.
func (s *Store) AppendEvent(ctx context.Context, jobID, kind string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	data, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("encoding event detail: %w", err)
	}
	var job any
	if jobID != "" {
		job = jobID
	}
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO events (job_id, at, kind, detail_json) VALUES (?, ?, ?, ?)",
		job, Now(), kind, string(data))
	return err
}
