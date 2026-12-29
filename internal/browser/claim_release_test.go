// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Tests for spec agent-actions-v2 §7: a sign-in that ends without an entitled
// landing releases the papers waiting on it at once, a real sign-in still
// holds, and an offer that needs no sign-in says so on the wire.

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

// claimReleaseFixture is one institution with an owner signing in on a bound
// surface and two siblings that need the same sign-in, each on its own
// landed safety domain so the scheduler offers every one of them.
type claimReleaseFixture struct {
	b                 *Bridge
	jobs              *job.Store
	cfg               config.Config
	claimID           string
	owner             string
	ownerCandidate    string
	ownerBinding      string
	occurrence        string
	siblings          []string
	siblingCandidates []string
}

// releaseWork is a distinct work per paper, under a DOI prefix no direct route
// serves, so a sibling the claim-paced gate failed to park would reach the
// legacy URL offer rather than a direct-route path.
func releaseWork(prefix string, n int) work.Work {
	w := handoffWork()
	w.DOI = fmt.Sprintf("10.5555/%s.%d", prefix, n)
	return w
}

func newClaimReleaseFixture(t *testing.T, prefix string) *claimReleaseFixture {
	t.Helper()
	return newClaimReleaseFixtureBound(t, prefix, true)
}

// newClaimReleaseFixtureBound builds the fixture; with bound false the owner
// holds its reservation without a surface, between its grant and its bind.
func newClaimReleaseFixtureBound(t *testing.T, prefix string, bound bool) *claimReleaseFixture {
	t.Helper()
	b, jobs, cfg, _ := newBridge(t)
	f := &claimReleaseFixture{b: b, jobs: jobs, cfg: cfg}
	f.owner = parkInstitutional(t, jobs, "wr_"+prefix+"_owner", releaseWork(prefix, 0), "")
	runSync(t, b, authClaimHello(t))
	// The institution profile the daemon derives from its own config, so a
	// restarted bridge reconciles it unchanged and the candidates stay current.
	f.claimID = settleInstitutionProfiles(t, b, jobs)
	f.ownerCandidate = explicitMaterializationCandidate(t, jobs, f.owner, prefix+"-owner")
	// The first poll ran before the owner's candidate existed and may have
	// sent it a legacy offer; a job joins the claim-paced path only once that
	// retires. The siblings arrive after it, so nothing but the claim-paced
	// gate decides whether they get a sign-in tab.
	b.mu.Lock()
	delete(b.offered, f.owner)
	b.mu.Unlock()
	for i := 1; i <= 2; i++ {
		sibling := parkInstitutional(t, jobs, fmt.Sprintf("wr_%s_sibling_%d", prefix, i), releaseWork(prefix, i), "")
		f.siblings = append(f.siblings, sibling)
		f.siblingCandidates = append(f.siblingCandidates,
			explicitMaterializationCandidate(t, jobs, sibling, fmt.Sprintf("%s-sibling-%d", prefix, i)))
	}
	grant := authClaimResponse(t, mustSync(t, b, inFrame(t, protocol.MsgAuthenticationClaimRequest, f.owner,
		protocol.AuthenticationClaimRequestPayload{
			RequestID: prefix + "-owner-consult", CandidateID: f.ownerCandidate,
			MaterializationKind: "browser_tab", Trigger: "automatic",
		})))
	if grant.Outcome != "open_new" {
		t.Fatalf("owner grant = %+v, want open_new", grant)
	}
	f.occurrence = grant.GateOccurrenceID
	if bound {
		f.ownerBinding = bindCandidate(t, b, f.owner, f.ownerCandidate, prefix+"-owner", 41)
	}
	for range 2 {
		if offered := f.siblingOffers(mustSync(t, b)); len(offered) != 0 {
			t.Fatalf("siblings %v were offered while the owner held the sign-in", offered)
		}
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved ||
		lease.OwnerID != f.owner || lease.OwnerBindingID != f.ownerBinding {
		t.Fatalf("lease = %+v; the fixture needs the owner holding the sign-in on its surface", lease)
	}
	return f
}

func (f *claimReleaseFixture) lease(t *testing.T) *job.AuthenticationEntryLease {
	t.Helper()
	lease, found, err := f.jobs.GetAuthenticationEntryLease(context.Background(), f.claimID)
	if err != nil || !found {
		t.Fatalf("lease = %+v found=%v err=%v", lease, found, err)
	}
	return lease
}

// siblingOffers names the siblings that received any offer in msgs: a
// candidate offer or a legacy URL offer is a sign-in tab either way.
func (f *claimReleaseFixture) siblingOffers(msgs []*protocol.BrowserMessage) []string {
	var offered []string
	for _, m := range msgs {
		if (m.Type == protocol.MsgInstitutionalCandidateOffer || m.Type == protocol.MsgJobOffer) &&
			slices.Contains(f.siblings, m.JobID) && !slices.Contains(offered, m.JobID) {
			offered = append(offered, m.JobID)
		}
	}
	return offered
}

func (f *claimReleaseFixture) observe(t *testing.T, jobID, bindingID, name string, ordinal int64, kind string) *protocol.ClaimObservationAckPayload {
	t.Helper()
	return claimObservationAckPayload(t, mustSync(t, f.b, claimObservationFrame(t, jobID, name+"-req", f.claimID,
		bindingID, f.occurrence, "observation-"+name, f.b.arbitration.generation(), ordinal, kind)))
}

func (f *claimReleaseFixture) outcome(t *testing.T, jobID, outcome string) []*protocol.BrowserMessage {
	t.Helper()
	return mustSync(t, f.b, inFrame(t, protocol.MsgProviderOutcome, jobID, map[string]any{"outcome": outcome}))
}

// releaseReasons lists the reasons of every released event on jobID.
func releaseReasons(t *testing.T, jobs *job.Store, jobID string) []string {
	t.Helper()
	events, err := jobs.Events(context.Background(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, event := range events {
		if event["kind"] != job.AuthenticationClaimReleasedEvent {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		reason, _ := detail["reason"].(string)
		reasons = append(reasons, reason)
	}
	return reasons
}

// requireOneWaiterAdmitted checks the fresh arbitration after an exit: across
// the exit's own poll and the next one, with virtual time never advanced,
// exactly one sibling is offered and holds a fresh reservation, and on the
// following poll the other sibling still waits on it.
func (f *claimReleaseFixture) requireOneWaiterAdmitted(t *testing.T, exitMsgs []*protocol.BrowserMessage) string {
	t.Helper()
	offered := f.siblingOffers(append(exitMsgs, mustSync(t, f.b)...))
	if len(offered) != 1 {
		t.Fatalf("siblings offered after the exit = %v, want exactly one", offered)
	}
	winner := offered[0]
	lease := f.lease(t)
	if lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerID != winner ||
		lease.EntitledAt != "" || lease.OwnerBindingID != "" {
		t.Fatalf("lease after the exit = %+v; want a fresh unbound reservation for %s", lease, winner)
	}
	for _, other := range f.siblingOffers(mustSync(t, f.b)) {
		if other != winner {
			t.Fatalf("second sibling %s was offered while %s holds the fresh reservation", other, winner)
		}
	}
	return winner
}

func TestClaimReleaseOnUnsuccessfulExitAdmitsOneWaiterOnTheNextPass(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		reason string
		state  job.AuthenticationEntryLeaseState
		exit   func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage
	}{
		{"no access", "no_entitlement", job.AuthenticationEntryLeaseReserved,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				return f.outcome(t, f.owner, "no_entitlement")
			}},
		{"page changed", "ui_changed", job.AuthenticationEntryLeaseReserved,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				return f.outcome(t, f.owner, "ui_changed")
			}},
		{"cancelled in the browser", "cancelled", job.AuthenticationEntryLeaseReserved,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				return f.outcome(t, f.owner, "cancelled")
			}},
		{"rate limited", "rate_limited", job.AuthenticationEntryLeaseReserved,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				return f.outcome(t, f.owner, "rate_limited")
			}},
		{"tab closed", job.ClaimReleaseOwnerClosed, job.AuthenticationEntryLeaseReserved,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				if ack := f.observe(t, f.owner, f.ownerBinding, "exit-closed", 0, "owner_closed"); ack.Outcome != "applied" {
					t.Fatalf("owner_closed = %+v, want applied", ack)
				}
				return nil
			}},
		{"job cancelled", job.ClaimReleaseJobTerminal, job.AuthenticationEntryLeaseReserved,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				if err := f.jobs.Cancel(ctx, f.owner, job.TerminalReasonBrowserCancelled); err != nil {
					t.Fatal(err)
				}
				return nil
			}},
		{"left awaiting_human", job.ClaimReleaseLeftAwaitingHuman, job.AuthenticationEntryLeaseReserved,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				if err := f.jobs.Transition(ctx, f.owner, job.StateAwaitingHuman, job.StateResolving,
					map[string]any{"reason": "test_requeue"}); err != nil {
					t.Fatal(err)
				}
				return nil
			}},
		{"returned to a refusal page", "no_entitlement", job.AuthenticationEntryLeaseHuman,
			func(t *testing.T, f *claimReleaseFixture) []*protocol.BrowserMessage {
				if ack := f.observe(t, f.owner, f.ownerBinding, "exit-returned", 0, "auth_returned"); ack.Outcome != "applied" {
					t.Fatalf("auth_returned = %+v, want applied", ack)
				}
				// A returned but unentitled sign-in still holds every sibling.
				if offered := f.siblingOffers(mustSync(t, f.b)); len(offered) != 0 {
					t.Fatalf("siblings %v were offered on a sign-in that never reached entitled content", offered)
				}
				return f.outcome(t, f.owner, "no_entitlement")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimReleaseFixture(t, "release-"+strings.ReplaceAll(tc.name, " ", "-"))
			winner := f.requireOneWaiterAdmitted(t, tc.exit(t, f))

			// The released sibling can sign in: its own bind takes the entry.
			winnerCandidate := f.siblingCandidates[slices.Index(f.siblings, winner)]
			binding := bindCandidate(t, f.b, winner, winnerCandidate, "release-winner", 42)
			if lease := f.lease(t); lease.OwnerID != winner || lease.OwnerBindingID != binding {
				t.Fatalf("lease after the new owner's bind = %+v, want it bound to %s", lease, binding)
			}

			// The release names why the hold ended, on the job that held it.
			if reasons := releaseReasons(t, f.jobs, f.owner); !slices.Contains(reasons, tc.reason) {
				t.Fatalf("owner's released events = %v, want one naming %q", reasons, tc.reason)
			}
			events, err := f.jobs.Events(ctx, f.owner)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				detail, _ := event["detail"].(map[string]any)
				if event["kind"] == job.AuthenticationClaimReleasedEvent && detail["reason"] == tc.reason &&
					detail["state"] != string(tc.state) {
					t.Fatalf("released event = %+v, want state %s", detail, tc.state)
				}
			}
		})
	}
}

// The released entry must not be handed over while the retired surface still
// holds an institutional effect: something may be happening at the provider.
// Once the effect settles, the next pass releases the waiters without any
// other event. The automatic case runs through admission, where a refused
// reservation must park the waiter rather than let the legacy loop offer it;
// the opened case runs through the explicit-focus loop's own gate.
func TestClaimReleaseWithEffectInFlightAdmitsNoWaiterUntilItSettles(t *testing.T) {
	for _, opened := range []bool{false, true} {
		name := "automatic waiters"
		if opened {
			name = "a waiter opened by name"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newClaimReleaseFixture(t, fmt.Sprintf("release-effect-%v", opened))
			claim, err := f.jobs.MaterializationClaimByBindingID(ctx, f.ownerBinding)
			if err != nil || claim == nil {
				t.Fatalf("owner claim = %+v, %v", claim, err)
			}
			now := time.Now().UTC()
			if _, err := f.jobs.S.DB().ExecContext(ctx, `
				INSERT INTO effect_permits
				  (id, job_id, job_attempt_revision, browser_holder_generation, safety_domain_id, effect_kind,
				   claim_id, binding_id, effect_ordinal, institutional_request_id, status, lease_until, created_at, updated_at)
				VALUES ('release-effect-permit', ?, 1, ?, 'release-effect-owner', 'institutional',
				        ?, ?, 1, 'institutional-request-release-effect', 'held', ?, ?, ?)`,
				f.owner, f.b.arbitration.generation(), claim.ID, f.ownerBinding,
				now.Add(time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
				t.Fatal(err)
			}
			if opened {
				if _, live, err := f.b.FocusHandoffs(ctx, []string{f.siblings[0]}); err != nil || !live {
					t.Fatalf("focus sibling: live=%v err=%v", live, err)
				}
			}

			exit := f.outcome(t, f.owner, "no_entitlement")
			if offered := f.siblingOffers(append(exit, mustSync(t, f.b)...)); len(offered) != 0 {
				t.Fatalf("siblings %v were offered while the owner's institutional effect was in flight", offered)
			}
			if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseExpired || lease.OwnerBindingID != f.ownerBinding {
				t.Fatalf("lease with an effect in flight = %+v; want the occupancy ended and the binding kept", lease)
			}
			if reasons := releaseReasons(t, f.jobs, f.owner); !slices.Contains(reasons, "no_entitlement") {
				t.Fatalf("owner's released events = %v, want the exit recorded at once", reasons)
			}

			if _, err := f.jobs.S.DB().ExecContext(ctx,
				`UPDATE effect_permits SET status='settled' WHERE id='release-effect-permit'`); err != nil {
				t.Fatal(err)
			}
			if !opened {
				f.requireOneWaiterAdmitted(t, nil)
				return
			}
			// The opened sibling is the one offered; the automatic one waits
			// for it, and the extension's authentication_claim_request makes
			// the opened one the new owner.
			if offered := f.siblingOffers(mustSync(t, f.b)); !slices.Equal(offered, []string{f.siblings[0]}) {
				t.Fatalf("siblings offered after the effect settled = %v, want only the opened %s", offered, f.siblings[0])
			}
			var outcomes []string
			for i, sibling := range f.siblings {
				response := authClaimResponse(t, mustSync(t, f.b, inFrame(t, protocol.MsgAuthenticationClaimRequest, sibling,
					protocol.AuthenticationClaimRequestPayload{
						RequestID: fmt.Sprintf("release-effect-consult-%d", i), CandidateID: f.siblingCandidates[i],
						MaterializationKind: "browser_tab", Trigger: "explicit",
					})))
				outcomes = append(outcomes, response.Outcome)
			}
			if !slices.Equal(outcomes, []string{"open_new", "park"}) {
				t.Fatalf("sibling arbitration after the effect settled = %v, want one new owner and one parked", outcomes)
			}
		})
	}
}

// A stale or repeated exit report for the old owner names a binding and a job
// that no longer hold the entry, so it must not release the new owner.
func TestClaimReleaseRepeatedExitDoesNotReleaseTheNewOwner(t *testing.T) {
	f := newClaimReleaseFixture(t, "release-stale")
	winner := f.requireOneWaiterAdmitted(t, f.outcome(t, f.owner, "no_entitlement"))
	winnerCandidate := f.siblingCandidates[slices.Index(f.siblings, winner)]
	binding := bindCandidate(t, f.b, winner, winnerCandidate, "release-stale-winner", 43)
	held := f.lease(t)
	if held.OwnerID != winner || held.OwnerBindingID != binding {
		t.Fatalf("lease = %+v, want the new owner bound", held)
	}

	f.observe(t, f.owner, f.ownerBinding, "stale-closed", 0, "owner_closed")
	f.outcome(t, f.owner, "no_entitlement")
	mustSync(t, f.b)

	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved ||
		lease.OwnerID != winner || lease.OwnerBindingID != binding {
		t.Fatalf("lease after the old owner's repeated exits = %+v, want %s still holding it on %s", lease, winner, binding)
	}
	if reasons := releaseReasons(t, f.jobs, winner); len(reasons) != 0 {
		t.Fatalf("new owner's released events = %v, want none", reasons)
	}
}

// The release is durable: a daemon that restarts between the owner's exit and
// its next pass still releases the waiters on that first pass. The owner here
// holds its reservation without a surface, which no restart fence touches, so
// only the departure itself can free it.
//
// After a restart the daemon re-focuses every open candidate, so both
// siblings may be offered; the extension asks authentication_claim_request
// before it opens a sign-in tab, and that arbitration makes one of them the
// new owner and parks the other.
func TestClaimReleaseSurvivesADaemonRestart(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixtureBound(t, "release-restart", false)
	// The exit lands while no daemon is polling.
	if err := f.jobs.Transition(ctx, f.owner, job.StateAwaitingHuman, job.StateResolving,
		map[string]any{"reason": "test_requeue"}); err != nil {
		t.Fatal(err)
	}
	restarted := NewBridge(f.b.jobs, f.b.svc, f.b.triage, f.b.watchRunner, f.b.preview, f.b.captureStore,
		f.b.holdings, f.b.zotio, f.cfg, f.b.Version)
	f.b = restarted
	if offered := f.siblingOffers(mustSync(t, restarted, authClaimHello(t))); len(offered) == 0 {
		t.Fatal("no sibling was offered on the first pass after the restart")
	}
	if reasons := releaseReasons(t, f.jobs, f.owner); !slices.Contains(reasons, job.ClaimReleaseLeftAwaitingHuman) {
		t.Fatalf("owner's released events = %v, want %q", reasons, job.ClaimReleaseLeftAwaitingHuman)
	}
	var outcomes []string
	for i, sibling := range f.siblings {
		response := authClaimResponse(t, mustSync(t, restarted, inFrame(t, protocol.MsgAuthenticationClaimRequest, sibling,
			protocol.AuthenticationClaimRequestPayload{
				RequestID: fmt.Sprintf("release-restart-consult-%d", i), CandidateID: f.siblingCandidates[i],
				MaterializationKind: "browser_tab", Trigger: "automatic",
			})))
		outcomes = append(outcomes, response.Outcome)
	}
	if !slices.Equal(outcomes, []string{"open_new", "park"}) {
		t.Fatalf("sibling arbitration after the restart = %v, want one new owner and one parked", outcomes)
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerID != f.siblings[0] {
		t.Fatalf("lease after the restart = %+v, want a fresh reservation for %s", lease, f.siblings[0])
	}
}

// A real sign-in keeps its tab and the entry for as long as the owner keeps
// reporting the wall, well past the original deadline, and a sibling that
// needs the same sign-in gets no second sign-in tab. Nothing else renews it.
// Once the owner exits, the sibling proceeds.
func TestClaimHeldByARealSignInPastItsDeadlineUntilTheOwnerExits(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixture(t, "release-real")
	start := f.b.now()
	at := func(d time.Duration) { f.b.now = func() time.Time { return start.Add(d) } }

	at(20 * time.Minute)
	if ack := f.observe(t, f.owner, f.ownerBinding, "real-wall-1", 0, "wall_observed"); ack.Outcome != "applied" {
		t.Fatalf("first wall report = %+v, want applied", ack)
	}
	at(40 * time.Minute)
	if ack := f.observe(t, f.owner, f.ownerBinding, "real-wall-2", 1, "wall_observed"); ack.Outcome != "applied" {
		t.Fatalf("second wall report = %+v, want applied", ack)
	}
	renewed := f.lease(t).LeaseUntil

	// An unrelated event renews nothing: a sibling asking for the sign-in is
	// parked, and a wall report from a surface that does not occupy the entry
	// is refused.
	sibling := f.siblings[0]
	park := authClaimResponse(t, mustSync(t, f.b, inFrame(t, protocol.MsgAuthenticationClaimRequest, sibling,
		protocol.AuthenticationClaimRequestPayload{
			RequestID: "real-sibling-consult", CandidateID: f.siblingCandidates[0],
			MaterializationKind: "browser_tab", Trigger: "automatic",
		})))
	if park.Outcome != "park" {
		t.Fatalf("sibling consult during a real sign-in = %+v, want park", park)
	}
	if ack := f.observe(t, f.owner, "binding-not-the-surface", "real-wall-foreign", 0, "wall_observed"); ack.Outcome == "applied" {
		t.Fatalf("wall report from a foreign surface = %+v, want it refused", ack)
	}
	if got := f.lease(t).LeaseUntil; got != renewed {
		t.Fatalf("lease deadline moved from %s to %s on an unrelated event", renewed, got)
	}

	// Past the original 30-minute deadline: the claim, its tab and the entry
	// are all still the owner's, and no sibling has a sign-in tab.
	at(45 * time.Minute)
	for range 2 {
		if offered := f.siblingOffers(mustSync(t, f.b)); len(offered) != 0 {
			t.Fatalf("siblings %v were offered a second sign-in tab during a real sign-in", offered)
		}
	}
	claim, err := f.jobs.MaterializationClaimByBindingID(ctx, f.ownerBinding)
	if err != nil || claim == nil || claim.Phase != "bound" || claim.TabID != 41 {
		t.Fatalf("owner claim past its original deadline = %+v, %v; want it live on its tab", claim, err)
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved ||
		lease.OwnerID != f.owner || lease.OwnerBindingID != f.ownerBinding {
		t.Fatalf("lease past its original deadline = %+v, want the owner's", lease)
	}

	// The store timestamps new unbound reservations with wall time. End
	// the simulated sign-in before the next poll sweeps those reservations.
	f.b.now = time.Now
	f.requireOneWaiterAdmitted(t, f.outcome(t, f.owner, "no_entitlement"))
}

// A handoff that needs no sign-in says so explicitly on the wire, and is not
// counted against another paper's sign-in: it is offered, claims and binds
// while the owner holds the entry, and never takes it. That holds for an
// open-access route and for any other handoff classified as needing no
// sign-in.
func TestOpenAccessOfferDuringASignInCarriesExplicitRequiresAuthFalse(t *testing.T) {
	ctx := context.Background()
	f := newClaimReleaseFixture(t, "release-open")
	oaJob := parkOpenAccessHandoff(t, f.jobs, "wr_release_open_access", releaseWork("release-open", 9),
		"https://doi.org/10.26434/chemrxiv-2025-x8h36")
	plainJob := park(t, f.jobs, "wr_release_no_sign_in", releaseWork("release-open", 10))
	candidates := map[string]string{
		oaJob:    explicitMaterializationCandidate(t, f.jobs, oaJob, "release-open-oa"),
		plainJob: explicitMaterializationCandidate(t, f.jobs, plainJob, "release-open-plain"),
	}
	f.b.mu.Lock()
	delete(f.b.offered, oaJob)
	delete(f.b.offered, plainJob)
	f.b.mu.Unlock()

	msgs, raw := runSync(t, f.b)
	tab := int64(44)
	for jobID, candidateID := range candidates {
		offerJSON := ""
		for i, m := range msgs {
			if m.Type == protocol.MsgInstitutionalCandidateOffer && m.JobID == jobID &&
				m.Payload.(*protocol.InstitutionalCandidateOfferPayload).CandidateID == candidateID {
				offerJSON = string(raw[i])
			}
		}
		if offerJSON == "" {
			t.Fatalf("candidate %s that needs no sign-in was not offered during another paper's sign-in: %v", candidateID, msgs)
		}
		var frame struct {
			Payload map[string]json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal([]byte(offerJSON), &frame); err != nil {
			t.Fatal(err)
		}
		if got, ok := frame.Payload["requires_auth"]; !ok || string(got) != "false" {
			t.Fatalf("offer requires_auth = %q (present=%v), want an explicit false: %s", got, ok, offerJSON)
		}

		bindCandidate(t, f.b, jobID, candidateID, "release-open-"+candidateID, tab)
		tab++
		if lease := f.lease(t); lease.OwnerID != f.owner || lease.OwnerBindingID != f.ownerBinding {
			t.Fatalf("lease after a bind that needs no sign-in = %+v, want the owner still holding it", lease)
		}
		events, err := f.jobs.Events(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event["kind"] == job.AuthenticationClaimReservedEvent {
				t.Fatalf("a paper that needs no sign-in took a sign-in reservation: %+v", event)
			}
		}
	}
}

// An owner that holds its reservation before any surface is bound, and whose
// drive then ends, releases it on that exit: no live claim names it, so only
// the job's own hold can.
func TestClaimReleaseOfAnUnboundReservationOnTheOwnersExit(t *testing.T) {
	f := newClaimReleaseFixtureBound(t, "release-unbound", false)
	f.requireOneWaiterAdmitted(t, f.outcome(t, f.owner, "no_entitlement"))
	if reasons := releaseReasons(t, f.jobs, f.owner); !slices.Equal(reasons, []string{"no_entitlement"}) {
		t.Fatalf("owner's released events = %v, want one naming no_entitlement", reasons)
	}
}

// The legacy URL offer carries the same explicit false.
func TestLegacyOfferCarriesExplicitRequiresAuthFalse(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	oaJob := parkOpenAccessHandoff(t, jobs, "wr_release_legacy_oa", releaseWork("release-legacy", 1),
		"https://doi.org/10.26434/chemrxiv-2025-x8h36")
	msgs, raw := runSync(t, b, hello())
	more, moreRaw := runSync(t, b)
	msgs, raw = append(msgs, more...), append(raw, moreRaw...)
	for i, m := range msgs {
		if m.Type != protocol.MsgJobOffer || m.JobID != oaJob {
			continue
		}
		var frame struct {
			Payload map[string]json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(raw[i], &frame); err != nil {
			t.Fatal(err)
		}
		if got, ok := frame.Payload["requires_auth"]; !ok || string(got) != "false" {
			t.Fatalf("legacy offer requires_auth = %q (present=%v), want an explicit false: %s", got, ok, raw[i])
		}
		return
	}
	t.Fatalf("open-access job %s received no legacy offer: %v", oaJob, msgs)
}
