// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"testing"
	"testing/fstest"
)

// TestConcurrentOpenDoesNotReapplyMigrations covers two processes that open an
// old database together: an upgraded daemon, and a command such as `papio mcp`
// that opens the store without the daemon's instance lock. The second opener
// reads the schema version, then the first applies every migration. The second
// must not replay a migration that is already in the schema: replaying one
// that happens to succeed set user_version back, and the next migration that
// cannot repeat then failed on every later open.
func TestConcurrentOpenDoesNotReapplyMigrations(t *testing.T) {
	useMigrations(t, fstest.MapFS{
		"migrations/0001_base.sql": {Data: []byte(`
			CREATE TABLE pdf_grabs (url_host TEXT, title TEXT, state TEXT);
			CREATE TABLE applied (version INTEGER);`)},
		// Repeatable, so a replay commits.
		"migrations/0002_repeatable.sql": {Data: []byte("INSERT INTO applied VALUES (2);")},
		// Not repeatable, so a replay fails.
		"migrations/0003_create.sql": {Data: []byte("CREATE TABLE next_step (x);")},
	})
	ctx := context.Background()
	dataDir := t.TempDir()
	older, err := open(ctx, dataDir, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := older.Close(); err != nil {
		t.Fatal(err)
	}

	// The hook runs after the second opener has read the version and before it
	// applies anything.
	traced := WithOpenTrace(ctx, &OpenTrace{Migrating: func(int, int) {
		first, err := Open(ctx, dataDir)
		if err != nil {
			t.Errorf("first opener: %v", err)
			return
		}
		if err := first.Close(); err != nil {
			t.Error(err)
		}
	}})
	second, err := Open(traced, dataDir)
	if err != nil {
		t.Errorf("second opener: %v", err)
	} else if err := second.Close(); err != nil {
		t.Error(err)
	}

	later, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("a later open fails: %v", err)
	}
	defer func() { _ = later.Close() }()
	var version, applied int
	if err := later.DB().QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := later.DB().QueryRowContext(ctx, "SELECT count(*) FROM applied").Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if version != 3 || applied != 1 {
		t.Fatalf("user_version = %d and migration 0002 ran %d times, want version 3 and one run", version, applied)
	}
}
