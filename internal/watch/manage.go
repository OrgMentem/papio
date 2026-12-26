// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// ErrWatchBusy reports a removal that would have to wait for a run that is
// submitting papers right now.
var ErrWatchBusy = errors.New("a watch run is submitting papers; try again in a moment")

// TryRemoveIfNoPendingDigest is RemoveIfNoPendingDigest for a caller that must
// not block. A backfill run holds the submission fence for its whole queue
// call, and the browser bridge handles every session under one lock, so
// waiting there would stall the browser. It returns ErrWatchBusy instead.
func (s *Store) TryRemoveIfNoPendingDigest(ctx context.Context, id int64, revision string) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if id <= 0 {
		return errors.New("watch id must be positive")
	}
	if !s.submissionMu.TryLock() {
		return ErrWatchBusy
	}
	defer s.submissionMu.Unlock()
	return s.removeIfNoPendingDigestLocked(ctx, id, false, revision)
}

// PendingDigest identifies the exact set shown in the removal prompt.
type PendingDigest struct {
	Count    int64
	Revision string
}

// Stable row IDs survive a title-to-DOI upgrade. A count or high-water
// mark alone misses replacements while the prompt is open.
const pendingDigestSQL = "SELECT watch_id, COUNT(*), group_concat(id ORDER BY id) FROM watch_digest_entries WHERE consumed = 0"

func digestRevision(ids string) string {
	sum := sha256.Sum256([]byte(ids))
	return hex.EncodeToString(sum[:16])
}

// PendingDigests takes counts and revisions from the same read snapshot.
func (s *Store) PendingDigests(ctx context.Context) (map[int64]PendingDigest, error) {
	rows, err := s.S.DB().QueryContext(ctx, pendingDigestSQL+" GROUP BY watch_id")
	if err != nil {
		return nil, fmt.Errorf("reading pending watch digests: %w", err)
	}
	defer rows.Close()
	pending := map[int64]PendingDigest{}
	for rows.Next() {
		var id, count int64
		var ids string
		if err := rows.Scan(&id, &count, &ids); err != nil {
			return nil, err
		}
		pending[id] = PendingDigest{Count: count, Revision: digestRevision(ids)}
	}
	return pending, rows.Err()
}

// NextRun reports when the scheduler next selects this watch, by the same
// rules as Store.Due. A watch that is due already reports now. ok is false
// when the scheduler never selects it: it is disabled, or its last run time
// cannot be read.
func (w Watch) NextRun(now time.Time) (next time.Time, ok bool) {
	if !w.Enabled {
		return time.Time{}, false
	}
	if w.LastRunAt == "" {
		return now, true
	}
	last, err := time.Parse(time.RFC3339Nano, w.LastRunAt)
	if err != nil {
		return time.Time{}, false
	}
	next = last.Add(time.Duration(w.CadenceHours) * time.Hour)
	if last.After(now) || !next.After(now) {
		return now, true
	}
	return next, true
}

// Recovered reports a disabled watch that Resume would accept: a forced run
// has succeeded since repeated failures disabled it.
func (w Watch) Recovered() bool {
	return !w.Enabled && w.ConsecutiveFailures == 0
}
