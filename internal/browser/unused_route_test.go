// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"fmt"
	"slices"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
)

func TestUnusedInstitutionalRouteNegotiation(t *testing.T) {
	const feature = protocol.InstitutionalRouteUnusedFeature
	peer := []string{institutionalMaterializationFeature, effectPermitFeature, feature}
	host := protocol.HostRelayedFeatures
	oldHost := slices.DeleteFunc(slices.Clone(host), func(f string) bool { return f == feature })
	for _, tc := range []struct {
		name, version string
		peer, host    []string
	}{
		{"old_host", "0.15.0", peer, oldHost},
		{"narrow_ack", "0.14.0", peer, host},
		{"no_unused", "0.15.0", peer[:2], host},
		{"no_materialization", "0.15.0", peer[1:], host},
		{"no_permits", "0.15.0", []string{institutionalMaterializationFeature, feature}, host},
		{"full_ack", "0.15.0", peer, host},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _, _ := newBridge(t)
			b.hostRelayed = protocol.HostRelayedFeatures
			if tc.name == "full_ack" {
				for len(b.Features) < protocol.MaxHelloAckFeatures {
					b.Features = append(b.Features, fmt.Sprintf("extra_%d", len(b.Features)))
				}
			}
			b.HostHello(testSessionID, tc.host, "", nil)
			msgs, _ := runSync(t, b, helloWithFeatures(t, tc.version, tc.peer...))
			ack := firstOfType(msgs, protocol.MsgHelloAck)
			if ack == nil || slices.Contains(ack.Payload.(*protocol.HelloAckPayload).Features, feature) {
				t.Fatalf("expected hello without %s, got %+v", feature, ack)
			}
			if tc.name == "no_permits" {
				// The pre-permit decoder rejects the entire current tuple.
				return
			}
			checkInstitutionalReport(t, b, testSessionID, "job-unused-route", protocol.InstitutionalNavigatedRequestPayload{
				RequestID: "return-unused", ClaimID: "claim-unused", BindingID: "binding-unused",
				InstitutionalRequestID: "request-unused", RouteIssuanceOrdinal: 1, EffectOrdinal: 1, TabID: 42, NotDispatched: true,
			}, "feature_disabled")
		})
	}
}

func checkInstitutionalReport(t *testing.T, b *Bridge, sessionID, jobID string, p protocol.InstitutionalNavigatedRequestPayload, want string) {
	t.Helper()
	msgs, _ := runSyncAs(t, b, sessionID, inFrame(t, protocol.MsgInstitutionalNavigatedRequest, jobID, p))
	msg := firstOfType(msgs, protocol.MsgInstitutionalNavigatedResponse)
	if msg == nil || msg.JobID != jobID {
		t.Fatalf("no navigation response for %s: %v", jobID, msgs)
	}
	got := msg.Payload.(*protocol.InstitutionalNavigatedResponsePayload)
	if got.RequestID != p.RequestID || got.Outcome != want {
		t.Fatalf("report %+v: got %+v, want %s", p, got, want)
	}
	if want == "unused" || want == "acknowledged" {
		if got.ClaimID != p.ClaimID || got.BindingID != p.BindingID {
			t.Fatalf("wrong response binding: %+v for %+v", got, p)
		}
	} else if got.ClaimID != "" || got.BindingID != "" {
		t.Fatalf("%s returned a binding: %+v", want, got)
	}
}

func helloUnusedRoute(t *testing.T, b *Bridge, sessionID string) {
	t.Helper()
	hello := helloWithFeatures(t, WideHelloAckMinExtensionVersion, institutionalMaterializationFeature, effectPermitFeature, protocol.InstitutionalRouteUnusedFeature)
	b.HostHello(sessionID, protocol.HostRelayedFeatures, "", nil)
	msgs, _ := runSyncAs(t, b, sessionID, hello)
	ack := firstOfType(msgs, protocol.MsgHelloAck)
	if ack == nil || !slices.Contains(ack.Payload.(*protocol.HelloAckPayload).Features, protocol.InstitutionalRouteUnusedFeature) {
		t.Fatalf("unused route not negotiated: %+v", ack)
	}
}

type unusedRouteFixture struct {
	b     *Bridge
	jobID string
	claim *job.MaterializationClaim
}

func newUnusedRouteFixture(t *testing.T) (unusedRouteFixture, protocol.InstitutionalNavigatedRequestPayload) {
	t.Helper()
	b, jobs, _, _ := newBridge(t)
	b.hostRelayed = protocol.HostRelayedFeatures
	jobID := parkInstitutional(t, jobs, "return-unused-route", handoffWork(), "")
	helloUnusedRoute(t, b, testSessionID)
	candidateID := explicitMaterializationCandidate(t, jobs, jobID, "domain-unused-route")
	bindingID := bindCandidate(t, b, jobID, candidateID, "unused-route", 42)
	claim, err := jobs.MaterializationClaimByBindingID(t.Context(), bindingID)
	if err != nil || claim == nil {
		t.Fatalf("bound claim = %+v, %v", claim, err)
	}
	f := unusedRouteFixture{b: b, jobID: jobID, claim: claim}
	first := f.route(t, "unused-first", 0, "issued")
	return f, protocol.InstitutionalNavigatedRequestPayload{
		RequestID: "return-first", ClaimID: claim.ID, BindingID: bindingID, TabID: 42, NotDispatched: true,
		RouteIssuanceOrdinal: first.RouteIssuanceOrdinal, EffectOrdinal: first.EffectOrdinal, InstitutionalRequestID: first.InstitutionalRequestID,
	}
}

func (f unusedRouteFixture) route(t *testing.T, id string, expected int64, want string) *protocol.InstitutionalRouteResponsePayload {
	t.Helper()
	msgs, _ := runSync(t, f.b, inFrame(t, protocol.MsgInstitutionalRouteRequest, f.jobID, protocol.InstitutionalRouteRequestPayload{
		RequestID: "route-" + id, ClaimID: f.claim.ID, BindingID: f.claim.BindingID, InstitutionalRequestID: id, ExpectedEffectOrdinal: expected,
	}))
	msg := firstOfType(msgs, protocol.MsgInstitutionalRouteResponse)
	if msg == nil || msg.Payload.(*protocol.InstitutionalRouteResponsePayload).Outcome != want {
		t.Fatalf("route %s: got %+v, want %s", id, msg, want)
	}
	return msg.Payload.(*protocol.InstitutionalRouteResponsePayload)
}

func TestUnusedInstitutionalRouteReturnsOnlyTheHeldPermit(t *testing.T) {
	ctx := t.Context()
	f, p := newUnusedRouteFixture(t)
	b, jobs, jobID := f.b, f.b.jobs, f.jobID
	// Even a capable sibling that knows the complete tuple cannot return it.
	const sibling = "sess-unused-sibling"
	helloUnusedRoute(t, b, sibling)
	checkInstitutionalReport(t, b, sibling, jobID, p, "stale")
	bad := p
	bad.TabID++
	checkInstitutionalReport(t, b, testSessionID, jobID, bad, "stale")
	bad = p
	bad.RouteIssuanceOrdinal++
	checkInstitutionalReport(t, b, testSessionID, jobID, bad, "stale")
	bad = p
	bad.InstitutionalRequestID = "different-request"
	checkInstitutionalReport(t, b, testSessionID, jobID, bad, "stale")

	// A failed write must leave the permit held for a retry on this connection.
	if _, err := jobs.S.DB().ExecContext(ctx, `CREATE TRIGGER fail_unused BEFORE INSERT ON events
		WHEN NEW.kind = 'browser.institutional_effect_result' BEGIN SELECT RAISE(ABORT, 'write failed'); END`); err != nil {
		t.Fatal(err)
	}
	checkInstitutionalReport(t, b, testSessionID, jobID, p, "error")
	if _, err := jobs.S.DB().ExecContext(ctx, `DROP TRIGGER fail_unused`); err != nil {
		t.Fatal(err)
	}
	f.route(t, p.InstitutionalRequestID, 0, "issued")
	checkInstitutionalReport(t, b, testSessionID, jobID, p, "unused")
	p.RequestID = "replay-first"
	checkInstitutionalReport(t, b, testSessionID, jobID, p, "unused")
	after, err := jobs.GetMaterializationClaim(ctx, p.ClaimID)
	if err != nil || after == nil || after.Phase != "bound" || after.TabID != p.TabID || after.BindingID != p.BindingID ||
		after.EffectOrdinal != p.EffectOrdinal || after.RouteIssuanceOrdinal != p.RouteIssuanceOrdinal {
		t.Fatalf("unused route did not restore the binding and preserve ordinals: %+v, %v", after, err)
	}
	f.route(t, p.InstitutionalRequestID, 0, "stale")
	second := f.route(t, "unused-second", p.EffectOrdinal, "issued")
	if second.EffectOrdinal != p.EffectOrdinal+1 || second.RouteIssuanceOrdinal != p.RouteIssuanceOrdinal+1 {
		t.Fatalf("replacement reused an ordinal: first %+v, second %+v", p, second)
	}
	p.RequestID = "replay-after-reissue"
	checkInstitutionalReport(t, b, testSessionID, jobID, p, "stale")
	replay := f.route(t, second.InstitutionalRequestID, p.EffectOrdinal, "issued")
	if replay.EffectOrdinal != second.EffectOrdinal || replay.RouteIssuanceOrdinal != second.RouteIssuanceOrdinal || replay.URL != second.URL {
		t.Fatal("replaying the first return changed the second route")
	}
	p.RequestID, p.InstitutionalRequestID = "navigate-second", second.InstitutionalRequestID
	p.RouteIssuanceOrdinal, p.EffectOrdinal = second.RouteIssuanceOrdinal, second.EffectOrdinal
	p.NotDispatched = false
	checkInstitutionalReport(t, b, testSessionID, jobID, p, "acknowledged")
	p.RequestID, p.NotDispatched = "return-spent", true
	checkInstitutionalReport(t, b, testSessionID, jobID, p, "stale")
}

func TestUnusedInstitutionalRouteHistoricalCleanup(t *testing.T) {
	for _, reason := range []string{"cancel", "reconnect"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			f, p := newUnusedRouteFixture(t)
			b, jobs, sessionID := f.b, f.b.jobs, testSessionID
			if reason == "cancel" {
				if err := jobs.Cancel(ctx, f.jobID, job.TerminalReasonCancelledByUser); err != nil {
					t.Fatal(err)
				}
				msgs, _ := runSync(t, b)
				if cancel := firstOfType(msgs, protocol.MsgCancel); cancel == nil || cancel.JobID != f.jobID {
					t.Fatalf("missing cancel for %s: %v", f.jobID, msgs)
				}
			} else {
				if _, err := b.Sync(ctx, sessionID, true, nil); err != nil {
					t.Fatal(err)
				}
				sessionID = "sess-unused-reconnected"
				helloUnusedRoute(t, b, sessionID)
				if b.arbitration.generation() <= f.claim.BrowserHolderGeneration {
					t.Fatal("reconnect did not replace the issuing holder generation")
				}
			}

			// Cancellation, disconnect and an inexact report prove nothing.
			bad := p
			bad.TabID++
			checkInstitutionalReport(t, b, sessionID, f.jobID, bad, "stale")
			permit, err := jobs.GetEffectPermitByIdentity(ctx, job.EffectPermitIdentity{
				JobID: f.jobID, Kind: job.EffectKindInstitutional, ClaimID: p.ClaimID, BindingID: p.BindingID,
				EffectOrdinal: p.EffectOrdinal, InstitutionalRequestID: p.InstitutionalRequestID,
			})
			if err != nil || permit == nil || permit.Status != job.EffectPermitHeld {
				t.Fatalf("permit before exact return = %+v, %v", permit, err)
			}
			checkInstitutionalReport(t, b, sessionID, f.jobID, p, "stale")
			if got := orphanPermitStatus(t, jobs, permit.ID); got != job.EffectPermitSettled {
				t.Fatalf("historical permit = %s, want settled", got)
			}
			claim, err := jobs.GetMaterializationClaim(ctx, p.ClaimID)
			if err != nil || claim != nil && (claim.Phase == "bound" || claim.Phase == "navigated") {
				t.Fatalf("historical return revived the claim or recorded navigation: %+v, %v", claim, err)
			}
			p.RequestID = "replay-historical"
			checkInstitutionalReport(t, b, sessionID, f.jobID, p, "stale")
		})
	}
}
