// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"slices"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/drive"
	"papio/internal/job"
	"papio/internal/protocol"
)

func routeOutcome(t *testing.T, b *Bridge, sessionID, jobID, outcome string) []*protocol.BrowserMessage {
	t.Helper()
	return mustSyncAs(t, b, sessionID, inFrame(t, protocol.MsgHandoffOutcome, jobID,
		map[string]any{"outcome": outcome, "final_host": "connect.publisher.example.test"}))
}

// requireOwnerKept checks what a failed sign-in must not cost the paper: its
// open action. It is also not offered again while its page stands.
func (f *claimReleaseFixture) requireOwnerKept(t *testing.T, msgs []*protocol.BrowserMessage) {
	t.Helper()
	actions, err := f.jobs.ListOpenHumanActionsForJobs(context.Background(), []string{f.owner})
	if err != nil || len(actions) != 1 || actions[0].Kind != handoffActionKind {
		t.Fatalf("owner actions = %+v, %v; want its handoff still open", actions, err)
	}
	for _, m := range append(msgs, mustSync(t, f.b)...) {
		if m.JobID == f.owner && (m.Type == protocol.MsgInstitutionalCandidateOffer ||
			m.Type == protocol.MsgJobOffer || m.Type == protocol.MsgCancel) {
			t.Fatalf("owner received %s after its sign-in route ended", m.Type)
		}
	}
}

func (f *claimReleaseFixture) routeEndedEvents(t *testing.T) int {
	t.Helper()
	events, err := f.jobs.Events(context.Background(), f.owner)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, event := range events {
		if detail, _ := event["detail"].(map[string]any); event["kind"] == job.HandoffFailedEvent &&
			detail["outcome"] == job.HandoffRouteEnded {
			n++
		}
	}
	return n
}

// Live run 2026-12-31: a publisher's sign-in server failed after the identity
// provider accepted, and four papers waited behind the error page. The first
// report precedes the browser's own retry, so only the second frees the entry.
func TestRouteEndedAdmitsAWaiterAndKeepsTheFailedPaper(t *testing.T) {
	f := newClaimReleaseFixture(t, "route-ended")
	mustSync(t, f.b, inFrame(t, protocol.MsgAuthPending, f.owner, map[string]any{}))

	if offered := f.siblingOffers(append(routeOutcome(t, f.b, testSessionID, f.owner, "auth_error"), mustSync(t, f.b)...)); len(offered) != 0 {
		t.Fatalf("siblings %v were offered before the browser retried the route", offered)
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerID != f.owner {
		t.Fatalf("lease after the first error page = %+v, want it still held", lease)
	}

	msgs := routeOutcome(t, f.b, testSessionID, f.owner, job.HandoffRouteEnded)
	winner := f.requireOneWaiterAdmitted(t, msgs)
	f.requireOwnerKept(t, msgs)
	binding := bindCandidate(t, f.b, winner, f.siblingCandidates[slices.Index(f.siblings, winner)], "route-ended-winner", 42)
	claim, err := f.jobs.MaterializationClaimByBindingID(t.Context(), f.ownerBinding)
	if err != nil || claim == nil || claim.Phase != "parked" || claim.TabID != 41 {
		t.Fatalf("owner claim = %+v, %v; want it parked on its own tab", claim, err)
	}
	if reasons := releaseReasons(t, f.jobs, f.owner); !slices.Equal(reasons, []string{job.ClaimReleaseSignInFailed}) {
		t.Fatalf("owner's released events = %v", reasons)
	}

	// The browser repeats the report after each reconnect.
	f.requireOwnerKept(t, routeOutcome(t, f.b, testSessionID, f.owner, job.HandoffRouteEnded))
	if lease := f.lease(t); lease.OwnerID != winner || lease.OwnerBindingID != binding {
		t.Fatalf("lease after a repeated report = %+v, want the new owner's", lease)
	}
	if n := f.routeEndedEvents(t); n != 1 {
		t.Fatalf("route_ended events = %d, want 1", n)
	}
}

func TestRouteEndedFromAnotherSessionFreesNothing(t *testing.T) {
	f := newClaimReleaseFixture(t, "route-ended-foreign")
	const other = "sess-secondary-000000000000000000000000"
	mustSyncAs(t, f.b, other, authClaimHello(t))
	routeOutcome(t, f.b, other, f.owner, job.HandoffRouteEnded)
	if offered := f.siblingOffers(mustSync(t, f.b)); len(offered) != 0 {
		t.Fatalf("siblings %v were offered on a foreign session's report", offered)
	}
	if lease := f.lease(t); lease.State != job.AuthenticationEntryLeaseReserved || lease.OwnerBindingID != f.ownerBinding {
		t.Fatalf("lease = %+v, want it untouched", lease)
	}
	if n := f.routeEndedEvents(t); n != 0 {
		t.Fatalf("a foreign report was recorded %d times", n)
	}
}

// A reconnect fences the claim and leaves the entry waiting on the open tab.
// The new holder's repeated report says that nobody signs in there.
func TestRouteEndedAfterAReconnectFreesTheFencedEntry(t *testing.T) {
	f := restartAfterSignIn(t, "route-ended-reconnect")
	msgs := mustSync(t, f.b, reconcileFrame(t, "route-ended", map[string]int64{f.ownerBinding: 41}))
	if offered := f.siblingOffers(append(msgs, mustSync(t, f.b)...)); len(offered) != 0 {
		t.Fatalf("siblings %v were offered while the fenced tab was unexplained", offered)
	}
	msgs = routeOutcome(t, f.b, testSessionID, f.owner, job.HandoffRouteEnded)
	if offered := f.siblingOffers(append(slices.Clone(msgs), mustSync(t, f.b)...)); len(offered) == 0 {
		t.Fatal("no sibling was offered after the new holder reported the route ended")
	}
	f.requireOwnerKept(t, msgs)

	// The next holder change must not bring the failed paper back before the
	// browser has repeated its report.
	f.b = NewBridge(f.b.jobs, f.b.svc, f.b.triage, f.b.watchRunner, f.b.preview, f.b.captureStore,
		f.b.holdings, f.b.zotio, f.cfg, f.b.Version)
	f.requireOwnerKept(t, mustSync(t, f.b, authClaimHello(t)))
	if _, offered := f.b.materializationOffered[f.owner]; offered || f.b.focusPending[f.owner] {
		t.Fatal("the holder change gave the failed paper focus over the papers it was freed for")
	}
}

// A paper that rides a shared sign-in and fails on the publisher's error page
// ends nothing: neither its first page nor a sign-in page it passed earlier.
func TestRouteEndedKeepsASharedSignInShared(t *testing.T) {
	s := confirmedSharedSignInScene(t)
	dependent := s.open(t, s.waiting[0], 10)
	s.collect(routeOutcome(t, s.b, testSessionID, dependent.job, "auth_error"), nil)
	s.requireShared(t, true)

	s.send(t, protocol.MsgAuthPending, dependent.job, map[string]any{})
	s.requireShared(t, false)
	s.collect(routeOutcome(t, s.b, testSessionID, dependent.job, job.HandoffRouteEnded), nil)
	s.requireShared(t, true)
	delete(s.offers, s.waiting[1])
	s.open(t, s.waiting[1], 11)
}

func TestRouteEndedIsAskedOnlyOfPeersThatSendAndRelayIt(t *testing.T) {
	const feature = protocol.HandoffRouteEndedFeature
	host := protocol.HostRelayedFeatures
	oldHost := slices.DeleteFunc(slices.Clone(host), func(f string) bool { return f == feature })
	for _, tc := range []struct {
		name, version string
		peer, host    []string
		want          bool
	}{
		{"both", "0.15.0", []string{feature}, host, true},
		{"old host", "0.15.0", []string{feature}, oldHost, false},
		{"old extension", "0.15.0", nil, host, false},
		{"narrow ack", "0.14.0", []string{feature}, host, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _, _ := newBridge(t)
			b.hostRelayed = protocol.HostRelayedFeatures
			b.HostHello(testSessionID, tc.host, "", nil)
			ack := firstOfType(mustSync(t, b, helloWithFeatures(t, tc.version, tc.peer...)), protocol.MsgHelloAck)
			if ack == nil || slices.Contains(ack.Payload.(*protocol.HelloAckPayload).Features, feature) != tc.want {
				t.Fatalf("hello_ack = %+v, want %s offered: %v", ack, feature, tc.want)
			}
		})
	}
}

// An explicit open of a paper parked on its own tab moves that tab at once,
// although another paper holds the entry, and the request owes nothing after.
func TestExplicitOpenRaisesAParkedTab(t *testing.T) {
	raise := func(t *testing.T, b *Bridge, owner string) {
		t.Helper()
		if _, live, err := b.FocusHandoffs(t.Context(), []string{owner}); err != nil || !live {
			t.Fatalf("focus the parked paper: live=%v err=%v", live, err)
		}
		focused := 0
		for _, m := range append(mustSync(t, b), mustSync(t, b)...) {
			if m.Type == protocol.MsgHandoffFocus && m.JobID == owner {
				focused++
			}
		}
		if focused != 1 {
			t.Fatalf("focus frames for the parked paper = %d, want 1", focused)
		}
		if _, offered := b.materializationOffered[owner]; offered || b.focusPending[owner] || b.focusSent[owner] {
			t.Fatal("the answered open still holds an offer slot")
		}
	}
	t.Run("failed sign-in", func(t *testing.T) {
		f := newClaimReleaseFixture(t, "route-ended-open")
		winner := f.requireOneWaiterAdmitted(t, routeOutcome(t, f.b, testSessionID, f.owner, job.HandoffRouteEnded))
		binding := bindCandidate(t, f.b, winner, f.siblingCandidates[slices.Index(f.siblings, winner)], "route-ended-open-winner", 42)
		raise(t, f.b, f.owner)
		if lease := f.lease(t); lease.OwnerID != winner || lease.OwnerBindingID != binding {
			t.Fatalf("lease after the open = %+v, want the other paper's", lease)
		}
	})
	t.Run("terms", func(t *testing.T) {
		f := newTermsParkFixture(t, "terms-open")
		runSync(t, f.b,
			inFrame(t, protocol.MsgAuthPending, f.owner, map[string]any{"elapsed_ms": 5}),
			inFrame(t, protocol.MsgAuthReturned, f.owner, map[string]any{"elapsed_ms": 900}))
		f.terms(t)
		raise(t, f.b, f.owner)
		if claim := f.ownerClaim(t); claim.Phase != "parked" || claim.TabID != 31 {
			t.Fatalf("owner claim after the open = %+v, want it parked on its tab", claim)
		}

		// Time does not finish a person's step: the tab stays the only one.
		later := f.b.now().Add(job.StrandedBoundEntryGrace + time.Minute)
		f.b.now = func() time.Time { return later }
		mustSync(t, f.b)
		raise(t, f.b, f.owner)
		if claim := f.ownerClaim(t); claim.Phase != "parked" || claim.TabID != 31 {
			t.Fatalf("owner claim after a late open = %+v, want it parked on its tab", claim)
		}
		if attempt, err := f.jobs.MaterializationAttemptRevision(t.Context(), f.owner); err != nil || attempt != 1 {
			t.Fatalf("attempt after a late open = %d, %v; want 1", attempt, err)
		}
	})
}

// routeEndedRetry is one paper whose sign-in route ended on an error page, on a
// clock that stands at the time of that report.
type routeEndedRetry struct {
	b              *Bridge
	jobs           *job.Store
	cfg            config.Config
	owner          string
	first, binding string
	ended          time.Time
}

func newRouteEndedRetry(t *testing.T) *routeEndedRetry {
	t.Helper()
	b, jobs, cfg, _ := newBridge(t)
	cfg.Drive.Enabled = true
	f := &routeEndedRetry{b: b, jobs: jobs, cfg: cfg}
	f.owner = parkInstitutional(t, jobs, "wr_route_ended_retry", handoffWork(), "")
	mustSync(t, b, materializationHello(t))
	if _, live, err := b.FocusHandoffs(t.Context(), []string{f.owner}); err != nil || !live {
		t.Fatalf("first open: live=%v err=%v", live, err)
	}
	offer := firstOfType(mustSync(t, b), protocol.MsgInstitutionalCandidateOffer)
	if offer == nil {
		t.Fatal("the first open offered no candidate")
	}
	f.first = offer.Payload.(*protocol.InstitutionalCandidateOfferPayload).CandidateID
	f.binding = bindCandidate(t, b, f.owner, f.first, "route-ended-retry", 41)
	mustSync(t, b, inFrame(t, protocol.MsgAuthPending, f.owner, map[string]any{}))
	f.ended = b.now()
	f.at(0)
	routeOutcome(t, b, testSessionID, f.owner, job.HandoffRouteEnded)
	mustSync(t, b)
	return f
}

// at sets the clock to a time after the report.
func (f *routeEndedRetry) at(after time.Duration) {
	now := f.ended.Add(after)
	f.b.now = func() time.Time { return now }
}

func (f *routeEndedRetry) openByName(t *testing.T) {
	t.Helper()
	if queued, live, err := drive.OpenHandoffs(t.Context(), f.b, f.jobs, []string{f.owner}, job.PrincipalCLI); err != nil || !live || queued != 1 {
		t.Fatalf("open: queued=%d live=%v err=%v", queued, live, err)
	}
}

// pace runs one pass of the paced drive and checks whether it opened the paper.
func (f *routeEndedRetry) pace(t *testing.T, wantOpen bool) {
	t.Helper()
	pacer := drive.Pacer{Jobs: f.jobs, Browser: f.b, Config: f.cfg, Now: f.b.now}
	if err := pacer.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	opens, err := f.jobs.EventsOfKind(t.Context(), drive.PacedOpenEvent, 10)
	if err != nil {
		t.Fatal(err)
	}
	if (len(opens) == 1) != wantOpen || len(opens) > 1 {
		status, err := pacer.Status(t.Context())
		t.Fatalf("paced opens = %+v, want one: %v; status %+v, %v", opens, wantOpen, status, err)
	}
}

// poll returns the last candidate offered to the paper and how many focus
// frames it got.
func (f *routeEndedRetry) poll(t *testing.T) (candidate string, focused int) {
	t.Helper()
	for _, m := range append(mustSync(t, f.b), mustSync(t, f.b)...) {
		if m.JobID != f.owner {
			continue
		}
		if p, ok := m.Payload.(*protocol.InstitutionalCandidateOfferPayload); ok {
			candidate = p.CandidateID
		} else if m.Type == protocol.MsgHandoffFocus {
			focused++
		}
	}
	return candidate, focused
}

func (f *routeEndedRetry) require(t *testing.T, attempt int64, phase string, held int) {
	t.Helper()
	if got, err := f.jobs.MaterializationAttemptRevision(t.Context(), f.owner); err != nil || got != attempt {
		t.Fatalf("attempt = %d, %v; want %d", got, err, attempt)
	}
	claim, err := f.jobs.MaterializationClaimByBindingID(t.Context(), f.binding)
	if err != nil || claim == nil || claim.Phase != phase {
		t.Fatalf("first claim = %+v, %v; want it %s", claim, err, phase)
	}
	var got int
	if err := f.jobs.S.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM materialization_claims
		WHERE phase IN ('claimed','bound','route_issued','navigated','parked')`).Scan(&got); err != nil || got != held {
		t.Fatalf("claims with a tab = %d, %v; want %d", got, err, held)
	}
}

func (f *routeEndedRetry) claim(t *testing.T, candidate string) {
	t.Helper()
	claimed := firstOfType(mustSync(t, f.b, inFrame(t, protocol.MsgInstitutionalClaimRequest, f.owner,
		protocol.InstitutionalClaimRequestPayload{
			RequestID: "route-ended-retry-second", CandidateID: candidate, MaterializationKind: "browser_tab",
		})), protocol.MsgInstitutionalClaimResponse)
	if claimed == nil || claimed.Payload.(*protocol.InstitutionalClaimResponsePayload).Outcome != "claimed" {
		t.Fatalf("claim of the offered candidate = %+v, want claimed", claimed)
	}
}

// The error page is dead for good once the hold lapses. Raising it again would
// spend each open on the same page, so the open takes a new route.
func TestRouteEndedPaperGetsANewRouteAfterTheHold(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*routeEndedRetry, *testing.T)
	}{
		{"explicit open", (*routeEndedRetry).openByName},
		{"paced open", func(f *routeEndedRetry, t *testing.T) { f.pace(t, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouteEndedRetry(t)
			f.pace(t, false)
			f.openByName(t)
			if candidate, focused := f.poll(t); candidate != "" && candidate != f.first || focused != 1 {
				t.Fatalf("open during the hold: candidate %q, %d focus frames; want only one focus", candidate, focused)
			}
			f.pace(t, false)
			f.require(t, 1, "parked", 1)

			f.at(job.StrandedBoundEntryGrace)
			mustSync(t, f.b)
			f.require(t, 1, "parked", 1)
			tc.open(f, t)
			candidate, _ := f.poll(t)
			if candidate == "" || candidate == f.first {
				t.Fatalf("the open after the hold offered candidate %q, want a new one", candidate)
			}
			f.require(t, 2, "abandoned", 0)
			f.claim(t, candidate)
			f.require(t, 2, "abandoned", 1)
		})
	}
}

// A restart loses the bridge's offers, but not the hold or its end. The last
// poll before the open still sees the hold, so only the stored report can say
// that it has lapsed.
func TestRouteEndedHoldPacesAcrossARestart(t *testing.T) {
	f := newRouteEndedRetry(t)
	f.b = NewBridge(f.jobs, f.b.svc, f.b.triage, f.b.watchRunner, f.b.preview, f.b.captureStore,
		f.b.holdings, f.b.zotio, f.cfg, f.b.Version)
	f.at(time.Minute)
	mustSync(t, f.b, materializationHello(t))
	f.pace(t, false)

	f.at(job.StrandedBoundEntryGrace - time.Second)
	mustSync(t, f.b)
	f.pace(t, false)
	f.at(job.StrandedBoundEntryGrace)
	f.pace(t, true)
	candidate, _ := f.poll(t)
	if candidate == "" {
		t.Fatal("the paced open after the restart offered no candidate")
	}
	f.require(t, 1, "abandoned", 0)
	f.claim(t, candidate)
	f.require(t, 1, "abandoned", 1)
}

// An offer the browser may be driving stays held. Only a route_ended that is
// still the paper's newest report, and old enough, says otherwise.
func TestRouteEndedReleasesThePacingHoldUntilANewerReport(t *testing.T) {
	for _, kind := range []string{"browser.auth_pending", "browser.auth_returned", "browser.handoff_offered"} {
		t.Run(kind, func(t *testing.T) {
			f := newRouteEndedRetry(t)
			f.b.mu.Lock()
			f.b.offered[f.owner] = true
			f.b.mu.Unlock()
			if !f.b.PacingHeld(f.owner) {
				t.Fatal("the paper is not held during the hold")
			}
			f.at(job.StrandedBoundEntryGrace)
			if f.b.PacingHeld(f.owner) {
				t.Fatal("the paper is still held after the hold lapsed")
			}
			if err := f.jobs.RecordEvent(t.Context(), f.owner, kind, nil); err != nil {
				t.Fatal(err)
			}
			if !f.b.PacingHeld(f.owner) {
				t.Fatalf("%s did not end the exemption", kind)
			}
		})
	}
}
