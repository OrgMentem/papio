// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"testing"

	"papio/internal/accessgap"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/resolver"
	"papio/internal/work"
)

type venueResolver struct {
	name  string
	venue work.Venue
}

func (r venueResolver) Name() string { return r.name }
func (r venueResolver) Resolve(ctx context.Context, _ work.Work) ([]resolver.Candidate, error) {
	resolver.ReportVenue(ctx, r.venue)
	return nil, nil
}

// A paywalled work yields no candidate, and its journal must still reach the
// access-gap report without entering the work's identity.
func TestResolveRecordsJournalForAccessGaps(t *testing.T) {
	svc, jobs := newTestService(t)
	ctx := context.Background()
	want := work.Venue{Container: "Journal of Tests", ISSN: "0317-8471"}
	svc.Resolvers = []ResolverEntry{
		{Adapter: venueResolver{"one", work.Venue{Container: "J. Tests"}}, Policy: config.Source{Enabled: true}},
		{Adapter: venueResolver{"two", want}, Policy: config.Source{Enabled: true}},
		{Adapter: venueResolver{"three", work.Venue{Container: "Tests"}}, Policy: config.Source{Enabled: true}},
	}
	created, err := jobs.CreateRequestForWork(ctx, "wr_venue", work.Work{DOI: "10.1000/paywalled", Title: "A Paper", Year: 2001}, "", "",
		job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any"}, nil, job.Attribution{Principal: "test"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, created.JobID, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, created.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.resolve(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := svc.exhaustedCandidates(ctx, row, job.StateResolving, "no_legal_candidates", job.TerminalReasonNoLegalCandidates, ""); err != nil {
		t.Fatal(err)
	}
	gaps, err := accessgap.Works(ctx, jobs.S, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 1 || gaps[0].Venue != want || gaps[0].Evidence != accessgap.NotAsked {
		t.Fatalf("gaps = %+v, want one library_not_asked gap in %+v", gaps, want)
	}
	if row, err = jobs.Get(ctx, created.JobID); err != nil || row.Work.Container != "" {
		t.Fatalf("job work = %+v, %v; the journal must stay out of the work identity", row, err)
	}
}
