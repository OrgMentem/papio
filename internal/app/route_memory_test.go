// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"context"
	"fmt"
	"testing"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

const (
	routeMemoryOpenURL      = "https://openurl.example.edu/resolve"
	routeMemoryOtherOpenURL = "https://other-openurl.example.edu/resolve"
)

func routeMemoryService(t *testing.T) (*Service, *job.Store) {
	t.Helper()
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = config.ModeDelegated
	svc.Config.Browser.Resolvers = map[string]config.Institution{
		"example": {OpenURLBase: routeMemoryOpenURL, OpenAthensDomain: "example.edu"},
		"other":   {OpenURLBase: routeMemoryOtherOpenURL, OpenAthensDomain: "example.edu"},
	}
	return svc, jobs
}

// exhaustRouteMemoryJob submits a work and runs the exhaustion boundary that
// chooses its first institutional route.
func exhaustRouteMemoryJob(t *testing.T, svc *Service, jobs *job.Store, requestID, resolver, mode string, ids *protocol.Identifiers) *job.Row {
	t.Helper()
	ctx := context.Background()
	id, err := svc.Submit(ctx, protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: requestID,
		Identifiers: ids, DesiredVersion: "any", Resolver: resolver, AccessModeOverride: mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.exhaustedCandidates(ctx, row, job.StateResolving, "no_legal_candidates", "no legal candidates", ""); err != nil {
		t.Fatal(err)
	}
	return row
}

func firstRouteOf(t *testing.T, jobs *job.Store, jobID string) (detail string, publisherFirst, libraryFirst int) {
	t.Helper()
	actions := handoffActionsForJob(t, jobs, jobID)
	if len(actions) != 1 {
		t.Fatalf("handoff actions = %+v, want one", actions)
	}
	events, err := jobs.Events(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		switch event["kind"] {
		case job.PublisherFirstEventKind:
			publisherFirst++
		case job.LibraryFirstEventKind:
			libraryFirst++
		}
	}
	return actions[0].Detail, publisherFirst, libraryFirst
}

// teachLibraryFirst teaches route memory the library-first order for doi's
// registrant prefix, which takes two distinct works.
func teachLibraryFirst(t *testing.T, svc *Service, jobs *job.Store, requestID, doi string) {
	t.Helper()
	deliverAfterRefusal(t, svc, jobs, requestID, doi)
	deliverAfterRefusal(t, svc, jobs, requestID+"_second", doi+".second")
}

// deliverAfterRefusal runs one job through a publisher refusal and a library
// PDF that the browser delivered and validation accepted, which is what
// route memory learns from.
func deliverAfterRefusal(t *testing.T, svc *Service, jobs *job.Store, requestID, doi string) {
	t.Helper()
	ctx := context.Background()
	row := exhaustRouteMemoryJob(t, svc, jobs, requestID, "example", "", &protocol.Identifiers{DOI: doi})
	if detail, _, _ := firstRouteOf(t, jobs, row.ID); detail != job.PublisherFirstHandoffDetail {
		t.Fatalf("teacher first route = %q, want publisher first", detail)
	}
	if fell, err := jobs.FallBackFromPublisherFirstHandoff(ctx, row.ID, InstitutionalOpenURLHandoffDetail, "no_entitlement"); err != nil || !fell {
		t.Fatalf("teacher fallback=%v err=%v", fell, err)
	}
	sha := "sha-" + requestID
	if err := jobs.UpsertArtifact(ctx, job.Artifact{SHA256: sha, SizeBytes: 1, MIME: "application/pdf", IdentityResult: "pass", Path: "/artifacts/" + sha}); err != nil {
		t.Fatal(err)
	}
	key := "browser-adopt:sha256:" + sha
	if _, err := jobs.InsertCandidates(ctx, row.ID, []job.Candidate{{
		JobID: row.ID, Source: "browser", URLRedacted: "browser://adopted-download", URLKey: key, Version: "unknown",
		AccessBasis: "manual", ReuseLicense: "unknown", ExpectedMIME: "application/pdf", Direct: true, IdentityConfidence: 0.5,
	}}); err != nil {
		t.Fatal(err)
	}
	candidate, err := jobs.CandidateIDByKey(ctx, row.ID, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, row.ID, job.StateAwaitingHuman, job.StateFetching, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, row.ID, job.StateFetching, job.StateValidating, nil, job.WithCandidate(candidate)); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, row.ID, job.StateValidating, job.StateReady, nil, job.WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
}

func assertFirstRoute(t *testing.T, jobs *job.Store, jobID string, wantLibraryFirst, wantPublisherFirst bool) {
	t.Helper()
	detail, publisherFirst, libraryFirst := firstRouteOf(t, jobs, jobID)
	switch {
	case wantLibraryFirst:
		if detail != InstitutionalOpenURLHandoffDetail || libraryFirst != 1 || publisherFirst != 0 {
			t.Fatalf("first route = %q, publisher-first=%d library-first=%d; want the library first", detail, publisherFirst, libraryFirst)
		}
	case wantPublisherFirst:
		if detail != job.PublisherFirstHandoffDetail || publisherFirst != 1 || libraryFirst != 0 {
			t.Fatalf("first route = %q, publisher-first=%d library-first=%d; want publisher first as before", detail, publisherFirst, libraryFirst)
		}
	default:
		if detail != InstitutionalOpenURLHandoffDetail || publisherFirst != 0 || libraryFirst != 0 {
			t.Fatalf("first route = %q, publisher-first=%d library-first=%d; want the resolver as before", detail, publisherFirst, libraryFirst)
		}
	}
}

func TestRouteMemoryPutsTheLibraryFirstOnlyForItsProfileAndPrefix(t *testing.T) {
	svc, jobs := routeMemoryService(t)
	teachLibraryFirst(t, svc, jobs, "wr_route_memory_teacher", "10.1016/j.teacher.2026.01")

	for i, tc := range []struct {
		name, resolver, mode string
		ids                  *protocol.Identifiers
		wantLibraryFirst     bool
		wantPublisherFirst   bool
	}{
		{"same profile and prefix", "example", "", &protocol.Identifiers{DOI: "10.1016/j.student.2026.02"}, true, false},
		{"same profile, another prefix", "example", "", &protocol.Identifiers{DOI: "10.1080/0144929x.2026.1"}, false, true},
		{"another profile, same prefix", "other", "", &protocol.Identifiers{DOI: "10.1016/j.other.2026.03"}, false, true},
		{"assisted job keeps publisher first", "example", config.ModeAssisted, &protocol.Identifiers{DOI: "10.1016/j.assisted.2026.04"}, false, true},
		{"no DOI keeps the resolver", "example", "", &protocol.Identifiers{PMID: "31234567"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := exhaustRouteMemoryJob(t, svc, jobs, fmt.Sprintf("wr_route_memory_%d", i), tc.resolver, tc.mode, tc.ids)
			assertFirstRoute(t, jobs, row.ID, tc.wantLibraryFirst, tc.wantPublisherFirst)
		})
	}
}

// A new request for a work that the publisher just refused starts at the
// library. The publisher keeps its turn, because the refusal may be stale and
// the publisher may be the only route that has the paper.
func TestRecentRefusalReordersTheSameWorkAndKeepsThePublisher(t *testing.T) {
	ctx := context.Background()
	svc, jobs := routeMemoryService(t)
	const doi = "10.1016/j.refused.2026.07"
	refused := exhaustRouteMemoryJob(t, svc, jobs, "wr_route_memory_refused", "example", "", &protocol.Identifiers{DOI: doi})
	assertFirstRoute(t, jobs, refused.ID, false, true)
	if fell, err := jobs.FallBackFromPublisherFirstHandoff(ctx, refused.ID, InstitutionalOpenURLHandoffDetail, "no_entitlement"); err != nil || !fell {
		t.Fatalf("publisher refusal fallback=%v err=%v", fell, err)
	}
	if err := jobs.Cancel(ctx, refused.ID, job.TerminalReasonCancelledByUser); err != nil {
		t.Fatal(err)
	}

	sibling := exhaustRouteMemoryJob(t, svc, jobs, "wr_route_memory_sibling", "example", "", &protocol.Identifiers{DOI: "10.1016/j.sibling.2026.08"})
	assertFirstRoute(t, jobs, sibling.ID, false, true)
	again := exhaustRouteMemoryJob(t, svc, jobs, "wr_route_memory_again", "example", "", &protocol.Identifiers{DOI: doi})
	assertFirstRoute(t, jobs, again.ID, true, false)
	if fell, err := jobs.FallBackToPublisherAfterLibraryFirst(ctx, again.ID, InstitutionalOpenURLHandoffDetail, "no_entitlement"); err != nil || !fell {
		t.Fatalf("library refusal fallback=%v err=%v", fell, err)
	}
	if actions := handoffActionsForJob(t, jobs, again.ID); len(actions) == 0 || actions[len(actions)-1].Detail != job.PublisherFirstHandoffDetail {
		t.Fatalf("handoff actions = %+v, want the publisher route", actions)
	}
}

// Route memory applies only with a valid OpenAthens domain. A profile that
// learned library-first for a prefix and then lost its domain offers that
// prefix's packaged publisher route first, as before route memory.
func TestRouteMemoryNeedsTheOpenAthensDomain(t *testing.T) {
	svc, jobs := routeMemoryService(t)
	teachLibraryFirst(t, svc, jobs, "wr_route_memory_teacher_ajp", "10.1176/appi.ajp.2026.10")
	trained := exhaustRouteMemoryJob(t, svc, jobs, "wr_route_memory_trained", "example", "", &protocol.Identifiers{DOI: "10.1176/appi.ajp.2026.11"})
	assertFirstRoute(t, jobs, trained.ID, true, false)

	svc.Config.Browser.Resolvers["example"] = config.Institution{OpenURLBase: routeMemoryOpenURL}
	row := exhaustRouteMemoryJob(t, svc, jobs, "wr_route_memory_no_domain", "example", "", &protocol.Identifiers{DOI: "10.1176/appi.ajp.2026.12"})
	assertFirstRoute(t, jobs, row.ID, false, true)
}

// After both routes refuse, exhaustion ends the job no_entitlement, unless an
// open-access route is still outstanding: then that route is next.
func TestBothRoutesRefusingEndsNoEntitlementUnlessOpenAccessRemains(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, oaURL string
	}{
		{"no other route", ""},
		{"open-access route outstanding", "https://repository.example.org/paper.pdf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, jobs := routeMemoryService(t)
			teachLibraryFirst(t, svc, jobs, "wr_route_memory_teacher", "10.1016/j.teacher.2026.05")
			row := exhaustRouteMemoryJob(t, svc, jobs, "wr_route_memory_both", "example", "", &protocol.Identifiers{DOI: "10.1016/j.both.2026.06"})
			if fell, err := jobs.FallBackToPublisherAfterLibraryFirst(ctx, row.ID, InstitutionalOpenURLHandoffDetail, "no_entitlement"); err != nil || !fell {
				t.Fatalf("library refusal fallback=%v err=%v", fell, err)
			}
			// The publisher refuses too; the bridge records the proven-empty
			// route and sends the job back to rediscovery.
			if fell, err := jobs.FallBackFromPublisherFirstHandoff(ctx, row.ID, InstitutionalOpenURLHandoffDetail, "no_entitlement"); err != nil || fell {
				t.Fatalf("publisher refusal reopened the library route=%v err=%v", fell, err)
			}
			if err := jobs.RecordNoEntitlementRequeue(ctx, row.ID, "no_entitlement"); err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.S.DB().ExecContext(ctx, `UPDATE human_actions SET status='resolved' WHERE job_id=?`, row.ID); err != nil {
				t.Fatal(err)
			}
			if err := jobs.Transition(ctx, row.ID, job.StateAwaitingHuman, job.StateResolving, nil); err != nil {
				t.Fatal(err)
			}
			if err := svc.exhaustedCandidates(ctx, row, job.StateResolving, "candidates_exhausted", job.TerminalReasonCandidatesExhausted, tc.oaURL); err != nil {
				t.Fatal(err)
			}
			got, err := jobs.Get(ctx, row.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.oaURL == "" {
				if got.State != job.StateUnavailable || got.TerminalReason != string(job.TerminalReasonNoEntitlement) {
					t.Fatalf("job = %s/%s, want unavailable/no_entitlement", got.State, got.TerminalReason)
				}
				return
			}
			actions := handoffActionsForJob(t, jobs, row.ID)
			if got.State != job.StateAwaitingHuman || len(actions) != 1 || actions[0].Detail != OABrowserHandoffActionDetail(tc.oaURL) {
				t.Fatalf("job = %s actions=%+v, want the open-access handoff", got.State, actions)
			}
		})
	}
}
