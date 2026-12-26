// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// IsConflict reports whether err is a state conflict.
func IsConflict(err error) bool { return errors.Is(err, ErrConflict) }

// ConflictDetail is a conflict's explanation without the sentinel's own text.
func ConflictDetail(err error) string {
	return strings.TrimPrefix(err.Error(), ErrConflict.Error()+": ")
}

// RecoveryFilter selects a failure group. Empty fields do not filter.
type RecoveryFilter struct {
	States []string
	// Reason is the reason column of a `papio jobs failures` group: the last
	// transition's reason, else the terminal reason, else "-".
	Reason         string
	TerminalReason string
	// Provider is a provider host, or a source name for a job with no host.
	// "*.example.com" also takes the subdomains. ParseProviderFilter builds it.
	Provider string
	// Since keeps jobs last updated at or after this time.
	Since    time.Time
	Consumer string
}

// ParseProviderFilter normalizes a provider filter. A value that names no host
// is an error: ignored, it would widen the selection to every provider.
func ParseProviderFilter(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	value = strings.TrimSuffix(strings.ToLower(value), ".")
	host := strings.TrimPrefix(value, "*.")
	if value != "-" && (strings.Trim(host, ".*") == "" || strings.Contains(host, "*")) {
		return "", fmt.Errorf("provider %q names no host", raw)
	}
	return value, nil
}

// RecoveryCandidate is one job a filter selected.
type RecoveryCandidate struct {
	JobID string
	State string
	// UpdatedAt is the job's revision when it was selected.
	UpdatedAt      string
	TerminalReason string
	// Provider and Reason are the columns `papio jobs failures` prints.
	Provider string
	Reason   string
}

// RecoveryCandidates lists the matching jobs, least recently updated first. A
// group `papio jobs failures` prints is selected exactly by its state, provider
// and reason.
func (js *Store) RecoveryCandidates(ctx context.Context, filter RecoveryFilter) ([]RecoveryCandidate, error) {
	if len(filter.States) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(filter.States)+4)
	for _, state := range filter.States {
		args = append(args, state)
	}
	args = append(args, filter.Consumer, filter.Consumer, filter.TerminalReason, filter.TerminalReason)
	//nolint:gosec // only generated "?" placeholders enter the query text.
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT j.id, j.state, j.updated_at, COALESCE(j.terminal_reason, ''),
		       COALESCE(c.source, ''), COALESCE(c.url_redacted, ''),
		       COALESCE((SELECT t.detail_json FROM events t
		                 WHERE t.job_id = j.id AND t.kind = 'job.transition'
		                 ORDER BY t.seq DESC LIMIT 1), '{}')
		FROM jobs j
		LEFT JOIN candidates c ON c.id = COALESCE(
			j.selected_candidate_id,
			(SELECT c2.id FROM candidates c2
			 WHERE c2.job_id = j.id
			 ORDER BY c2.created_at DESC, c2.id DESC LIMIT 1)
		)
		WHERE j.state IN (`+strings.TrimSuffix(strings.Repeat("?,", len(filter.States)), ",")+`)
		  AND (? = '' OR j.consumer = ?)
		  AND (? = '' OR j.terminal_reason = ?)
		ORDER BY j.updated_at, j.id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RecoveryCandidate
	for rows.Next() {
		var row RecoveryCandidate
		var source, candidateURL, transitionDetail string
		if err := rows.Scan(&row.JobID, &row.State, &row.UpdatedAt, &row.TerminalReason, &source, &candidateURL,
			&transitionDetail); err != nil {
			return nil, err
		}
		if !filter.Since.IsZero() {
			updatedAt, err := time.Parse(time.RFC3339Nano, row.UpdatedAt)
			if err != nil {
				return nil, fmt.Errorf("parsing job %s updated_at: %w", row.JobID, err)
			}
			if updatedAt.Before(filter.Since) {
				continue
			}
		}
		reason := failureReason(transitionDetail)
		if reason == "" {
			reason = normalizeFailureReason(row.TerminalReason)
		}
		if reason == "" {
			reason = "-"
		}
		row.Reason = displayFailureReason(reason)
		if filter.Reason != "" && filter.Reason != reason && filter.Reason != row.Reason {
			continue
		}
		row.Provider = failureProvider(candidateURL)
		// `papio failures --by-provider` names a job with no host by its source.
		if !matchesProvider(filter.Provider, row.Provider) &&
			(row.Provider != "-" || !matchesProvider(filter.Provider, source)) {
			continue
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func matchesProvider(want, provider string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if host, subdomains := strings.CutPrefix(want, "*."); subdomains {
		return provider == host || strings.HasSuffix(provider, "."+host)
	}
	return want == "" || provider == want
}

// DeliveryMayBeOpen reports whether the document-delivery request jobID is
// pinned to, or owns, may still be open at the library: submitted, pending, of
// unknown outcome, or an offered row whose submission may have been sent. A
// second job can join a request through jobs.delivery_request_id.
func (js *Store) DeliveryMayBeOpen(ctx context.Context, jobID string) (bool, error) {
	var open bool
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM jobs j JOIN delivery_requests d ON d.id = j.delivery_request_id OR d.job_id = j.id
			WHERE j.id = ? AND (d.state IN ('submitted', 'pending', 'unknown_outcome')
				OR (d.state = 'offered' AND d.submitted_at IS NOT NULL)))`, jobID).Scan(&open)
	return open, err
}
