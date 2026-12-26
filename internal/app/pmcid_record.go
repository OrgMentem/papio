// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"slices"
	"strings"

	"papio/internal/resolver"
	"papio/internal/work"
)

// PMCIDLookup is PMIDLookup for a PubMed Central article id: matched means the
// record echoed the requested PMCID.
type PMCIDLookup interface {
	LookupPMCID(ctx context.Context, pmcid string) (work.Work, bool, error)
}

// confirmsPMCID reports that one source record carries the work's PMCID
// together with a DOI or PMID the work holds, which is what lets the PMCID
// name this job to a later request (job.IdentifierNamesWork).
func confirmsPMCID(w work.Work, candidates []resolver.Candidate) bool {
	return w.PMCID != "" && slices.ContainsFunc(candidates, func(c resolver.Candidate) bool {
		record := c.ResolvedWork
		return c.Authority == resolver.AuthorityExactEcho && record.PMCID == w.PMCID &&
			((w.DOI != "" && strings.EqualFold(record.DOI, w.DOI)) || (w.PMID != "" && record.PMID == w.PMID))
	})
}

// recordLookup is one identifier-keyed bibliographic record lookup.
type recordLookup struct {
	// source binds the lookup to an adapter, or returns nil when the adapter
	// cannot answer for this identifier kind.
	source func(resolver.Resolver) func(context.Context) (work.Work, bool, error)
	// echoes reports whether a record names the queried identifier.
	echoes func(work.Work) bool
}

// recordLookupFor picks the identifier whose own record can lend a work
// without a DOI its canonical identity. PMID wins, so works that carried one
// before PMCID existed are looked up exactly as they were.
func recordLookupFor(w work.Work) (recordLookup, bool) {
	if pmid, err := work.NormalizePMID(w.PMID); err == nil {
		return recordLookup{
			source: func(adapter resolver.Resolver) func(context.Context) (work.Work, bool, error) {
				lookup, ok := adapter.(PMIDLookup)
				if !ok {
					return nil
				}
				return func(ctx context.Context) (work.Work, bool, error) { return lookup.LookupPMID(ctx, pmid) }
			},
			echoes: func(record work.Work) bool { return record.PMID == pmid },
		}, true
	}
	if pmcid, err := work.NormalizePMCID(w.PMCID); err == nil {
		return recordLookup{
			source: func(adapter resolver.Resolver) func(context.Context) (work.Work, bool, error) {
				lookup, ok := adapter.(PMCIDLookup)
				if !ok {
					return nil
				}
				return func(ctx context.Context) (work.Work, bool, error) { return lookup.LookupPMCID(ctx, pmcid) }
			},
			echoes: func(record work.Work) bool { return record.PMCID == pmcid },
		}, true
	}
	return recordLookup{}, false
}
