// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"database/sql"
	"slices"

	"papio/internal/store"
	"papio/internal/work"
)

// CorrectionParkEligible is checked both before spending a lookup and inside
// the replacement transaction. A stale action, live adoption, delivery or
// effect must keep its original owner. Never act on a diagnosis inferred
// from free text or on an unrelated manual download.
func (js *Store) CorrectionParkEligible(ctx context.Context, a HumanAction) (bool, error) {
	return correctionParkEligible(ctx, js.S.DB(), a)
}

func correctionParkEligible(ctx context.Context, q submittedIdentityQuerier, a HumanAction) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM human_actions a JOIN jobs j ON j.id=a.job_id
		WHERE a.id=? AND a.revision=? AND a.job_id=? AND a.status='open'
		AND a.kind='manual_download' AND a.diagnosis='wrong_work'
		AND j.state='awaiting_human' AND j.lease_owner IS NULL AND j.acquisition_disposition='active'
		AND j.artifact_sha256 IS NULL AND j.delivery_request_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM human_actions h WHERE h.job_id=j.id AND h.status='open' AND h.id<>a.id)
		AND NOT EXISTS (SELECT 1 FROM delivery_requests d WHERE d.job_id=j.id)
		AND NOT EXISTS (SELECT 1 FROM artifact_publications p WHERE p.job_id=j.id)
		AND NOT EXISTS (SELECT 1 FROM pdf_grabs g WHERE g.job_id=j.id)`+publisherRetryGate+`)`,
		publisherRetryGateArgs(store.Now(), a.ID, a.Revision, a.JobID)...).Scan(&ok)
	return ok, err
}

// CorrectionResult carries no URL, provider response or invented submission.
// An empty DOI records a refusal, not authority to try another search.
type CorrectionResult struct {
	DOI    string
	Reason string
}

// SettleDOIConflict leaves the original request (including its raw DOI) and
// every receipt intact. Only the new job can ever own corrected bytes. The
// transition, its explanation and both directions of the link commit together.
func (js *Store) SettleDOIConflict(ctx context.Context, row *Row, park *HumanAction, result CorrectionResult) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	// Reserve the writer and fence the exact lease, action and policy snapshot
	// observed before the network requests. A retry cannot spawn a second job.
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET state=state
		WHERE id=? AND state=? AND updated_at=? AND work_request_id=? AND acquisition_disposition='active'
		AND COALESCE(lease_owner,'')=? AND (lease_owner IS NULL OR lease_expires_at>?)
		AND artifact_sha256 IS NULL AND delivery_request_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM artifact_publications p WHERE p.job_id=jobs.id)
		AND NOT EXISTS (SELECT 1 FROM artifact_winners w WHERE w.job_id=jobs.id)
		AND NOT EXISTS (SELECT 1 FROM delivery_requests d WHERE d.job_id=jobs.id)
		AND NOT EXISTS (SELECT 1 FROM effect_permits p WHERE p.job_id=jobs.id AND p.status IN ('held','unknown_completion'))
		AND NOT EXISTS (SELECT 1 FROM legacy_effect_blockers l WHERE l.job_id=jobs.id AND l.status='unresolved')
		AND NOT EXISTS (SELECT 1 FROM events e WHERE e.job_id=jobs.id AND e.kind='job.metadata_corrected')`,
		row.ID, row.State, row.UpdatedAt, row.WorkRequestID, row.LeaseOwner, now)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed != 1 {
		return ErrConflict
	}
	if park != nil {
		ok, err := correctionParkEligible(ctx, tx, *park)
		if err != nil {
			return err
		}
		if !ok || park.JobID != row.ID {
			return ErrConflict
		}
	} else if row.State != StateResolving {
		return ErrConflict
	}
	anchor, err := SubmittedIdentityTx(ctx, tx, row.ID)
	if err != nil {
		return err
	}
	if !anchor.Attested || !anchor.Fields["title"] || !anchor.Fields["authors"] ||
		anchor.Work.DOI != row.Work.DOI || anchor.Work.Title != row.Work.Title ||
		!slices.Equal(anchor.Work.Authors, row.Work.Authors) || anchor.Work.Year != row.Work.Year {
		return ErrConflict
	}
	var child string
	if result.DOI != "" {
		doi, err := work.NormalizeDOI(result.DOI)
		if err != nil || doi != result.DOI || doi == row.Work.DOI || len(anchor.Identifiers) != 1 ||
			anchor.Identifiers[0].Provenance != ProvenanceSubmitted || row.ZotioItemKey != "" {
			return ErrConflict
		}
		// An existing job has its own filing intent. Never claim it as our
		// child, change its policy or submit a second acquisition beside it.
		var duplicate bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM identifiers i JOIN jobs j ON j.work_request_id=i.work_request_id
			WHERE i.kind='doi' AND i.value=? AND j.state NOT IN ('unavailable','failed','cancelled'))`, doi).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate {
			result.Reason = "corrected_work_already_requested"
		} else {
			child, err = insertCorrectedJob(ctx, tx, row, anchor, doi, now)
			if err != nil {
				return err
			}
		}
	}
	kind := "job.metadata_conflict"
	detail := map[string]any{"original_doi": row.Work.DOI, "source": "crossref_metadata", "evidence": result.Reason}
	if child != "" {
		kind = "job.metadata_corrected"
		detail["new_job_id"], detail["corrected_doi"], detail["existing"] = child, result.DOI, false
	}
	if err := insertEventTx(ctx, tx, row.ID, now, kind, detail); err != nil {
		return err
	}
	if park == nil || child != "" {
		if park != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE human_actions SET status='resolved', resolved_at=? WHERE id=?`, now, park.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET terminal_reason=? WHERE id=?`, TerminalReasonInsufficientIdentityEvidence, row.ID); err != nil {
			return err
		}
		if err := js.TransitionTx(ctx, tx, row.ID, row.State, StateUnavailable,
			`{"from":"`+row.State+`","to":"unavailable","reason":"metadata_conflict"}`, TransitionTxConfig{}, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if row.LeaseOwner != "" {
		js.unholdJobIfHolder(row.ID, row.LeaseOwner)
	}
	return nil
}

func insertCorrectedJob(ctx context.Context, tx *sql.Tx, row *Row, anchor SubmittedIdentity, doi, now string) (string, error) {
	pol := row.Policy
	if pol.MaxCostUSD != nil && row.SpentUSD > 0 {
		remaining := max(0, *pol.MaxCostUSD-row.SpentUSD)
		pol.MaxCostUSD = &remaining
	}
	policy, err := encodePolicy(pol)
	if err != nil {
		return "", err
	}
	requestID, jobID := NewID("wr"), NewID("job")
	// Copy only the original bibliography, not any metadata, identifier or
	// book binding inferred from the wrong paper.
	res, err := tx.ExecContext(ctx, `INSERT INTO work_requests
		(id, created_at, requester, collection_key, title, authors_json, year, desired_version, max_cost_usd, submitted_fields)
		SELECT ?, ?, requester, collection_key, title, authors_json, CASE WHEN ? THEN year END, ?, ?, submitted_fields
		FROM work_requests w WHERE w.id=? AND COALESCE(zotio_item_key,'')=''
		AND NOT EXISTS (SELECT 1 FROM identifiers i WHERE i.work_request_id=w.id AND i.kind<>'doi')`,
		requestID, now, anchor.Fields["year"], pol.DesiredVersion, pol.MaxCostUSD, row.WorkRequestID)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO identifiers(work_request_id, kind, value, raw, provenance)
		VALUES (?, 'doi', ?, ?, 'verified')`, requestID, doi, doi); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO jobs
		(id, work_request_id, state, policy_json, consumer, queue_class, enqueued_at, created_at, updated_at)
		SELECT ?, ?, 'queued', ?, consumer, queue_class, ?, ?, ? FROM jobs WHERE id=?`,
		jobID, requestID, string(policy), now, now, now, row.ID); err != nil {
		return "", err
	}
	created := map[string]any{"request_id": requestID, "work": "doi:" + doi, "correction_of": row.ID}
	if len(pol.ImportTags) != 0 {
		created["import_tags"] = pol.ImportTags
	}
	return jobID, insertEventTx(ctx, tx, jobID, now, "job.created", created)
}
