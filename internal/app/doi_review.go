// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/enrich"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/resolver"
	"papio/internal/syspause"
	"papio/internal/work"
)

// doiSpellingTimeout bounds one spelling, its budget wait included. Each
// spelling has its own allowance, so a slow first answer cannot hide the second.
const doiSpellingTimeout = 10 * time.Second

type doiRecordChecker interface {
	CheckDOIRecord(context.Context, string, work.Work, func() error) (enrich.DOIRecordCheck, error)
}

// doiSpellings is one front-matter DOI and the requested DOI that differs from
// it only by the slash run after the registrant.
type doiSpellings struct {
	citation  work.Work
	requested string
	found     string
}

// ambiguousSpellings returns nil unless the review is about exactly that pair
// and the requester's own title and authors can judge both records. Metadata
// that a source supplied for the requested DOI would only confirm itself.
func ambiguousSpellings(anchor job.SubmittedIdentity, excerpt string, veto pdf.ConclusiveIdentity) *doiSpellings {
	w := anchor.Work
	if veto.Verdict != pdf.VetoAmbiguous || len(veto.DOIs) != 1 || !anchor.Attested ||
		!anchor.Fields["title"] || !anchor.Fields["authors"] || strings.TrimSpace(w.Title) == "" || len(w.Authors) == 0 {
		return nil
	}
	// The job can be bound to other DOIs. Ask the veto itself whether the
	// requested one is the near match, so this adds no second DOI relation.
	if pdf.CheckConclusiveIdentity(excerpt, []string{w.DOI}).Verdict != pdf.VetoAmbiguous {
		return nil
	}
	requested, err := work.NormalizeDOI(w.DOI)
	if err != nil {
		return nil
	}
	found, err := work.NormalizeDOI(veto.DOIs[0])
	if err != nil || found == requested || work.HasDotSegment(found) || work.HasDotSegment(requested) {
		return nil
	}
	if !anchor.Fields["year"] {
		w.Year = 0
	}
	return &doiSpellings{citation: w, requested: requested, found: found}
}

// explainDOISpellings tells the reviewer what Crossref records under each exact
// spelling. It runs once, for the review that is about to open. It changes only
// the explanation: no answer accepts, rejects or rebinds the file, and no
// failure stops the review.
func (s *Service) explainDOISpellings(ctx context.Context, row *job.Row, review *candidateIdentityReview) {
	pair, evidence := review.spellings, review.binding.ReviewEvidence
	if pair == nil || evidence == nil {
		return
	}
	checker, ok := s.Enricher.(doiRecordChecker)
	policy := s.sourcePolicy(config.SourceCrossrefMetadata)
	if !ok || !policy.Enabled || !row.Policy.SourceAllowed(config.SourceCrossrefMetadata) {
		return
	}
	requested := s.checkDOISpelling(ctx, row.ID, checker, policy, pair.citation, pair.requested)
	if ctx.Err() != nil {
		return
	}
	found := s.checkDOISpelling(ctx, row.ID, checker, policy, pair.citation, pair.found)
	if ctx.Err() != nil {
		return
	}
	// The exact spellings stand in RequestedDOI and FoundDOI. Only fixed words
	// and counts enter this line, never registry text.
	detail := fmt.Sprintf("Crossref: requested DOI (%s) %s; PDF DOI (%s) %s. %s",
		slashRun(pair.requested), requested, slashRun(pair.found), found, evidence.Detail)
	if runes := []rune(detail); len(runes) > 200 { // the protocol's limit for one evidence field
		detail = string(runes[:199]) + "…"
	}
	evidence.Detail = strings.TrimSpace(detail)
}

func slashRun(doi string) string {
	_, suffix, _ := strings.Cut(doi, "/")
	n := 1 + len(suffix) - len(strings.TrimLeft(suffix, "/"))
	if n == 1 {
		return "1 slash"
	}
	return fmt.Sprintf("%d slashes", n)
}

// checkDOISpelling makes at most one logical lookup, under its own attempt, and
// returns the words for the reviewer.
func (s *Service) checkDOISpelling(ctx context.Context, jobID string, checker doiRecordChecker, policy config.Source, citation work.Work, doi string) string {
	const source = config.SourceCrossrefMetadata
	const unavailable = "could not be checked"
	if s.Pause.Check(ctx) != nil {
		return unavailable
	}
	attempt, err := s.Jobs.StartAttempt(ctx, jobID, 0, "resolve", source)
	if err != nil {
		// Never send a request that no attempt records.
		log.Printf("papio: starting DOI spelling check for job %s: %s", jobID, safeType(err))
		return unavailable
	}
	lookup, cancel := context.WithTimeout(budget.WithJobID(ctx, jobID), doiSpellingTimeout)
	defer cancel()
	check, err := checker.CheckDOIRecord(lookup, doi, citation, func() error {
		if err := s.Pause.Check(lookup); err != nil {
			return err
		}
		if s.Budgets != nil {
			return s.Budgets.Acquire(lookup, source, policy, 0)
		}
		return nil
	})

	words, outcome, detail := unavailable, "success", "doi_spelling_"+string(check)
	if err != nil {
		detail = "doi_spelling_" + safeType(err)
		// The plan only classifies here. An explanation never schedules a job.
		var plan retryPlan
		delay, temporary := resolver.Temporary(err)
		switch {
		case ctx.Err() != nil || errors.Is(err, syspause.ErrPaused):
			outcome = "cancelled"
		case plan.observeBudgetRefusal(err):
			outcome = "budget_blocked"
		case lookup.Err() != nil:
			// This check's own deadline is no reason to close the source.
			outcome, detail = "retryable", "doi_spelling_timeout"
		case temporary:
			outcome = "retryable"
			if s.Budgets != nil {
				at := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
				if err := s.Budgets.Defer(ctx, source, policy, at); err != nil {
					log.Printf("papio: deferring %s after a DOI spelling check: %s", source, safeType(err))
				}
			}
		default:
			outcome, words = "failed", "gave an unusable answer"
		}
	} else {
		switch check {
		case enrich.DOIRecordMatches:
			words = "matches the citation"
		case enrich.DOIRecordConflicts:
			words = "names a different work"
		case enrich.DOIRecordInconclusive:
			words = "is inconclusive"
		case enrich.DOIRecordMissing:
			words = "has no record"
		}
	}
	if err := s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, outcome, 0, detail); err != nil {
		log.Printf("papio: finishing DOI spelling check for job %s: %s", jobID, safeType(err))
	}
	return words
}
