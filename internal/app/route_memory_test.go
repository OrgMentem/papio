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
	routeMemoryPlainOpenURL = "https://plain-openurl.example.edu/resolve"
)

func routeMemoryService(t *testing.T) (*Service, *job.Store) {
	t.Helper()
	svc, jobs := newTestService(t)
	svc.Config.AccessMode = config.ModeDelegated
	svc.Config.Browser.Resolvers = map[string]config.Institution{
		"example": {OpenURLBase: routeMemoryOpenURL, OpenAthensDomain: "example.edu"},
		"other":   {OpenURLBase: routeMemoryOtherOpenURL, OpenAthensDomain: "example.edu"},
		"plain":   {OpenURLBase: routeMemoryPlainOpenURL},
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

// teachLibraryFirst runs one job through a publisher refusal and a validated
// library PDF, which is what route memory learns from.
func teachLibraryFirst(t *testing.T, svc *Service, jobs *job.Store, doi string) {
	t.Helper()
	ctx := context.Background()
	row := exhaustRouteMemoryJob(t, svc, jobs, "wr_route_memory_teacher", "example", "", &protocol.Identifiers{DOI: doi})
	if detail, _, _ := firstRouteOf(t, jobs, row.ID); detail != job.PublisherFirstHandoffDetail {
		t.Fatalf("teacher first route = %q, want publisher first", detail)
	}
	if fell, err := jobs.FallBackFromPublisherFirstHandoff(ctx, row.ID, InstitutionalOpenURLHandoffDetail, "no_entitlement"); err != nil || !fell {
		t.Fatalf("teacher fallback=%v err=%v", fell, err)
	}
	if err := jobs.UpsertArtifact(ctx, job.Artifact{SHA256: "sha-route-memory-teacher", SizeBytes: 1, MIME: "application/pdf", IdentityResult: "pass", Path: "/artifacts/teacher"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]string{{job.StateAwaitingHuman, job.StateFetching}, {job.StateFetching, job.StateValidating}} {
		if err := jobs.Transition(ctx, row.ID, step[0], step[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := jobs.Transition(ctx, row.ID, job.StateValidating, job.StateReady, nil, job.WithArtifact("sha-route-memory-teacher")); err != nil {
		t.Fatal(err)
	}
}

func TestRouteMemoryPutsTheLibraryFirstOnlyForItsProfileAndPrefix(t *testing.T) {
	svc, jobs := routeMemoryService(t)
	teachLibraryFirst(t, svc, jobs, "10.1016/j.teacher.2026.01")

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
		{"profile without an OpenAthens domain", "plain", "", &protocol.Identifiers{DOI: "10.1176/appi.ajp.2026.1"}, false, true},
		{"no DOI keeps the resolver", "example", "", &protocol.Identifiers{PMID: "31234567"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := exhaustRouteMemoryJob(t, svc, jobs, fmt.Sprintf("wr_route_memory_%d", i), tc.resolver, tc.mode, tc.ids)
			detail, publisherFirst, libraryFirst := firstRouteOf(t, jobs, row.ID)
			switch {
			case tc.wantLibraryFirst:
				if detail != InstitutionalOpenURLHandoffDetail || libraryFirst != 1 || publisherFirst != 0 {
					t.Fatalf("first route = %q, publisher-first=%d library-first=%d; want the library first", detail, publisherFirst, libraryFirst)
				}
			case tc.wantPublisherFirst:
				if detail != job.PublisherFirstHandoffDetail || publisherFirst != 1 || libraryFirst != 0 {
					t.Fatalf("first route = %q, publisher-first=%d library-first=%d; want publisher first as before", detail, publisherFirst, libraryFirst)
				}
			default:
				if detail != InstitutionalOpenURLHandoffDetail || publisherFirst != 0 || libraryFirst != 0 {
					t.Fatalf("first route = %q, publisher-first=%d library-first=%d; want the resolver as before", detail, publisherFirst, libraryFirst)
				}
			}
		})
	}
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
			teachLibraryFirst(t, svc, jobs, "10.1016/j.teacher.2026.05")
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
