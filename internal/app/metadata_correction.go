// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/enrich"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/resolver"
	"papio/internal/store"
	"papio/internal/syspause"
	"papio/internal/work"
)

type citationChecker interface {
	CheckCitation(context.Context, work.Work, bool, func() error) (enrich.CitationCheck, error)
}

// A correction is never a submission. Even a registry echo must not let
// the candidate confirm itself by its DOI alone (ADR-0025).
func correctedDOI(anchor job.SubmittedIdentity) bool {
	for _, id := range anchor.Identifiers {
		if id.Kind == "doi" && id.Provenance == job.ProvenanceVerified {
			return true
		}
	}
	return false
}

// requiresByline also covers a manual supply on a disputed original and a
// failed registry check. An unavailable metadata source is not a refusal to
// fetch, but neither a cache entry nor the disputed DOI can settle the doubt.
func (s *Service) requiresByline(ctx context.Context, id string, anchor job.SubmittedIdentity) (bool, error) {
	if correctedDOI(anchor) {
		return true, nil
	}
	if !anchor.Fields["title"] || !anchor.Fields["authors"] || anchor.Work.DOI == "" {
		return false, nil
	}
	var required bool
	err := s.Jobs.S.DB().QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM events WHERE job_id=? AND (
			kind IN ('job.metadata_corrected','job.metadata_conflict','job.metadata_check_deferred')
			OR (kind='job.metadata_checked' AND json_extract(detail_json,'$.reason')='lookup_failed')
		))`, id).Scan(&required)
	return required, err
}

func (s *Service) checkCorrectedByline(report pdf.ValidationReport, anchor job.SubmittedIdentity) pdf.ValidationReport {
	if report.Identity.Result == pdf.IdentityPass {
		target := anchor.Work
		target.DOI = ""
		byline := pdf.MatchIdentityWithThreshold(report.Text.Excerpt, target, s.Config.PDF.TitleMatchThreshold)
		if byline.Result != pdf.IdentityPass {
			report.Identity = byline
		} else {
			report.Identity.Evidence = append(report.Identity.Evidence, byline.Evidence...)
		}
	}
	return report
}

// checkCitation runs before the DOI cache, and for at most one old wrong-work
// park per maintenance pass. The result means stop processing this job (or,
// for maintenance, that a lookup spent this pass's allowance). The durable
// decision prevents a retry, restart or another wrong-work page from looping.
func (s *Service) checkCitation(ctx context.Context, row *job.Row, anchor job.SubmittedIdentity, park *job.HumanAction) (bool, error) {
	w := anchor.Work
	if !anchor.Attested || !anchor.Fields["title"] || !anchor.Fields["authors"] ||
		w.DOI == "" || w.DOI != row.Work.DOI || w.Title == "" || len(w.Authors) == 0 || correctedDOI(anchor) {
		return false, nil
	}
	if !anchor.Fields["year"] {
		w.Year = 0
	}
	var prior, retryAt string
	var conflict bool
	err := s.Jobs.S.DB().QueryRowContext(ctx, `SELECT kind, COALESCE(json_extract(detail_json,'$.retry_at'),''),
		COALESCE(json_extract(detail_json,'$.conflict'),0) FROM events WHERE job_id=?
		AND kind IN ('job.metadata_checked','job.metadata_corrected','job.metadata_conflict','job.metadata_check_deferred')
		ORDER BY seq DESC LIMIT 1`, row.ID).Scan(&prior, &retryAt, &conflict)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	switch prior {
	case "job.metadata_checked":
		return false, nil
	case "job.metadata_corrected", "job.metadata_conflict":
		if park != nil {
			return false, nil
		}
		return true, s.settleInsufficientIdentity(ctx, row, job.StateResolving)
	case "job.metadata_check_deferred":
		if park != nil && retryAt > store.FormatTime(s.Now()) {
			return false, nil
		}
	}
	if park == nil {
		// Prepared publications are reconciled by Process. A delivery or
		// outstanding browser effect also belongs to the original attempt.
		var bound bool
		if err := s.Jobs.S.DB().QueryRowContext(ctx, `SELECT delivery_request_id IS NOT NULL
			OR EXISTS (SELECT 1 FROM delivery_requests WHERE job_id=j.id)
			OR EXISTS (SELECT 1 FROM artifact_winners WHERE job_id=j.id)
			OR EXISTS (SELECT 1 FROM effect_permits WHERE job_id=j.id AND status IN ('held','unknown_completion'))
			OR EXISTS (SELECT 1 FROM legacy_effect_blockers WHERE job_id=j.id AND status='unresolved')
			FROM jobs j WHERE id=?`, row.ID).Scan(&bound); err != nil || bound {
			return false, err
		}
	}
	const source = config.SourceCrossrefMetadata
	checker, ok := s.Enricher.(citationChecker)
	policy := s.sourcePolicy(source)
	if !ok || !policy.Enabled || !row.Policy.SourceAllowed(source) {
		if conflict && park == nil {
			return true, s.settleInsufficientIdentity(ctx, row, job.StateResolving)
		}
		return false, nil
	}
	// A request for a specific library item or another strong identifier is
	// not authority to create a replacement for a different identifier.
	allow := row.ZotioItemKey == "" && len(anchor.Identifiers) == 1 &&
		row.Work.PMID == "" && row.Work.PMCID == "" && row.Work.OpenAlex == "" && row.Work.ArXiv == "" && row.Work.ISBN == ""
	if park != nil {
		if !allow {
			return false, nil
		}
		if eligible, err := s.Jobs.CorrectionParkEligible(ctx, *park); err != nil || !eligible {
			return false, err
		}
	}
	ctx = budget.WithJobID(ctx, row.ID)
	attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", source)
	if err != nil {
		return false, err
	}
	var admissionErr error
	check, err := checker.CheckCitation(ctx, w, allow, func() error {
		if err := s.Pause.Check(ctx); err != nil {
			return err
		}
		if s.Budgets != nil {
			admissionErr = s.Budgets.Acquire(ctx, source, policy, 0)
		}
		return admissionErr
	})
	if ctx.Err() != nil || errors.Is(err, syspause.ErrPaused) {
		s.settleCancelledAttempt(ctx, attempt, "cancelled", "citation_check_cancelled")
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		return true, err
	}
	if err != nil {
		var plan retryPlan
		outcome := "failed"
		if plan.observeBudgetRefusal(err) {
			outcome = "budget_blocked"
		} else if delay, temporary := resolver.Temporary(err); temporary {
			outcome = "retryable"
			at := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
			if s.Budgets != nil {
				admissionErr = s.Budgets.Defer(ctx, source, policy, at)
			}
		}
		if finishErr := s.Jobs.FinishAttempt(ctx, attempt, outcome, 0, "citation_check_"+safeType(err)); finishErr != nil {
			return true, finishErr
		}
		if admissionErr != nil && outcome != "budget_blocked" {
			return true, admissionErr
		}
		check.Reason = "lookup_failed"
		check.Conflict = check.Conflict || conflict
		// One more pass for an interrupted search. A closed optional source
		// must not stall ordinary acquisition absent a known contradiction.
		if prior == "" && outcome != "failed" {
			at := laterTime(plan.at(), plan.advisory)
			if at.IsZero() {
				at = s.Now().Add(time.Minute)
			}
			if err := s.Jobs.RecordEvent(ctx, row.ID, "job.metadata_check_deferred", map[string]any{
				"retry_at": store.FormatTime(at), "conflict": check.Conflict,
			}); err != nil {
				return true, err
			}
			if check.Conflict && park == nil {
				return true, s.Jobs.Transition(ctx, row.ID, row.State, job.StateRetryWait,
					map[string]any{"reason": "metadata_correction_deferred"}, job.WithRetryAt(at))
			}
			return park != nil, nil
		}
	} else if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "citation_check_"+check.Reason); err != nil {
		return true, err
	}
	if check.Conflict || conflict {
		return true, s.Jobs.SettleDOIConflict(ctx, row, park, job.CorrectionResult{DOI: check.DOI, Reason: check.Reason})
	}
	return park != nil, s.Jobs.RecordEvent(ctx, row.ID, "job.metadata_checked", map[string]any{"reason": check.Reason, "source": source})
}
