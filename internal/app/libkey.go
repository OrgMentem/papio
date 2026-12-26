// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"log"
	"strings"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/resolver"
	"papio/internal/resolvers/libkey"
	"papio/internal/work"
)

// InstitutionRouter answers what one institution's library offers for a work
// (ADR-0016 api mode). It never returns an error: every problem is an outcome
// that leaves the job on its OpenURL route.
type InstitutionRouter interface {
	Resolve(ctx context.Context, profile string, w work.Work) libkey.Lookup
	Cached(profile string, w work.Work) (libkey.Lookup, bool)
}

// IntegrityNotices records the identifiers one source matched for a work.
// An empty list withdraws that source's earlier notices for it.
type IntegrityNotices interface {
	RecordReportedNotices(ctx context.Context, doi, pmid, title string, natures []string) error
}

// libKeyLookupEventKind records one answered lookup. The detail holds only the
// outcome and which kinds of route were offered: never an address, because one
// may carry a Third Iron article id, and never the request.
const libKeyLookupEventKind = "libkey.lookup"

// lookUpLibKey returns the library's current answer for a job, asking Third
// Iron at most once per work and day. Looking up is metadata resolution, so it
// does not depend on the access mode; opening a route does.
func (s *Service) lookUpLibKey(ctx context.Context, row *job.Row) libkey.InstitutionResolution {
	if s.LibKey == nil || !row.Policy.SourceAllowed(config.SourceLibKey) || s.Pause.Check(ctx) != nil {
		return libkey.InstitutionResolution{}
	}
	lookup := s.LibKey.Resolve(ctx, row.Policy.Resolver, row.Work)
	if lookup.Fresh {
		s.recordLibKeyLookup(ctx, row, lookup)
	}
	return lookup.Resolution
}

func (s *Service) recordLibKeyLookup(ctx context.Context, row *job.Row, lookup libkey.Lookup) {
	res := lookup.Resolution
	detail := map[string]any{"outcome": string(lookup.Outcome)}
	if lookup.Outcome == libkey.OutcomeResolved {
		detail["open_access"] = res.OpenCandidate != nil
		detail["full_text"] = res.FullTextRoute != nil
		detail["landing"] = res.LandingRoute != nil
		detail["resolver"] = res.ResolverRoute != nil
		detail["delivery"] = res.DeliveryRoute != nil
		if len(res.IntegrityNotices) > 0 {
			detail["integrity_notices"] = res.IntegrityNotices
		}
		if res.RejectedRoutes > 0 {
			detail["rejected_routes"] = res.RejectedRoutes
		}
	}
	if err := s.Jobs.RecordEvent(ctx, row.ID, libKeyLookupEventKind, detail); err != nil {
		log.Printf("papio: recording LibKey lookup for %s: %v", row.ID, err)
	}
	if lookup.Outcome != libkey.OutcomeResolved || s.IntegrityNotices == nil {
		return
	}
	// A PMID lookup requires a matching PMID in the response. A DOI
	// lookup does not, so never link a PMID merely supplied with a DOI.
	var pmid string
	if _, err := work.NormalizeDOI(row.Work.DOI); err != nil {
		pmid = row.Work.PMID
	}
	// A notice informs; it never holds the job (ADR-0016 Decision 3).
	title := row.Work.Title
	if title == "" {
		title = res.Title
	}
	if err := s.IntegrityNotices.RecordReportedNotices(ctx, res.DOI, pmid, title, res.IntegrityNotices); err != nil {
		log.Printf("papio: recording LibKey integrity notices for %s: %v", row.ID, err)
	}
}

// appendLibKeyCandidate starts a new lookup only after ordinary sources and
// siblings run out. A previous hop already crossed that boundary: restore its
// live URL before the pending queue runs, even when ordinary sources repeat
// their dead links. An invalid parent can still have a pending landing read
// or derived PDF, so its status alone cannot rule out a retry.
func (s *Service) appendLibKeyCandidate(ctx context.Context, row *job.Row, plan retryPlan, all []resolver.Candidate) ([]resolver.Candidate, error) {
	if s.LibKey == nil || !row.Policy.SourceAllowed(config.SourceLibKey) {
		return all, nil
	}
	atBoundary := len(all) == 0 && plan.atSiblingSearchBoundary(false)
	if len(all) == 0 && !atBoundary {
		exhausted, err := s.retryBudgetExhaustedProven(ctx, row.ID)
		atBoundary = err == nil && exhausted
	}
	if !atBoundary {
		var previous bool
		if err := s.Jobs.S.DB().QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM candidates WHERE job_id = ? AND source = ?)`,
			row.ID, config.SourceLibKey).Scan(&previous); err != nil {
			return nil, err
		}
		if !previous {
			return all, nil
		}
	}
	if open := s.lookUpLibKey(ctx, row).OpenCandidate; open != nil {
		all = append(all, *open)
	}
	return all, nil
}

// libKeyHop is the same step at the fetch-exhaustion boundary, where every
// candidate failed. It reports whether it queued a new candidate.
func (s *Service) libKeyHop(ctx context.Context, row *job.Row, live map[string]resolver.Candidate) (bool, error) {
	open := s.lookUpLibKey(ctx, row).OpenCandidate
	if open == nil {
		return false, nil
	}
	ranked, evidence := resolver.Rank(row.Policy.DesiredVersion, []resolver.Candidate{*open})
	persisted, hopLive := candidateRows(row, ranked, evidence)
	inserted, err := s.Jobs.InsertCandidates(ctx, row.ID, persisted)
	if err != nil || inserted == 0 {
		return false, err
	}
	for key, candidate := range hopLive {
		live[key] = candidate
	}
	return true, nil
}

// browserURLFor is the address an open-access browser handoff keeps for a
// candidate. The handoff detail is stored, so a LibKey candidate contributes
// its landing page: its own address holds an article id that must not be
// persisted. Empty means this candidate has no address to hand over.
func browserURLFor(candidate resolver.Candidate) string {
	target := candidate.URL
	if candidate.Source == config.SourceLibKey {
		target = candidate.Landing
	}
	if !strings.HasPrefix(target, "https://") {
		return ""
	}
	return target
}

// refreshLibKeyRoute renews the in-memory route of a job already waiting for
// the browser, after a restart or after the route expired. It reports whether
// it asked Third Iron, so a maintenance pass sends at most one request.
func (s *Service) refreshLibKeyRoute(ctx context.Context, row *job.Row) bool {
	if s.LibKey == nil || !row.Policy.SourceAllowed(config.SourceLibKey) || s.Pause.Check(ctx) != nil {
		return false
	}
	if _, ok := s.LibKey.Cached(row.Policy.Resolver, row.Work); ok {
		return false
	}
	lookup := s.LibKey.Resolve(ctx, row.Policy.Resolver, row.Work)
	if lookup.Fresh {
		s.recordLibKeyLookup(ctx, row, lookup)
	}
	return lookup.Fresh
}

// deliveryFormURL is the request form a delivery prefill action opens. For the
// libkey kind it is the page LibKey names for this work, when it names one;
// papio opens it and never submits it (ADR-0017).
func (s *Service) deliveryFormURL(ctx context.Context, row *job.Row, dd *config.DocumentDelivery) string {
	if dd.Kind == "libkey" {
		if route := s.lookUpLibKey(ctx, row).DeliveryRoute; route != nil {
			return route.URL
		}
	}
	return dd.BaseURL
}
