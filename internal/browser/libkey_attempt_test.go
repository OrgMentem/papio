// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/resolvers/libkey"
)

const attemptLanding = "https://libkey.io/libraries/42/articles/1/content-location"

func parkLibKeyAttempt(t *testing.T, detail string) (*Bridge, *fakeLibKeyRoutes, *job.Row) {
	t.Helper()
	b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
		cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 42
		cfg.Browser.LibKeyAPIKey = "fixture-key"
	})
	routes := &fakeLibKeyRoutes{lookup: libkey.Lookup{Outcome: libkey.OutcomeResolved,
		Resolution: libkey.InstitutionResolution{
			LandingRoute:  &libkey.BrowserRoute{URL: attemptLanding},
			ResolverRoute: &libkey.BrowserRoute{URL: "https://openurl.example.edu/catalogue"},
		}}}
	b.svc.LibKey = routes
	id := parkInstitutional(t, jobs, "wr_libkey_attempt", handoffWork(), "")
	if _, err := jobs.OpenHumanAction(t.Context(), id, handoffActionKind, detail, job.HandoffAccess(detail)); err != nil {
		t.Fatal(err)
	}
	row, err := jobs.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b, routes, row
}

func TestLibKeyRefusalFollowsOfferedRoute(t *testing.T) {
	for _, tc := range []struct {
		name, stored, offered, target, next string
		hot                               bool
	}{
		{"maintenance warmed OpenURL", app.InstitutionalOpenURLHandoffDetail, job.LibKeyLandingDetail, attemptLanding, job.LibKeyResolverDetail, true},
		{"refresh lost full text", job.LibKeyHandoffDetail, job.LibKeyLandingDetail, attemptLanding, job.LibKeyResolverDetail, true},
		{"restart lost lookup", job.LibKeyHandoffDetail, app.InstitutionalOpenURLHandoffDetail, "https://openurl.example.edu/resolve?", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, routes, row := parkLibKeyAttempt(t, tc.stored)
			routes.ok = tc.hot
			action := openHandoffAction(t, b.jobs, row.ID)
			raw, err := b.offer(*row, action, config.ModeDelegated)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := protocol.DecodeBrowserMessage(raw)
			if err != nil {
				t.Fatal(err)
			}
			offer := msg.Payload.(*protocol.JobOfferPayload)
			bound := openHandoffAction(t, b.jobs, row.ID)
			if !strings.HasPrefix(offer.OpenURL, tc.target) || offer.RequiresAuth == tc.hot || bound.Detail != tc.offered || bound.RequiresAuth != offer.RequiresAuth {
				t.Fatalf("offer=%+v action=%+v", offer, bound)
			}
			// A lookup after the cold offer cannot turn its refusal into a
			// LibKey refusal or send the same OpenURL twice.
			routes.ok = true
			changed, err := b.fallbackLibraryFirstHandoff(t.Context(), row.ID, "no_entitlement")
			if err != nil || changed != (tc.next != "") {
				t.Fatalf("fallback=%t err=%v", changed, err)
			}
			if next := openHandoffAction(t, b.jobs, row.ID); changed && next.Detail != tc.next {
				t.Fatalf("next route = %+v", next)
			}
		})
	}
}

func TestLibKeyResolverDoesNotRepeatOpenURL(t *testing.T) {
	b, routes, row := parkLibKeyAttempt(t, job.LibKeyLandingDetail)
	routes.ok = true
	routes.lookup.Resolution.ResolverRoute.URL = app.OpenURL(b.cfg.Browser.OpenURLBase, row.Work)
	changed, err := b.fallbackLibraryFirstHandoff(t.Context(), row.ID, "no_entitlement")
	if err != nil || !changed {
		t.Fatalf("fallback=%t err=%v", changed, err)
	}
	if next := openHandoffAction(t, b.jobs, row.ID); next.Detail != job.OpenURLFallbackDetail || !next.RequiresAuth {
		t.Fatalf("expected one final OpenURL attempt, got %+v", next)
	}
}

func TestLibKeyCacheExpiresBetweenCandidateAndRoute(t *testing.T) {
	b, routes, row := parkLibKeyAttempt(t, app.InstitutionalOpenURLHandoffDetail)
	routes.ok = true
	s := &sharedSignInScene{b: b, jobs: b.jobs, offers: map[string]string{}}
	s.collect(runSync(t, b, materializationHello(t)))
	if queued, live, err := b.FocusHandoffs(t.Context(), []string{row.ID}); err != nil || !live || queued != 1 {
		t.Fatalf("focus: queued=%d live=%v err=%v", queued, live, err)
	}
	candidate := s.candidate(t, row.ID)
	if action := openHandoffAction(t, b.jobs, row.ID); action.Detail != job.LibKeyLandingDetail || action.RequiresAuth {
		t.Fatalf("candidate = %+v", action)
	}
	paper, outcome := s.bind(t, row.ID, candidate, 12)
	if outcome != "bound" {
		t.Fatalf("bind = %+v", paper.bind)
	}
	routes.ok = false
	route := s.route(t, paper)
	action := openHandoffAction(t, b.jobs, row.ID)
	if route.Outcome != "issued" || !strings.HasPrefix(route.URL, "https://openurl.example.edu/resolve?") || !action.RequiresAuth || action.Detail != app.InstitutionalOpenURLHandoffDetail {
		t.Fatalf("route=%+v action=%+v", route, action)
	}
}
