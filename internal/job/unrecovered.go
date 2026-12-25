// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import "context"

// ListUnrecovered returns up to limit unavailable jobs a person may still want
// to act on, newest first, and how many there are in all. A job another one
// has taken over is left out: its maintenance re-check submitted a
// replacement, or the same work is active, delivered, or more recently
// unavailable under a different job. A failed or cancelled job takes nothing
// over.
//
// The same-work comparison is one grouped pass rather than a probe per row:
// jobs has no index on work_request_id.
func (js *Store) ListUnrecovered(ctx context.Context, limit int) ([]Row, int, error) {
	rows, err := js.S.DB().QueryContext(ctx, `
		WITH same_work AS (
			SELECT i.kind, i.value,
			       MAX(j.state <> 'unavailable') AS taken,
			       MAX(CASE WHEN j.state = 'unavailable' THEN j.updated_at || ' ' || j.id END) AS newest
			FROM jobs j JOIN identifiers i ON i.work_request_id = j.work_request_id
			WHERE j.state NOT IN ('failed', 'cancelled')
			GROUP BY i.kind, i.value
		)
		SELECT j.id FROM jobs j
		WHERE j.state = 'unavailable'
		  AND NOT EXISTS (
			SELECT 1 FROM identifiers i
			JOIN same_work s ON s.kind = i.kind AND s.value = i.value
			WHERE i.work_request_id = j.work_request_id
			  AND (s.taken = 1 OR s.newest > j.updated_at || ' ' || j.id))
		  AND NOT EXISTS (
			SELECT 1 FROM events e
			JOIN jobs r ON r.id = json_extract(e.detail_json, '$.new_job_id')
			WHERE e.job_id = j.id AND e.kind = 'unavailable.recheck'
			  AND r.state NOT IN ('failed', 'cancelled'))
		ORDER BY j.updated_at DESC, j.id DESC`)
	if err != nil {
		return nil, 0, err
	}
	var ids []string
	total := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, 0, err
		}
		if total++; total <= limit {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, err
	}
	// The store has one connection: close the cursor before the next query.
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	jobs := make([]Row, 0, len(ids))
	for _, id := range ids {
		row, err := js.Get(ctx, id)
		if err != nil {
			return nil, 0, err
		}
		jobs = append(jobs, *row)
	}
	return jobs, total, nil
}
