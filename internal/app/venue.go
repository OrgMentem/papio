// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"log"

	"papio/internal/job"
	"papio/internal/work"
)

// recordVenue stores the journal a source reported while resolving this job.
// It feeds the access-gap report only, so a failed write is logged and never
// costs the paper.
func (s *Service) recordVenue(ctx context.Context, row *job.Row, source string, venue work.Venue) {
	if venue.IsZero() {
		return
	}
	if err := s.Jobs.RecordWorkRequestVenue(ctx, row.WorkRequestID, source, venue); err != nil {
		log.Printf("papio: recording the journal of job %s: %v", row.ID, err)
	}
}
