// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"cmp"
	"context"
	"log"
	"slices"
	"time"

	"papio/internal/resolver"
)

// locationMemoryTTL is how long a verified location keeps its preference.
const locationMemoryTTL = 30 * 24 * time.Hour

// verifiedLocationEvidence marks a candidate that location memory preferred in
// its persisted rank evidence.
const verifiedLocationEvidence = " location=recently_verified"

// preferVerifiedLocations reorders ranked and evidence in place so that, among
// candidates resolver.Rank could only separate by its final name and key
// tie-breakers, a location that recently delivered this work goes first. It
// never moves a candidate past one with a different ranking tuple or cost, and
// it adds none: every candidate here came from an allowed source in this pass.
//
// Without a tie there is nothing to decide and the store is not read. Memory
// is only a preference, so an unreadable history keeps the default order.
func (s *Service) preferVerifiedLocations(ctx context.Context, jobID string, ranked []resolver.Candidate, evidence []string) {
	// Rank sorts by the tuple its evidence prints. Cost is compared itself
	// because the evidence rounds it.
	tied := func(i, j int) bool {
		return ranked[i].Direct && evidence[i] == evidence[j] && ranked[i].CostUSD == ranked[j].CostUSD
	}
	start := 1
	for start < len(ranked) && !tied(start-1, start) {
		start++
	}
	if start >= len(ranked) {
		return
	}
	verified, err := s.Jobs.VerifiedLocations(ctx, jobID, s.Now().Add(-locationMemoryTTL))
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("papio: reading verified locations for %s: %v", jobID, err)
		}
		return
	}
	if len(verified) == 0 {
		return
	}

	type entry struct {
		candidate resolver.Candidate
		evidence  string
		order     int
	}
	for start--; start < len(ranked); {
		end := start + 1
		for end < len(ranked) && tied(start, end) {
			end++
		}
		if end-start > 1 {
			group := make([]entry, 0, end-start)
			for i := start; i < end; i++ {
				// Stored keys are of the upgraded URL; see candidateRows.
				upgraded, _ := resolver.UpgradeHTTP(ranked[i])
				e := entry{candidate: ranked[i], evidence: evidence[i], order: slices.Index(verified, upgraded.Key())}
				if e.order < 0 {
					e.order = len(verified)
				} else {
					e.evidence += verifiedLocationEvidence
				}
				group = append(group, e)
			}
			slices.SortStableFunc(group, func(a, b entry) int { return cmp.Compare(a.order, b.order) })
			for i, e := range group {
				ranked[start+i], evidence[start+i] = e.candidate, e.evidence
			}
		}
		start = end
	}
}
