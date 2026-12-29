// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

func TestBlockedLinkFallback(t *testing.T) {
	for _, tc := range []string{"missing", "lost", "assisted", "held", "unknown_completion", "requeued", "cancelled", "no resolver"} {
		t.Run(tc, func(t *testing.T) {
			b, jobs, cfg, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(cfg *config.Config) {
				cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeLink, 42
			})
			ctx := t.Context()
			id := park(t, jobs, "wr_link", handoffWork())
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, job.LibKeyHandoffDetail, job.HandoffAccess(job.LibKeyHandoffDetail)); err != nil {
				t.Fatal(err)
			}
			msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.HandoffPermissionYieldFeature))
			link := firstOfType(msgs, protocol.MsgJobOffer)
			if link == nil || !strings.HasPrefix(link.Payload.(*protocol.JobOfferPayload).OpenURL, "https://libkey.io/") {
				t.Fatal("missing initial link")
			}
			code := "provider_permission_missing"
			switch tc {
			case "lost":
				code = "provider_permission_lost"
			case "assisted":
				b.cfg.AccessMode = config.ModeAssisted
			case "no resolver":
				b.cfg.Browser.OpenURLBase = ""
			case "cancelled":
				runSync(t, b, inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": "cancelled"}))
			case "requeued":
				if err := jobs.RecordNoEntitlementRequeue(ctx, id, "no_entitlement"); err != nil {
					t.Fatal(err)
				}
			case "held", "unknown_completion":
				if _, err := jobs.S.DB().ExecContext(ctx, `INSERT INTO effect_permits
					(id,job_id,job_attempt_revision,browser_holder_generation,safety_domain_id,effect_kind,drive_attempt_id,ordinal,strategy,revision,status,created_at,updated_at)
					VALUES ('test',?,1,1,'domain','generic_drive','attempt',1,'generic','1',?,datetime('now'),datetime('now'))`, id, tc); err != nil {
					t.Fatal(err)
				}
			}
			frame := inFrame(t, protocol.MsgError, id, map[string]any{"code": code, "message": "blocked"})
			if tc == "missing" {
				// A current worker parks first and sends the diagnostic later.
				runSync(t, b, permissionYield(t, link))
			}
			msgs, _ = runSync(t, b, frame)
			runSync(t, b, frame, permissionYield(t, link))
			if (tc == "missing" || tc == "lost" || tc == "held" || tc == "unknown_completion") && b.permissionOffers[id].yielded {
				t.Fatal("late link yield released a replacement offer or an open effect")
			}
			if tc != "missing" && tc != "lost" {
				if countEvents(t, jobs, id, "job.retry_requested") != 0 {
					t.Fatal("blocked attempt changed route")
				}
				return
			}
			if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.Payload.(*protocol.JobOfferPayload).OpenURL != app.OpenURL(cfg.Browser.OpenURLBase, handoffWork()) {
				t.Fatalf("expected same-profile OpenURL, got %+v", offer)
			}
			if countEvents(t, jobs, id, "job.retry_requested") != 1 || openHandoffAction(t, jobs, id).Detail != job.OpenURLFallbackDetail {
				t.Fatal("expected exactly one OpenURL fallback")
			}
		})
	}
}

func TestBlockedOAFallback(t *testing.T) {
	for _, tc := range []string{"ui_changed", "wrong_work", "security", "native_viewer_download_required", "assisted", "no resolver"} {
		t.Run(tc, func(t *testing.T) {
			b, jobs, cfg, _ := newBridge(t)
			id := park(t, jobs, "wr_oa_drift", handoffWork())
			detail := app.OABrowserHandoffActionDetail("https://epm.sagepub.com/content/1/full.pdf")
			if _, err := jobs.OpenHumanAction(t.Context(), id, handoffActionKind, detail, job.Access(false, "")); err != nil {
				t.Fatal(err)
			}
			runSync(t, b, hello())
			outcome := "ui_changed"
			switch tc {
			case "assisted":
				b.cfg.AccessMode = config.ModeAssisted
			case "no resolver":
				b.cfg.Browser.OpenURLBase = ""
			case "native_viewer_download_required":
				b.arbitration.holderSession().Features = append(b.arbitration.holderSession().Features, nativeViewerDownloadFeature)
				outcome = tc
			case "wrong_work":
				outcome = tc
			}
			frame := inFrame(t, protocol.MsgProviderOutcome, id, map[string]any{"outcome": outcome, "detail": tc, "host": "journals.sagepub.com", "adapter_id": "sage", "adapter_version": "0.4.0"})
			msgs, _ := runSync(t, b, frame)
			if tc != "ui_changed" && tc != "wrong_work" {
				if a, err := b.openHandoffForJob(t.Context(), id); err != nil || a == nil || a.Kind != "manual_download" {
					t.Fatalf("expected manual option, got %+v %v", a, err)
				}
				return
			}
			runSync(t, b, frame)
			if offer := firstOfType(msgs, protocol.MsgJobOffer); offer == nil || offer.Payload.(*protocol.JobOfferPayload).OpenURL != app.OpenURL(cfg.Browser.OpenURLBase, handoffWork()) {
				t.Fatalf("expected library offer, got %+v", offer)
			}
			if openHandoffAction(t, jobs, id).Detail != app.InstitutionalOpenURLHandoffDetail || countEvents(t, jobs, id, "browser.oa_handoff_fallback") != 1 {
				t.Fatal("duplicate outcome consumed the library route")
			}
		})
	}
}
