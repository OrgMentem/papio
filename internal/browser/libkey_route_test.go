// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/resolvers/libkey"
	"papio/internal/work"
)

type fakeLibKeyRoutes struct {
	lookup libkey.Lookup
	ok     bool
}

func (f *fakeLibKeyRoutes) Cached(string, work.Work) (libkey.Lookup, bool) { return f.lookup, f.ok }

func (f *fakeLibKeyRoutes) Resolve(context.Context, string, work.Work) libkey.Lookup {
	panic("browser route selection must not call Third Iron")
}

func TestLibKeyObservedLoginAndLegacyDelivery(t *testing.T) {
	ctx := context.Background()
	b, jobs, cfg, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
		cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeLink, 42
	})
	id := park(t, jobs, "wr_libkey_gate", handoffWork())
	if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, job.LibKeyHandoffDetail, job.HandoffAccess(job.LibKeyHandoffDetail)); err != nil {
		t.Fatal(err)
	}
	msgs, _ := runSync(t, b, hello())
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	if offer == nil || !strings.HasPrefix(offer.Payload.(*protocol.JobOfferPayload).OpenURL, "https://libkey.io/libraries/42/") {
		t.Fatalf("expected a LibKey offer: %+v", offer)
	}
	if err := b.outcome(ctx, id, "login-required", &protocol.ProviderOutcomePayload{Outcome: "human_auth_required"}); err != nil {
		t.Fatal(err)
	}
	action, err := b.openHandoffForJob(ctx, id)
	if err != nil || action == nil || !action.RequiresAuth || action.BlockedBy != "paywall" {
		t.Fatalf("observed sign-in: %+v, %v", action, err)
	}
	writeFixturePDF(t, filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf"))
	runSync(t, b, inFrame(t, protocol.MsgDownloadComplete, id,
		map[string]any{"download_id": 11, "filename": "paper.pdf", "size_bytes": 533}))
	runSync(t, b, inFrame(t, protocol.MsgDeliveryContext, id,
		map[string]any{"download_id": 11, "route": "oa", "session_evidence": "none", "page_host": "provider.example.edu"}))
	row, err := jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := jobs.GetCandidate(ctx, row.SelectedCandidateID)
	if err != nil || candidate == nil || candidate.BrowserRoute != "resolver" || candidate.AccessBasis != "manual" {
		t.Fatalf("library copy with no evidence must not claim OA: %+v, %v", candidate, err)
	}
}

func TestOfferOpensTheCachedLibKeyRoute(t *testing.T) {
	b, _, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
		cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 1234
		cfg.Browser.LibKeyAPIKey = "synthetic-key"
	})
	const direct = "https://libkey.io/libraries/1234/articles/987/full-text-file"
	const openURL = "https://openurl.example.edu/resolve"
	routes := &fakeLibKeyRoutes{ok: true, lookup: libkey.Lookup{Outcome: libkey.OutcomeResolved,
		Resolution: libkey.InstitutionResolution{FullTextRoute: &libkey.BrowserRoute{URL: direct}}}}
	b.svc = &app.Service{Config: b.cfg, LibKey: routes}
	row := job.Row{ID: "job-libkey-api", Work: handoffWork()}
	action := job.HumanAction{Kind: handoffActionKind, Detail: job.LibKeyHandoffDetail}
	offer := func(row job.Row) *protocol.JobOfferPayload {
		t.Helper()
		raw, err := b.offer(row, action, config.ModeDelegated)
		if err != nil {
			t.Fatal(err)
		}
		message, err := protocol.DecodeBrowserMessage(raw)
		if err != nil {
			t.Fatal(err)
		}
		return message.Payload.(*protocol.JobOfferPayload)
	}

	domain := actionSafetyDomain(b.cfg, row, action)
	got := offer(row)
	if got.OpenURL != direct || got.RequiresAuth {
		t.Fatalf("offer = %+v, want the direct route without a speculative sign-in gate", got)
	}
	// The extension finds the institution from the resolver host.
	if !slices.Equal(got.ProviderHosts[:2], []string{"libkey.io", "openurl.example.edu"}) {
		t.Fatalf("provider hosts = %v", got.ProviderHosts)
	}
	if target, ok := b.resolveHumanActionURL(action, row); !ok || target != direct {
		t.Fatalf("a person's open = %q, want the same page as the offer", target)
	}

	denied := row
	denied.Policy.SourcesDeny = []string{config.SourceLibKey}
	if got := offer(denied); !strings.HasPrefix(got.OpenURL, openURL) {
		t.Fatalf("a job that denies libkey was offered %q", got.OpenURL)
	}

	// After a restart the answer is gone and the OpenURL takes over.
	routes.ok = false
	if got := offer(row); !strings.HasPrefix(got.OpenURL, openURL) {
		t.Fatalf("offer without an answer = %q, want the OpenURL", got.OpenURL)
	}
	if after := actionSafetyDomain(b.cfg, row, action); after != domain {
		t.Fatalf("safety domain moved from %q to %q with the cache", domain, after)
	}

	// Handoffs that name their own page are not institutional routes.
	routes.ok = true
	oa := job.HumanAction{Kind: handoffActionKind, Detail: app.OABrowserHandoffActionDetail("https://doi.org/10.1002/example.42")}
	if target := b.handoffURL(row, oa); target != "https://doi.org/10.1002/example.42" {
		t.Fatalf("open-access handoff = %q", target)
	}
}
