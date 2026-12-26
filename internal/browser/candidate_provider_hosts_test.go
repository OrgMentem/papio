// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"slices"
	"testing"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/resolvers/libkey"
)

func TestCandidateOfferKeepsRouteAndResolverHosts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		routeHost string
	}{
		{"EZproxy", "login.proxy.example.edu"},
		{"LibKey", "libkey.io"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
				cfg.Browser.EZproxyPrefix = "https://login.proxy.example.edu/login?url="
				cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 42
				cfg.Browser.LibKeyAPIKey = "synthetic-key"
			})
			runSync(t, b, materializationHello(t))
			var id string
			if tc.name == "LibKey" {
				b.svc.LibKey = &fakeLibKeyRoutes{ok: true, lookup: libkey.Lookup{Outcome: libkey.OutcomeResolved,
					Resolution: libkey.InstitutionResolution{
						FullTextRoute: &libkey.BrowserRoute{URL: "https://libkey.io/libraries/42/articles/1/full-text-file"},
					}}}
				id = parkInstitutional(t, jobs, "candidate-libkey", handoffWork(), "")
				if _, err := jobs.OpenHumanAction(t.Context(), id, handoffActionKind, job.LibKeyHandoffDetail, job.HandoffAccess(job.LibKeyHandoffDetail)); err != nil {
					t.Fatal(err)
				}
			} else {
				id, _ = parkPublisherFirst(t, jobs, "candidate-ezproxy")
			}
			if queued, live, err := b.FocusHandoffs(t.Context(), []string{id}); err != nil || !live || queued != 1 {
				t.Fatalf("focus: queued=%d live=%v err=%v", queued, live, err)
			}
			msgs, _ := runSync(t, b)
			msg := firstOfType(msgs, protocol.MsgInstitutionalCandidateOffer)
			if msg == nil || msg.JobID != id {
				t.Fatalf("no candidate for %s: %v", id, msgs)
			}
			hosts := msg.Payload.(*protocol.InstitutionalCandidateOfferPayload).ProviderHosts
			if want := []string{tc.routeHost, "openurl.example.edu"}; !slices.Equal(hosts, want) {
				t.Fatalf("candidate provider hosts = %v, want %v", hosts, want)
			}
		})
	}
}
