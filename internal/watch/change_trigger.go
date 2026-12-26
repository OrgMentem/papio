// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"papio/internal/notify"
	"papio/internal/store"
	"papio/internal/zotio"
)

// What started the latest run of an on-change watch.
const (
	TriggerChange  = "change"
	TriggerCadence = "cadence"
	TriggerManual  = "manual"
)

// ChangeTrigger is the library-change state of one on-change backfill watch.
// It travels in its own IPC method, because an older CLI refuses a Watch that
// has a field it does not know.
type ChangeTrigger struct {
	WatchID int64 `json:"watch_id"`
	// LastTrigger is empty until the first run, then change, cadence or manual.
	LastTrigger     string `json:"last_trigger,omitempty"`
	LastChangeRunAt string `json:"last_change_run_at,omitempty"`
	LastChangeError string `json:"last_change_error,omitempty"`
}

func enableChangeTriggerTx(ctx context.Context, tx *sql.Tx, watchID int64, seenThrough string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO watch_change_triggers (watch_id, seen_through) VALUES (?, ?)
		ON CONFLICT(watch_id) DO NOTHING`, watchID, seenThrough); err != nil {
		return fmt.Errorf("enabling watch change trigger: %w", err)
	}
	return nil
}

func editChangeTriggerTx(ctx context.Context, tx *sql.Tx, watched Watch, enabled bool) error {
	if !enabled {
		if _, err := tx.ExecContext(ctx, `DELETE FROM watch_change_triggers WHERE watch_id = ?`, watched.ID); err != nil {
			return fmt.Errorf("disabling watch change trigger: %w", err)
		}
		return nil
	}
	var generic bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watch_backfill_sources WHERE watch_id = ?)`, watched.ID).Scan(&generic); err != nil {
		return fmt.Errorf("reading watch backfill source: %w", err)
	}
	if watched.Kind != KindBackfill || generic {
		return invalidInput("--on-change requires a Zotero backfill watch")
	}
	return enableChangeTriggerTx(ctx, tx, watched.ID, store.Now())
}

// ChangeTriggers lists the on-change watches in watch order.
func (s *Store) ChangeTriggers(ctx context.Context) ([]ChangeTrigger, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	rows, err := s.S.DB().QueryContext(ctx, `
		SELECT watch_id, last_trigger, COALESCE(last_change_run_at, ''), last_change_error
		FROM watch_change_triggers ORDER BY watch_id`)
	if err != nil {
		return nil, fmt.Errorf("listing watch change triggers: %w", err)
	}
	defer rows.Close()
	triggers := make([]ChangeTrigger, 0)
	for rows.Next() {
		var trigger ChangeTrigger
		if err := rows.Scan(&trigger.WatchID, &trigger.LastTrigger, &trigger.LastChangeRunAt, &trigger.LastChangeError); err != nil {
			return nil, err
		}
		triggers = append(triggers, trigger)
	}
	return triggers, rows.Err()
}

// zoteroBackfillWatches selects the enabled backfill watches that read Zotero.
const zoteroBackfillWatches = `
	FROM watches w
	LEFT JOIN watch_backfill_sources g ON g.watch_id = w.id
	LEFT JOIN watch_change_triggers t ON t.watch_id = w.id
	WHERE w.kind = 'backfill' AND w.enabled = 1 AND g.watch_id IS NULL`

// ZoteroChangeTriggerState reports whether any enabled Zotero backfill watch
// exists, and whether any of them runs on library changes.
func (s *Store) ZoteroChangeTriggerState(ctx context.Context) (available, enabled bool, err error) {
	var total, onChange int
	err = s.S.DB().QueryRowContext(ctx, `SELECT COUNT(*), COUNT(t.watch_id)`+zoteroBackfillWatches).Scan(&total, &onChange)
	if err != nil {
		return false, false, fmt.Errorf("reading Zotero change triggers: %w", err)
	}
	return total > 0, onChange > 0, nil
}

// SetZoteroChangeTriggers turns the change trigger of every enabled Zotero
// backfill watch on or off.
func (s *Store) SetZoteroChangeTriggers(ctx context.Context, enabled bool) error {
	query, args := `DELETE FROM watch_change_triggers WHERE watch_id IN (SELECT w.id`+zoteroBackfillWatches+`)`, []any(nil)
	if enabled {
		query, args = `INSERT INTO watch_change_triggers (watch_id, seen_through)
			SELECT w.id, ?`+zoteroBackfillWatches+` AND t.watch_id IS NULL`, []any{store.Now()}
	}
	s.triggerMu.Lock()
	defer s.triggerMu.Unlock()
	if _, err := s.S.DB().ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("changing Zotero change triggers: %w", err)
	}
	return nil
}

// changeWatch is an enabled on-change watch with the start of its next window.
type changeWatch struct {
	Watch
	seenThrough time.Time
	// position is the stored seen_through. A run writes and submits only while
	// the trigger still holds it, so a run that outlives the switch does
	// neither.
	position string
}

var errTriggerChanged = errors.New("the change trigger is off or was turned on again")

// triggerPosition returns the stored seen_through of an enabled on-change
// watch, or "" without one.
func (s *Store) triggerPosition(ctx context.Context, watchID int64) (string, error) {
	var position string
	err := s.S.DB().QueryRowContext(ctx, `
		SELECT t.seen_through FROM watch_change_triggers t
		JOIN watches w ON w.id = t.watch_id
		WHERE t.watch_id = ? AND w.enabled = 1`, watchID).Scan(&position)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading watch change trigger: %w", err)
	}
	return position, nil
}

func (s *Store) changeWatches(ctx context.Context) ([]changeWatch, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	rows, err := s.S.DB().QueryContext(ctx, `
		SELECT t.watch_id, t.seen_through FROM watch_change_triggers t
		JOIN watches w ON w.id = t.watch_id
		WHERE w.enabled = 1 ORDER BY t.watch_id`)
	if err != nil {
		return nil, fmt.Errorf("listing on-change watches: %w", err)
	}
	defer rows.Close()
	seen := make(map[int64]changeWatch)
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return nil, err
		}
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return nil, fmt.Errorf("watch %d has an unreadable change position: %w", id, err)
		}
		seen[id] = changeWatch{seenThrough: at, position: text}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return nil, nil
	}
	watches, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	selected := make([]changeWatch, 0, len(seen))
	for _, watched := range watches {
		if change, ok := seen[watched.ID]; ok {
			change.Watch = watched
			selected = append(selected, change)
		}
	}
	return selected, nil
}

// recordTrigger notes what started a run. It changes nothing for a watch
// without a change trigger, and reports whether the watch has one.
func (s *Store) recordTrigger(ctx context.Context, watchID int64, trigger string) (bool, error) {
	result, err := s.S.DB().ExecContext(ctx, `UPDATE watch_change_triggers SET last_trigger = ? WHERE watch_id = ?`, trigger, watchID)
	if err != nil {
		return false, fmt.Errorf("recording watch trigger: %w", err)
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

func (s *Store) markChangeRun(ctx context.Context, watchID int64, at time.Time, position string, seenThrough time.Time) error {
	if _, err := s.S.DB().ExecContext(ctx, `
		UPDATE watch_change_triggers
		SET last_trigger = ?, last_change_run_at = ?, last_change_error = '', seen_through = ?
		WHERE watch_id = ? AND seen_through = ?`, TriggerChange, store.FormatTime(at), store.FormatTime(seenThrough), watchID, position); err != nil {
		return fmt.Errorf("recording watch change run: %w", err)
	}
	return nil
}

// markChangeFailure keeps seen_through, so the next change run looks at the
// same items again.
func (s *Store) markChangeFailure(ctx context.Context, watchID int64, at time.Time, cause error) error {
	if _, err := s.S.DB().ExecContext(ctx, `
		UPDATE watch_change_triggers
		SET last_trigger = ?, last_change_run_at = ?, last_change_error = ?
		WHERE watch_id = ?`, TriggerChange, store.FormatTime(at), storedError(cause), watchID); err != nil {
		return fmt.Errorf("recording watch change failure: %w", err)
	}
	return nil
}

// startTriggeredRun records what started a timed or forced run and, for an
// on-change watch, refreshes zotio's mirror first: the timed run is the floor
// that catches a missed change, and a stale mirror would miss it again. With
// Zotero closed the refresh fails and the run reads the mirror as it is.
func (r *Runner) startTriggeredRun(ctx context.Context, watched Watch, trigger string) {
	onChange, err := r.Store.recordTrigger(ctx, watched.ID, trigger)
	if err != nil {
		log.Printf("papio: watch %d: %v", watched.ID, err)
		return
	}
	if !onChange || r.Refresh == nil {
		return
	}
	if err := r.Refresh(ctx); err != nil {
		log.Printf("papio: watch %d reads the last zotio mirror: %v", watched.ID, err)
	}
}

// RunChanges runs every enabled on-change watch for items added to Zotero up
// to through. The cap and the ownership and cool-down rules are those of a
// timed run. Items beyond the cap stay in the window, oldest first, and more
// reports that another run must take them. Each job asks for automatic Zotero
// import; zotio.auto_import_paused still pauses it.
//
// It leaves last_run_at and the failure counter alone: frequent changes must
// not postpone the timed run, and a Zotero that closes at the wrong moment
// must not disable the watch.
func (r *Runner) RunChanges(ctx context.Context, through time.Time) (more bool, err error) {
	if r == nil || r.Store == nil || r.Backfill == nil {
		return false, errors.New("watch runner is not configured")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	watches, err := r.Store.changeWatches(ctx)
	if err != nil || len(watches) == 0 {
		return false, err
	}
	admitted := watches[:0]
	for _, watched := range watches {
		if !r.admit(watched.ID) {
			// The listener must retry the window the forced scan does not cover.
			more = true
			continue
		}
		admitted = append(admitted, watched)
	}
	watches = admitted
	if len(watches) == 0 {
		return more, nil
	}
	at := r.now().UTC()
	var refreshErr error
	if r.Refresh != nil {
		refreshErr = r.Refresh(ctx)
	}
	var failures []error
	for _, watched := range watches {
		runErr := refreshErr
		if runErr == nil {
			var left bool
			left, runErr = r.runChange(ctx, watched, at, through)
			more = more || left
		}
		r.releaseRun(watched.ID)
		if runErr == nil {
			continue
		}
		failures = append(failures, fmt.Errorf("watch %d: %w", watched.ID, runErr))
		recorded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		if err := r.Store.markChangeFailure(recorded, watched.ID, at, runErr); err != nil {
			failures = append(failures, err)
		}
		cancel()
	}
	return more, errors.Join(failures...)
}

func (r *Runner) runChange(ctx context.Context, watched changeWatch, at, through time.Time) (bool, error) {
	if through.Before(watched.seenThrough) {
		through = watched.seenThrough
	}
	autoImport := true
	queued, err := r.Backfill.QueueMissingPDF(ctx, zotio.QueueOptions{
		Collection: watched.Collection, Limit: watched.PerRunCap,
		Tags:       watched.Tags,
		New:        &zotio.NewItems{After: watched.seenThrough, Through: through},
		AutoImport: &autoImport,
		Fence: func(ctx context.Context) (func(), error) {
			return r.fenceChangeSubmit(ctx, watched)
		},
	})
	if errors.Is(err, errTriggerChanged) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("queueing new Zotero items: %w", err)
	}
	if queued == nil {
		return false, errors.New("queueing new Zotero items returned no result")
	}
	more := !queued.NextNew.IsZero()
	if more {
		through = queued.NextNew
	}
	if err := r.Store.markChangeRun(ctx, watched.ID, at, watched.position, through); err != nil {
		return false, err
	}
	r.notifyBackfill(ctx, watched.Watch, at, len(queued.Queued))
	return more, nil
}

// fenceChangeSubmit holds off removal and the switch while one job of a change
// run is submitted, and refuses once the watch or its trigger is gone.
func (r *Runner) fenceChangeSubmit(ctx context.Context, watched changeWatch) (func(), error) {
	r.Store.submissionMu.Lock()
	r.Store.triggerMu.Lock()
	release := func() {
		r.Store.triggerMu.Unlock()
		r.Store.submissionMu.Unlock()
	}
	position, err := r.Store.triggerPosition(ctx, watched.ID)
	if err == nil && position != watched.position {
		err = errTriggerChanged
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (r *Runner) notifyBackfill(ctx context.Context, watch Watch, runStart time.Time, queued int) {
	if queued == 0 {
		return
	}
	r.route(ctx, r.watchIntent(watch, runStart, notify.Event{
		Kind:    "watch.backfill",
		Message: fmt.Sprintf("watch %s: %s queued", watch.Label, countedNoun(queued, "missing PDF", "missing PDFs")),
		WatchID: watch.ID, WatchLabel: watch.Label, Count: queued,
	}, notify.CategoryDiscoveryNew))
}
