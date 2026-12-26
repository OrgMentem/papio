// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/resolvers/libkey"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

type refreshRoutes struct {
	lookup   libkey.Lookup
	onLookup func()
}

func (r *refreshRoutes) Cached(string, work.Work) (libkey.Lookup, bool) {
	return r.lookup, r.lookup.Outcome == libkey.OutcomeResolved
}

func (r *refreshRoutes) Resolve(context.Context, string, work.Work) libkey.Lookup {
	if r.onLookup != nil {
		r.onLookup()
	}
	r.lookup = libkey.Lookup{Outcome: libkey.OutcomeResolved, Resolution: libkey.InstitutionResolution{
		LandingRoute: &libkey.BrowserRoute{URL: "https://libkey.io/libraries/42/articles/1/content-location"},
	}}
	return r.lookup
}

func TestActionRouteRefreshBindsOnlyTheCurrentHandoff(t *testing.T) {
	ctx := t.Context()
	cfg := config.Default()
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 42
	cfg.Browser.LibKeyAPIKey = "fixture-key"
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	routes := &refreshRoutes{}
	system.App.LibKey = routes
	jobs := system.Jobs
	id, err := jobs.CreateRequest(ctx, "wr_route_refresh", work.Work{DOI: "10.1000/refresh"}, "", "", job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any"}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, "openurl_handoff", app.InstitutionalOpenURLHandoffDetail, nil, job.Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	current := func() job.HumanAction {
		t.Helper()
		actions, err := jobs.ListOpenHumanActionsForJobs(ctx, []string{id})
		if err != nil || len(actions) != 1 {
			t.Fatalf("actions=%+v err=%v", actions, err)
		}
		return actions[0]
	}
	router := Router(system)
	action := current()
	params := map[string]any{"job_id": id, "action_id": action.ID, "revision": action.Revision, "refresh": false}
	var result ActionRouteResult
	if rpcErr := callMethod(t, router, "actions.route_v1", params, &result); rpcErr != nil || !strings.HasPrefix(result.URL, cfg.Browser.OpenURLBase+"?") || current() != action {
		t.Fatalf("preview=%+v err=%v", result, rpcErr)
	}
	params["refresh"] = true
	if rpcErr := callMethod(t, router, "actions.route_v1", params, &result); rpcErr != nil || result.URL != "https://libkey.io/libraries/42/articles/1/content-location" {
		t.Fatalf("refresh=%+v err=%v", result, rpcErr)
	}
	bound := current()
	if bound.Detail != job.LibKeyLandingDetail || bound.RequiresAuth || bound.Revision <= action.Revision {
		t.Fatalf("refreshed action=%+v", bound)
	}
	params["revision"] = bound.Revision
	routes.lookup = libkey.Lookup{}
	routes.onLookup = func() {
		if changed, err := jobs.AdvanceLibKey(ctx, bound, job.OpenURLFallbackDetail, "no_entitlement"); err != nil || !changed {
			t.Fatalf("fallback=%t err=%v", changed, err)
		}
	}
	if rpcErr := callMethod(t, router, "actions.route_v1", params, nil); rpcErr == nil || rpcErr.Code != "conflict" || current().Detail != job.OpenURLFallbackDetail {
		t.Fatalf("stale refresh=%v action=%+v", rpcErr, current())
	}
}
