// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"papio/internal/store"
	"papio/internal/work"
)

// RecordWorkRequestVenue keeps the most complete journal observation for one
// work request (work.Venue.Prefer). It is reporting data beside the request:
// Row.Work and the submitted identity never read it.
func (js *Store) RecordWorkRequestVenue(ctx context.Context, workRequestID, source string, venue work.Venue) error {
	if venue.IsZero() {
		return nil
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var held work.Venue
	err = tx.QueryRowContext(ctx, `SELECT container, issn FROM work_request_venues WHERE work_request_id = ?`,
		workRequestID).Scan(&held.Container, &held.ISSN)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading work request venue: %w", err)
	}
	if held.Prefer(venue) == held {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO work_request_venues(work_request_id, container, issn, source, observed_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(work_request_id) DO UPDATE SET
			container = excluded.container, issn = excluded.issn,
			source = excluded.source, observed_at = excluded.observed_at`,
		workRequestID, venue.Container, venue.ISSN, source, store.Now()); err != nil {
		return fmt.Errorf("recording work request venue: %w", err)
	}
	return tx.Commit()
}
