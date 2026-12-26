// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
)

// unavailableRecheckScanLimit bounds one maintenance pass to two submissions.
// At the one-minute cadence, 2/minute is a 120/hour ceiling. The oldest-first
// cursor drains 2,000 jobs in about 17 hours while keeping re-checks in the same
// order as the slowest paced source, instead of sending 200 times that pace.
const unavailableRecheckScanLimit = 2

type unavailableRecheckCursor struct {
	updatedAt string
	id        string
}

// UnavailableRecheck re-submits old unavailable outcomes through the ordinary
// application boundary. The cursor makes each bounded pass continue through a
// large backlog before it wraps to the oldest still-eligible outcome.
type UnavailableRecheck struct {
	svc *Service

	mu     sync.Mutex
	cursor unavailableRecheckCursor
}

// UnavailableRechecker returns a maintenance runner for terminal unavailable
// outcomes. It satisfies daemon.MaintenanceRunner without importing that
// package.
func (s *Service) UnavailableRechecker() *UnavailableRecheck {
	return &UnavailableRecheck{svc: s}
}

// RunDue performs one bounded, best-effort unavailable re-check pass.
func (r *UnavailableRecheck) RunDue(ctx context.Context) error {
	if r == nil || r.svc == nil || r.svc.Jobs == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runDue(ctx)
}

func (r *UnavailableRecheck) runDue(ctx context.Context) error {
	days := r.svc.Config.Zotio.UnavailableRecheckDays
	if days <= 0 {
		return nil
	}
	now := time.Now
	if r.svc.Now != nil {
		now = r.svc.Now
	}
	cutoff := store.FormatTime(now().Add(-time.Duration(days) * 24 * time.Hour))
	ids, cursor, err := r.selectDue(ctx, cutoff, r.cursor)
	if err != nil {
		return err
	}
	if len(ids) == 0 && r.cursor.updatedAt != "" {
		r.cursor = unavailableRecheckCursor{}
		ids, cursor, err = r.selectDue(ctx, cutoff, r.cursor)
		if err != nil {
			return err
		}
	}
	if len(ids) != 0 {
		r.cursor = cursor
	}

	for _, id := range ids {
		if ctx.Err() != nil {
			return nil
		}
		row, err := r.svc.Jobs.Get(ctx, id)
		if err != nil {
			log.Printf("papio: unavailable recheck: load job %s: %v", id, err)
			continue
		}
		if row.State != job.StateUnavailable || job.RecheckExempt(row.TerminalReason) {
			continue
		}
		updatedAt, err := time.Parse(time.RFC3339Nano, row.UpdatedAt)
		if err != nil {
			log.Printf("papio: unavailable recheck: job %s updated_at %q: %v", id, row.UpdatedAt, err)
			continue
		}
		if !updatedAt.Before(now().UTC().Add(-time.Duration(days) * 24 * time.Hour)) {
			continue
		}
		blocked, err := r.sameWorkAlreadyActiveOrDelivered(ctx, row)
		if err != nil {
			log.Printf("papio: unavailable recheck: same-work probe for job %s: %v", id, err)
			continue
		}
		if blocked {
			continue
		}
		already, err := r.alreadyRechecked(ctx, row.ID)
		if err != nil {
			log.Printf("papio: unavailable recheck: prior-recheck probe for job %s: %v", id, err)
			continue
		}
		if already {
			continue
		}
		refused, err := r.refusalStillApplies(ctx, row)
		if err != nil {
			log.Printf("papio: unavailable recheck: prior-refusal probe for job %s: %v", id, err)
			continue
		}
		if refused {
			continue
		}

		request := unavailableWorkRequest(row)
		autoImport := row.Policy.AutoImport
		if _, err := r.svc.SubmitWithOptionsAs(ctx, job.PrincipalUnknown, request, SubmitOptions{
			AutoImport:        &autoImport,
			RecheckOf:         row.ID,
			RecheckWindowDays: days,
		}); err != nil {
			// Preserve invalid snapshots in history without repeating the
			// submission until its missing profile returns or a new outcome
			// supersedes the refusal.
			var invalid *InvalidRequestError
			if errors.As(err, &invalid) {
				resolverName := strings.TrimSpace(request.Resolver)
				if resolverName == "" {
					resolverName = strings.TrimSpace(r.svc.Config.Browser.DefaultResolver)
				}
				_, configured := r.svc.Config.OpenURLBaseFor(resolverName)
				if recordErr := r.svc.Jobs.RecordEvent(ctx, row.ID, "unavailable.recheck_refused", map[string]any{
					"reason": invalid.Error(), "resolver": resolverName, "window_days": days,
					"resolver_missing": resolverName != "" && !configured,
				}); recordErr != nil {
					log.Printf("papio: unavailable recheck: record refusal for job %s: %v", id, recordErr)
				}
			}
			// Other failures stay due so a later pass can retry them.
			log.Printf("papio: unavailable recheck: resubmit job %s: %v", id, err)
		}
	}
	return nil
}

func (r *UnavailableRecheck) selectDue(ctx context.Context, cutoff string, after unavailableRecheckCursor) ([]string, unavailableRecheckCursor, error) {
	query := `SELECT j.id, j.updated_at
		FROM jobs j
		WHERE j.state = ? AND julianday(j.updated_at) < julianday(?)
		  AND NOT EXISTS (
			SELECT 1 FROM events e
			WHERE e.job_id = j.id AND e.kind = 'unavailable.recheck'
		  )`
	args := []any{job.StateUnavailable, cutoff}
	if after.updatedAt != "" {
		query += ` AND (
			julianday(j.updated_at) > julianday(?)
			OR (
				julianday(j.updated_at) = julianday(?)
				AND (j.updated_at > ? OR (j.updated_at = ? AND j.id > ?))
			)
		)`
		args = append(args, after.updatedAt, after.updatedAt, after.updatedAt, after.updatedAt, after.id)
	}
	query += ` ORDER BY julianday(j.updated_at) ASC, j.updated_at ASC, j.id ASC LIMIT ?`
	args = append(args, unavailableRecheckScanLimit)

	rows, err := r.svc.Jobs.S.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, unavailableRecheckCursor{}, err
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, 0, unavailableRecheckScanLimit)
	var cursor unavailableRecheckCursor
	for rows.Next() {
		var id, updatedAt string
		if err := rows.Scan(&id, &updatedAt); err != nil {
			_ = rows.Close()
			return nil, unavailableRecheckCursor{}, err
		}
		ids = append(ids, id)
		cursor = unavailableRecheckCursor{updatedAt: updatedAt, id: id}
	}
	if err := rows.Close(); err != nil {
		return nil, unavailableRecheckCursor{}, err
	}
	if err := rows.Err(); err != nil {
		return nil, unavailableRecheckCursor{}, err
	}
	return ids, cursor, nil
}

// sameWorkAlreadyActiveOrDelivered uses the same strongest canonical identity
// as job.Store's submit-time live-job lookup. Submit repeats the live check in
// its own transaction. This probe adds ready and imported, which are terminal
// for submission dedupe but must suppress a maintenance re-check.
func (r *UnavailableRecheck) sameWorkAlreadyActiveOrDelivered(ctx context.Context, row *job.Row) (bool, error) {
	kind, value, ok := strings.Cut(row.Work.Describe(), ":")
	if !ok {
		return false, nil
	}
	switch kind {
	case "doi", "pmid", "pmcid", "arxiv", "isbn", "openalex":
	default:
		return false, nil
	}
	var exists bool
	err := r.svc.Jobs.S.DB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM jobs j
			JOIN identifiers i ON i.work_request_id = j.work_request_id
			WHERE i.kind = ? AND i.value = ? AND j.id != ? AND `+job.IdentifierNamesWork+`
			  AND j.state NOT IN (?, ?, ?)
		)`, kind, value, row.ID, job.StateUnavailable, job.StateFailed, job.StateCancelled).Scan(&exists)
	return exists, err
}

func (r *UnavailableRecheck) alreadyRechecked(ctx context.Context, jobID string) (bool, error) {
	var exists bool
	err := r.svc.Jobs.S.DB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM events WHERE job_id = ? AND kind = 'unavailable.recheck'
		)`, jobID).Scan(&exists)
	return exists, err
}

// refusalStillApplies keeps invalid snapshots quiet only within their current
// unavailable outcome. A restored resolver makes the same snapshot valid again.
func (r *UnavailableRecheck) refusalStillApplies(ctx context.Context, row *job.Row) (bool, error) {
	events, err := r.svc.Jobs.Events(ctx, row.ID)
	if err != nil {
		return false, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		detail, _ := event["detail"].(map[string]any)
		if event["kind"] == "job.transition" && detail["to"] == job.StateUnavailable {
			return false, nil
		}
		if event["kind"] != "unavailable.recheck_refused" {
			continue
		}
		if missing, _ := detail["resolver_missing"].(bool); missing {
			refusedResolver, _ := detail["resolver"].(string)
			resolverName := strings.TrimSpace(row.Policy.Resolver)
			if resolverName == "" {
				resolverName = strings.TrimSpace(r.svc.Config.Browser.DefaultResolver)
			}
			if resolverName != refusedResolver {
				return false, nil
			}
			_, configured := r.svc.Config.OpenURLBaseFor(resolverName)
			return !configured, nil
		}
		return true, nil
	}
	return false, nil
}

func unavailableWorkRequest(row *job.Row) protocol.WorkRequest {
	identifiers := &protocol.Identifiers{
		DOI: row.Work.DOI, PMID: row.Work.PMID, PMCID: row.Work.PMCID, ArXiv: row.Work.ArXiv,
		ISBN: row.Work.ISBN, OpenAlex: row.Work.OpenAlex,
	}
	if identifiers.DOI == "" && identifiers.PMID == "" && identifiers.PMCID == "" && identifiers.ArXiv == "" && identifiers.ISBN == "" && identifiers.OpenAlex == "" {
		identifiers = nil
	}
	return protocol.WorkRequest{
		SchemaVersion:      protocol.WorkRequestSchemaVersion,
		RequestID:          row.WorkRequestID,
		Identifiers:        identifiers,
		Title:              row.Work.Title,
		Authors:            append([]string(nil), row.Work.Authors...),
		Year:               row.Work.Year,
		ZotioItemKey:       row.ZotioItemKey,
		Collection:         row.Policy.Collection,
		DesiredVersion:     row.Policy.DesiredVersion,
		AccessModeOverride: row.Policy.AccessMode,
		Resolver:           row.Policy.Resolver,
		MaxCostUSD:         row.Policy.MaxCostUSD,
		SourcesAllow:       append([]string(nil), row.Policy.SourcesAllow...),
		SourcesDeny:        append([]string(nil), row.Policy.SourcesDeny...),
	}
}
