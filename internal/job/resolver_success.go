// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"strings"
	"time"

	"papio/internal/store"
	"papio/internal/work"
)

// routeProofLifetime is how long a validated delivery counts as evidence for
// the route or institution that produced it.
const routeProofLifetime = 30 * 24 * time.Hour

// ResolverSuccesses ranks recent institutional downloads by profile. One
// exact match beats any number of successes for the DOI registrant. Break
// ties by distinct works delivered, not repeated downloads of the same work.
// Route memory alone cannot establish this: it records offers, and a later
// open-access acquisition can finish the same job.
func (js *Store) ResolverSuccesses(ctx context.Context, w work.Work) (map[string]int, error) {
	kind, value, ok := strings.Cut(w.Describe(), ":")
	if !ok || !w.HasFetchableIdentifier() {
		return nil, nil
	}
	match, pattern := "i.value = ?", value
	if kind == "doi" {
		canonical, err := work.NormalizeDOI(value)
		if err != nil {
			return nil, nil
		}
		value = canonical
		prefix, _, _ := strings.Cut(value, "/")
		// The validated numeric prefix contains no glob metacharacters.
		match, pattern = "i.value GLOB ?", prefix+"/*"
	}

	// Bind the winning candidate to this job and these bytes. Where the
	// browser recorded a winner, its profile takes precedence over the
	// requested resolver. A retired profile revision cannot teach its successor;
	// without a winner, the delivery must not precede the current revision.
	now := time.Now()
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT COALESCE(p.configured_name, NULLIF(trim(json_extract(j.policy_json,'$.resolver')), ''), 'default') AS profile,
		       DENSE_RANK() OVER (ORDER BY MAX(i.value = ?), COUNT(DISTINCT i.value))
		FROM identifiers i
		JOIN jobs j ON j.work_request_id = i.work_request_id
		JOIN job_artifacts a ON a.job_id = j.id AND a.role = 'main' AND a.artifact_sha256 = j.artifact_sha256
		JOIN candidates c ON c.id = a.candidate_id AND c.job_id = j.id
		LEFT JOIN artifact_winners aw ON aw.job_id = j.id AND aw.sha256 = a.artifact_sha256
		  AND aw.job_attempt_revision = (SELECT COUNT(*) + 1 FROM events e
		    WHERE e.job_id = j.id AND e.kind = 'job.retry_requested' AND e.at <= a.created_at)
		LEFT JOIN browser_candidates bc ON bc.id = aw.candidate_id AND bc.job_id = j.id
		LEFT JOIN institution_profiles p ON p.id = bc.institution_profile_id
		WHERE i.kind = ? AND `+match+` AND `+IdentifierNamesWork+`
		  AND a.created_at BETWEEN ? AND ? AND a.identity_result IN ('pass','user_confirmed')
		  AND c.source = 'browser' AND c.browser_route IN ('resolver','direct') AND c.access_basis = 'institutional'
		  AND ((aw.job_id IS NOT NULL AND p.tombstoned_at IS NULL AND p.revision = bc.institution_profile_revision)
		    OR (aw.job_id IS NULL AND NOT EXISTS (SELECT 1 FROM institution_profiles r
		      WHERE r.configured_name = COALESCE(NULLIF(trim(json_extract(j.policy_json,'$.resolver')), ''), 'default')
		        AND r.tombstoned_at IS NULL AND r.updated_at > a.created_at)))
		GROUP BY profile`, value, kind, pattern, store.FormatTime(now.Add(-routeProofLifetime)), store.FormatTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	scores := make(map[string]int)
	for rows.Next() {
		var profile string
		var score int
		if err := rows.Scan(&profile, &score); err != nil {
			return nil, err
		}
		scores[profile] = score
	}
	return scores, rows.Err()
}
