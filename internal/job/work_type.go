// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"papio/internal/store"
	"papio/internal/work"
)

// WorkTypeEventKind records a stored Crossref work type on the job.
const WorkTypeEventKind = "job.work_type"

// PendingWorkTypeDOI returns the job's durable DOI when its work type has not
// been looked up yet, and "" otherwise. It reads the store rather than a
// caller's row, whose DOI may be an unverified search result held in memory
// for one pass only (ADR-0025).
func (js *Store) PendingWorkTypeDOI(ctx context.Context, jobID string) (string, error) {
	var doi string
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT i.value FROM jobs j
		JOIN work_requests w ON w.id = j.work_request_id
		JOIN identifiers i ON i.work_request_id = w.id AND i.kind = 'doi'
		WHERE j.id = ? AND w.work_type IS NULL`, jobID).Scan(&doi)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return doi, err
}

// RecordWorkType stores the record type of doi, once, while doi is still the
// work's identifier.
func (js *Store) RecordWorkType(ctx context.Context, jobID, doi, title string, book work.BookContext) error {
	if book.Type == "" {
		return errors.New("recording work type: empty type")
	}
	fields := map[string]any{"work_type": book.Type, "source": "crossref"}
	if book.Title != "" {
		fields["book_title"] = book.Title
	}
	if book.ISBN != "" {
		fields["book_isbn"] = book.ISBN
	}
	if book.DOI != "" {
		fields["book_doi"] = book.DOI
	}
	detail, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `
		UPDATE work_requests SET work_type = ?, book_title = ?, book_isbn = ?, book_doi = ?,
		       title = CASE WHEN COALESCE(title, '') = '' THEN ? ELSE title END
		WHERE id = (SELECT work_request_id FROM jobs WHERE id = ?) AND work_type IS NULL
		  AND EXISTS (SELECT 1 FROM identifiers i
		              WHERE i.work_request_id = work_requests.id AND i.kind = 'doi' AND i.value = ?)`,
		book.Type, nullable(book.Title), nullable(book.ISBN), nullable(book.DOI), nullable(title), jobID, doi)
	if err != nil {
		return fmt.Errorf("recording work type: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, ?, ?)`,
		jobID, store.Now(), WorkTypeEventKind, string(detail)); err != nil {
		return err
	}
	return tx.Commit()
}
