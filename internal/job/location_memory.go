// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"time"

	"papio/internal/store"
)

// Location memory bounds: the jobs of one work whose history is read, and the
// locations returned from them.
const (
	locationMemoryJobs  = 32
	locationMemoryLimit = 16
)

// VerifiedLocations returns the url_keys of direct locations that delivered a
// PDF of this job's work to another job at or after since, most recently
// verified first. It is derived from the job, artifact and candidate rows, so
// forgetting the teaching job removes its memory.
//
// A url_key is a one-way digest of source and URL. A caller can only recognize
// a location that a resolver supplied again in this pass; it can never rebuild
// an address, and a link that is signed anew on each lookup never matches.
//
//   - Same work: the jobs share an attested article identifier and disagree on
//     none. An ISBN does not count: chapters share one. A PMCID that nobody
//     confirmed beside another submitted identifier names neither job's work
//     (IdentifierNamesWork).
//   - Verified: the automatic identity check passed the job's current main
//     file, and the job fetched that file itself. A file that a person accepted
//     would reopen a review here, and a cache hit proves nothing about the
//     location.
//   - Negative evidence: a later failed fetch or validation of the location, in
//     any job for the work, cancels the verification until a newer one.
func (js *Store) VerifiedLocations(ctx context.Context, jobID string, since time.Time) ([]string, error) {
	return queryStrings(ctx, js.S.DB(), `
		WITH same_work AS MATERIALIZED (
			SELECT DISTINCT j.id, j.updated_at
			  FROM identifiers mine
			 CROSS JOIN identifiers i ON i.kind = mine.kind AND i.value = mine.value
			 CROSS JOIN jobs j ON j.work_request_id = i.work_request_id
			 WHERE mine.work_request_id = (SELECT work_request_id FROM jobs WHERE id = ?1)
			   AND mine.kind IN ('doi','pmid','pmcid','arxiv','openalex')
			   AND mine.provenance IN ('submitted','verified')
			   AND i.provenance IN ('submitted','verified')
			   AND `+IdentifierNamesWork+`
			   AND mine.kind IN (
				SELECT i.kind FROM identifiers i
				 WHERE i.work_request_id = mine.work_request_id AND `+IdentifierNamesWork+`)
			   AND NOT EXISTS (
				SELECT 1 FROM identifiers a
				  JOIN identifiers b ON b.work_request_id = i.work_request_id AND b.kind = a.kind
				 WHERE a.work_request_id = mine.work_request_id AND a.value <> b.value
				   AND a.kind IN ('doi','pmid','pmcid','arxiv','openalex'))
			 ORDER BY j.updated_at DESC, j.id LIMIT ?3)
		SELECT c.url_key
		  FROM same_work w
		 CROSS JOIN jobs j ON j.id = w.id
		 CROSS JOIN job_artifacts a ON a.job_id = j.id AND a.role = 'main' AND a.artifact_sha256 = j.artifact_sha256
		 CROSS JOIN candidates c ON c.id = a.candidate_id AND c.job_id = j.id
		 WHERE j.id <> ?1 AND j.state IN ('ready','imported') AND j.acquisition_disposition = 'active'
		   AND a.identity_result = 'pass' AND a.created_at >= ?2 AND c.direct = 1
		   AND NOT EXISTS (
			SELECT 1 FROM same_work f
			 CROSS JOIN candidates x ON x.job_id = f.id AND x.url_key = c.url_key
			 CROSS JOIN attempts t ON t.job_id = f.id AND t.candidate_id = x.id
			 WHERE t.stage IN ('fetch','validate') AND t.ended_at > a.created_at
			   AND t.outcome IN ('invalid','blocked','retryable','needs_review'))
		 GROUP BY c.url_key
		 ORDER BY MAX(a.created_at) DESC, c.url_key LIMIT ?4`,
		jobID, store.FormatTime(since), locationMemoryJobs, locationMemoryLimit)
}
