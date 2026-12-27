// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package campaign

import (
	"context"
	"encoding/json"

	"papio/internal/store"
)

func (p Progress) acquisition(submitted bool) Acquisition {
	return Acquisition{
		Jobs: p.Jobs, Active: p.Active, Waiting: p.Waiting,
		Finished: p.Jobs - p.Active - p.Waiting,
		Complete: submitted && p.Active == 0 && p.Waiting == 0,
	}
}

// recordProgress reconciles the manifest, not the result of this pass. A
// manual submission, a crash after replacing the manifest, or an activity
// write failure can all leave several receipts ahead of the log. Both the
// submitter and this loop advance in order, so the log holds a prefix.
func (s *Service) recordProgress(ctx context.Context, m *Manifest) error {
	if s.Store == nil || len(m.Chunks) == 0 || m.Chunks[0].State != ChunkAcknowledged {
		return nil
	}
	var recorded int
	var completed bool
	err := s.Store.DB().QueryRowContext(ctx, `
		SELECT count(*), coalesce(max(kind = 'campaign.completed'), 0)
		FROM events WHERE kind IN ('campaign.chunk_submitted', 'campaign.completed')
		AND json_extract(detail_json, '$.campaign_id') = ?`, m.ID).Scan(&recorded, &completed)
	if err != nil || completed {
		return err
	}
	for i := recorded; i < len(m.Chunks); i++ {
		chunk := m.Chunks[i]
		if chunk.State != ChunkAcknowledged {
			return nil
		}
		detail := map[string]any{
			"campaign_id": m.ID, "batch_id": chunk.BatchID, "chunk": i + 1, "chunks": len(m.Chunks),
			"chunk_works": chunk.End - chunk.Start, "works": len(m.Works), "submission_complete": i+1 == len(m.Chunks),
		}
		if chunk.SubmittedBy != "" { // Older receipts did not record the submitter.
			detail["submitted_by"] = chunk.SubmittedBy
		}
		if err := s.milestone(ctx, "campaign.chunk_submitted", detail); err != nil {
			return err
		}
	}
	// Keep observing submitted campaigns, including paused and stopped ones.
	// Waiting jobs release capacity but still prevent acquisition completion.
	progress, err := CountJobs(ctx, s.Caller, s.Config.DataDir, m)
	if err != nil || !progress.acquisition(true).Complete {
		return err
	}
	return s.milestone(ctx, "campaign.completed", map[string]any{
		"campaign_id": m.ID, "chunks": len(m.Chunks), "works": len(m.Works), "jobs": progress.Jobs,
		"submission_complete": true, "acquisition_complete": true,
	})
}

// The unique event identity also fences two observers that read the same
// prefix. Campaign milestones belong to the campaign, never to one job.
func (s *Service) milestone(ctx context.Context, kind string, detail map[string]any) error {
	data, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = s.Store.DB().ExecContext(ctx, `INSERT INTO events (at, kind, detail_json)
		VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, store.FormatTime(s.now()), kind, string(data))
	return err
}
