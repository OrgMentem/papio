// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

// The EZproxy offer passes the wire's own validation, shares the DOI route's
// safety domain, and falls back to the OpenURL route in a new attempt.
func TestEZproxyOfferFallsBackToOpenURL(t *testing.T) {
	const prefix = "https://ezproxy.example.edu/login?url="
	for _, outcome := range []string{"ui_changed", "no_entitlement"} {
		t.Run(outcome, func(t *testing.T) {
			b, jobs, cfg, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(c *config.Config) {
				c.Browser.EZproxyPrefix = prefix
			})
			ctx := context.Background()
			w := work.Work{DOI: "10.1002/(sici)1097<1661::aid>3.0.co;2-2", Title: "An example article", Authors: []string{"Example, A."}, Year: 1998}
			id := parkInstitutional(t, jobs, "ezproxy-first", w, "")
			if err := jobs.RecordEvent(ctx, id, job.PublisherFirstEventKind, map[string]any{"adapter_id": "wiley"}); err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.OpenHumanAction(ctx, id, handoffActionKind, job.PublisherFirstHandoffDetail, job.Access(true, "paywall")); err != nil {
				t.Fatal(err)
			}
			row, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			runSync(t, b, helloWithFeatures(t, "0.21.0", institutionalMaterializationFeature, effectPermitFeature, "provider_drive_epoch_v1"))
			first, err := b.openHandoffForJob(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := b.offer(*row, *first, config.ModeDelegated)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := protocol.DecodeBrowserMessage(raw)
			if err != nil {
				t.Fatal(err)
			}
			offer := msg.Payload.(*protocol.JobOfferPayload)
			if want := prefix + "https://doi.org/10.1002/%28sici%291097%3C1661::aid%3E3.0.co;2-2"; offer.OpenURL != want {
				t.Fatalf("offer URL = %q, want %q", offer.OpenURL, want)
			}
			if got := actionSafetyDomain(b.cfg, *row, *first); got != publisherSafetyDomain {
				t.Fatalf("safety domain = %q, want the shared DOI-route fence", got)
			}
			if err := b.outcome(ctx, id, "ezproxy-"+outcome, &protocol.ProviderOutcomePayload{Outcome: outcome}); err != nil {
				t.Fatal(err)
			}
			next, err := b.openHandoffForJob(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if next.Detail != app.InstitutionalOpenURLHandoffDetail || !strings.HasPrefix(b.handoffURL(*row, *next), cfg.Browser.OpenURLBase+"?") {
				t.Fatalf("after %s the open action = %+v, want the OpenURL route", outcome, next)
			}
			if attempt, err := jobs.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
				t.Fatalf("attempt = %d err=%v, want 2", attempt, err)
			}
		})
	}
}

func TestEZproxyPrefixIsProfileAuthorityWithoutChurningOtherProfiles(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	inst := config.Institution{OpenURLBase: "https://openurl.example.edu/resolve"}
	legacy := materializationMAC(key, "profile_authority", "default", inst.OpenURLBase, "", "", "", "0")
	if got := profileAuthorityDigest(key, "default", inst); got != legacy {
		t.Fatalf("a profile without ezproxy_prefix changed digest: %q, want %q", got, legacy)
	}
	seen := map[string]bool{legacy: true}
	for _, prefix := range []string{"https://ezproxy.example.edu/login?url=", "https://ezproxy.example.edu/login?qurl=", "https://other.example.edu/login?url="} {
		inst.EZproxyPrefix = prefix
		got := profileAuthorityDigest(key, "default", inst)
		if seen[got] {
			t.Fatalf("prefix %q did not change the digest", prefix)
		}
		seen[got] = true
	}
}
