// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"papio/internal/store"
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
	// Reason is a reason as `papio jobs failures` or `papio failures` prints
	// it, or the job's terminal reason.
	Reason string
	// Provider is a provider host, which also covers its subdomains, or a
	// source name.
	Provider string
	// Since keeps jobs last updated at or after this time.
	Since    time.Time
	Consumer string
}

// RecoveryCandidate is one job a filter selected.
type RecoveryCandidate struct {
	JobID          string
	State          string
	TerminalReason string
	Provider       string
	Reason         string
	// LiveDelivery is true while a document-delivery request for the job may
	// still be open at the library.
	LiveDelivery bool
}

// RecoveryCandidates lists the matching jobs, least recently updated first. It
// labels each job as the two failure reports do, so a group they print can be
// selected with the values they print.
func (js *Store) RecoveryCandidates(ctx context.Context, filter RecoveryFilter) ([]RecoveryCandidate, error) {
	if len(filter.States) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(filter.States)+2)
	for _, state := range filter.States {
		args = append(args, state)
	}
	args = append(args, filter.Consumer, filter.Consumer)
	//nolint:gosec // only generated "?" placeholders enter the query text.
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT j.id, j.state, j.updated_at, COALESCE(j.terminal_reason, ''),
		       COALESCE(c.source, ''), COALESCE(c.url_redacted, ''),
		       COALESCE(e.kind, ''), COALESCE(e.detail_json, '{}'),
		       COALESCE((SELECT t.detail_json FROM events t
		                 WHERE t.job_id = j.id AND t.kind = 'job.transition'
		                 ORDER BY t.seq DESC LIMIT 1), '{}'),
		       EXISTS (SELECT 1 FROM delivery_requests d WHERE d.job_id = j.id
		               AND (d.state IN ('submitted', 'pending', 'unknown_outcome')
		                    OR (d.state = 'offered' AND d.submitted_at IS NOT NULL)))
		FROM jobs j
		LEFT JOIN candidates c ON c.id = COALESCE(
			j.selected_candidate_id,
			(SELECT c2.id FROM candidates c2
			 WHERE c2.job_id = j.id
			 ORDER BY c2.created_at DESC, c2.id DESC LIMIT 1)
		)
		LEFT JOIN events e ON e.seq = (
			SELECT e2.seq FROM events e2
			WHERE e2.job_id = j.id
			  AND e2.kind IN ('job.transition', 'browser.provider_outcome', 'browser.error')
			ORDER BY e2.seq DESC LIMIT 1
		)
		WHERE j.state IN (`+strings.TrimSuffix(strings.Repeat("?,", len(filter.States)), ",")+`)
		  AND (? = '' OR j.consumer = ?)
		ORDER BY j.updated_at, j.id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RecoveryCandidate
	for rows.Next() {
		var row RecoveryCandidate
		var updatedAtText, source, candidateURL, eventKind, eventDetail, transitionDetail string
		if err := rows.Scan(&row.JobID, &row.State, &updatedAtText, &row.TerminalReason, &source, &candidateURL,
			&eventKind, &eventDetail, &transitionDetail, &row.LiveDelivery); err != nil {
			return nil, err
		}
		if !filter.Since.IsZero() {
			updatedAt, err := time.Parse(time.RFC3339Nano, updatedAtText)
			if err != nil {
				return nil, fmt.Errorf("parsing job %s updated_at: %w", row.JobID, err)
			}
			if updatedAt.Before(filter.Since) {
				continue
			}
		}
		row.Provider, row.Reason, err = store.FailureLabels(row.TerminalReason, source, candidateURL, eventKind, eventDetail)
		if err != nil {
			return nil, fmt.Errorf("decoding decisive event for job %s: %w", row.JobID, err)
		}
		groupReason := failureReason(transitionDetail)
		if groupReason == "" {
			groupReason = normalizeFailureReason(row.TerminalReason)
		}
		if groupReason == "" {
			groupReason = "-"
		}
		if !matchesReason(filter.Reason, row.Reason, groupReason, row.TerminalReason) ||
			!matchesProvider(filter.Provider, row.Provider, failureProvider(candidateURL)) {
			continue
		}
		if filter.Reason != "" && row.Reason != filter.Reason {
			row.Reason = filter.Reason
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func matchesReason(want string, reasons ...string) bool {
	return want == "" || slices.ContainsFunc(reasons, func(reason string) bool {
		return reason == want || (reason != "" && displayFailureReason(reason) == want)
	})
}

func matchesProvider(want string, providers ...string) bool {
	want = strings.TrimSuffix(strings.ToLower(want), ".")
	return want == "" || slices.ContainsFunc(providers, func(provider string) bool {
		provider = strings.ToLower(provider)
		return provider == want || strings.HasSuffix(provider, "."+want)
	})
}
