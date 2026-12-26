// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"

	"papio/internal/work"
)

// ListUnrecovered returns up to limit unavailable jobs a person may still want
// to act on, newest first and after the first offset of them, and how many
// there are in all. A job another one has taken over is left out: the same
// paper (see workClaims) is active, delivered, or more recently unavailable
// under a different job. A failed or cancelled job takes nothing over.
//
// One pass over the jobs rather than a probe per row: jobs has no index on
// work_request_id.
func (js *Store) ListUnrecovered(ctx context.Context, offset, limit int) ([]Row, int, error) {
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT j.id, j.state, j.work_request_id, COALESCE(i.kind, ''), COALESCE(i.value, '')
		FROM jobs j LEFT JOIN identifiers i ON i.work_request_id = j.work_request_id
		WHERE j.state NOT IN (?, ?)
		ORDER BY j.updated_at DESC, j.id DESC`, StateFailed, StateCancelled)
	if err != nil {
		return nil, 0, err
	}
	var all []Row
	for rows.Next() {
		var row Row
		var kind, value string
		if err := rows.Scan(&row.ID, &row.State, &row.WorkRequestID, &kind, &value); err != nil {
			_ = rows.Close()
			return nil, 0, err
		}
		if len(all) == 0 || all[len(all)-1].ID != row.ID {
			all = append(all, row)
		}
		setIdentifier(&all[len(all)-1].Work, kind, value)
	}
	// The store has one connection: close the cursor before the next query.
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, 0, err
	}
	// Every job that is not unavailable takes its paper first; then the
	// unavailable jobs, newest first, take what is left.
	taken := PaperClaims{}
	for i := range all {
		if all[i].State != StateUnavailable {
			_, held := workClaims(all[i].WorkRequestID, all[i].Work)
			for _, key := range held {
				taken[key] = all[i].ID
			}
		}
	}
	var ids []string
	total := 0
	for i := range all {
		if all[i].State != StateUnavailable || taken.Claim(&all[i]) != "" {
			continue
		}
		if total >= offset && len(ids) < limit {
			ids = append(ids, all[i].ID)
		}
		total++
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

func setIdentifier(w *work.Work, kind, value string) {
	switch kind {
	case "doi":
		w.DOI = value
	case "arxiv":
		w.ArXiv = value
	case "pmid":
		w.PMID = value
	case "pmcid":
		w.PMCID = value
	case "openalex":
		w.OpenAlex = value
	case "isbn":
		w.ISBN = value
	}
}
