// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
)

// sharedSignInScene is a batch of papers on one library resolver, with the
// candidates the daemon mints itself (one safety domain for all of them),
// driven through real frames. owner is the paper the daemon offered first and
// holds the institution's sign-in.
type sharedSignInScene struct {
	b       *Bridge
	jobs    *job.Store
	owner   string
	waiting []string
	offers  map[string]string // job ID to offered candidate ID
	frames  int
}

// boundPaper is one paper's surface as the extension knows it.
type boundPaper struct {
	job   string
	claim protocol.InstitutionalClaimResponsePayload
	bind  protocol.InstitutionalBindResponsePayload
	tab   int64
}

func newSharedSignInScene(t *testing.T) *sharedSignInScene {
	t.Helper()
	ctx := context.Background()
	b, jobs, _, _ := newBridge(t)
	s := &sharedSignInScene{b: b, jobs: jobs, offers: map[string]string{}}
	runSync(t, b, authClaimHello(t))
	var ids []string
	for _, request := range []string{"shared-one", "shared-two", "shared-three"} {
		id := parkInstitutional(t, jobs, request, handoffWork(), "")
		row, err := jobs.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		// The daemon's own minting, so the domain is the production one. A
		// paper with a candidate the holder has seen never falls back to the
		// URL offer.
		if _, err := b.prepareMaterializationCandidate(ctx, *row); err != nil {
			t.Fatal(err)
		}
		b.materializationTracked[id] = true
		ids = append(ids, id)
	}
	for range 3 {
		s.collect(runSync(t, b))
	}
	if len(s.offers) != 1 {
		t.Fatalf("offers = %v, want one paper to hold the sign-in", s.offers)
	}
	for _, id := range ids {
		if _, offered := s.offers[id]; offered {
			s.owner = id
		} else {
			s.waiting = append(s.waiting, id)
		}
	}
	return s
}

func (s *sharedSignInScene) collect(msgs []*protocol.BrowserMessage, _ any) []*protocol.BrowserMessage {
	for _, m := range msgs {
		if m.Type == protocol.MsgInstitutionalCandidateOffer {
			s.offers[m.JobID] = m.Payload.(*protocol.InstitutionalCandidateOfferPayload).CandidateID
		}
	}
	return msgs
}

func (s *sharedSignInScene) send(t *testing.T, typ, jobID string, payload any) []*protocol.BrowserMessage {
	t.Helper()
	msgs, raw := runSync(t, s.b, inFrame(t, typ, jobID, payload))
	return s.collect(msgs, raw)
}

// candidate polls until the daemon has offered the paper.
func (s *sharedSignInScene) candidate(t *testing.T, jobID string) string {
	t.Helper()
	for range 4 {
		if id := s.offers[jobID]; id != "" {
			return id
		}
		s.collect(runSync(t, s.b))
	}
	t.Fatalf("%s was not offered", jobID)
	return ""
}

func (s *sharedSignInScene) bind(t *testing.T, jobID, candidateID string, tab int64) (boundPaper, string) {
	t.Helper()
	claimed := s.send(t, protocol.MsgInstitutionalClaimRequest, jobID, protocol.InstitutionalClaimRequestPayload{
		RequestID: "claim-" + jobID, CandidateID: candidateID, MaterializationKind: "browser_tab",
	})
	claim := *firstOfType(claimed, protocol.MsgInstitutionalClaimResponse).Payload.(*protocol.InstitutionalClaimResponsePayload)
	if claim.Outcome != "claimed" {
		t.Fatalf("claim = %+v", claim)
	}
	bound := s.send(t, protocol.MsgInstitutionalBindRequest, jobID, protocol.InstitutionalBindRequestPayload{
		RequestID: "bind-" + jobID, ClaimID: claim.ClaimID, BindingID: claim.BindingID, TabID: tab,
	})
	bind := *firstOfType(bound, protocol.MsgInstitutionalBindResponse).Payload.(*protocol.InstitutionalBindResponsePayload)
	return boundPaper{job: jobID, claim: claim, bind: bind, tab: tab}, bind.Outcome
}

func (s *sharedSignInScene) route(t *testing.T, p boundPaper) protocol.InstitutionalRouteResponsePayload {
	t.Helper()
	msgs := s.send(t, protocol.MsgInstitutionalRouteRequest, p.job, protocol.InstitutionalRouteRequestPayload{
		RequestID: "route-" + p.job, ClaimID: p.claim.ClaimID, BindingID: p.claim.BindingID,
		InstitutionalRequestID: "effect-" + p.job,
	})
	return *firstOfType(msgs, protocol.MsgInstitutionalRouteResponse).Payload.(*protocol.InstitutionalRouteResponsePayload)
}

// open takes an offered paper through bind, route and the browser's
// navigation: its article tab then stays open.
func (s *sharedSignInScene) open(t *testing.T, jobID string, tab int64) boundPaper {
	t.Helper()
	p, outcome := s.bind(t, jobID, s.candidate(t, jobID), tab)
	if outcome != "bound" {
		t.Fatalf("bind of %s = %+v", jobID, p.bind)
	}
	route := s.route(t, p)
	if route.Outcome != "issued" {
		t.Fatalf("route of %s = %+v", jobID, route)
	}
	msgs := s.send(t, protocol.MsgInstitutionalNavigatedRequest, jobID, protocol.InstitutionalNavigatedRequestPayload{
		RequestID: "navigated-" + jobID, ClaimID: p.claim.ClaimID, BindingID: p.claim.BindingID,
		RouteIssuanceOrdinal: route.RouteIssuanceOrdinal, EffectOrdinal: route.EffectOrdinal,
		InstitutionalRequestID: route.InstitutionalRequestID, TabID: tab,
	})
	ack := firstOfType(msgs, protocol.MsgInstitutionalNavigatedResponse).Payload.(*protocol.InstitutionalNavigatedResponsePayload)
	if ack.Outcome != "acknowledged" {
		t.Fatalf("navigated %s = %+v", jobID, ack)
	}
	return p
}

func (s *sharedSignInScene) evidence(t *testing.T, kind string, observed time.Time) {
	t.Helper()
	s.send(t, protocol.MsgSessionEvidence, "", map[string]any{
		"evidence": kind, "at": observed.UTC().Format(time.RFC3339Nano),
		"origin_hint": "https://openurl.example.edu",
	})
}

// signIn sends what the extension sends around one sign-in of a paper: the
// wall, the return, and the uncorrelated session frame.
func (s *sharedSignInScene) signIn(t *testing.T, jobID string) {
	t.Helper()
	s.send(t, protocol.MsgAuthPending, jobID, map[string]any{})
	s.frames++
	s.send(t, protocol.MsgAuthReturned, jobID, map[string]any{"elapsed_ms": 1000 + s.frames})
	s.evidence(t, "auth_returned", time.Now())
}

func (s *sharedSignInScene) requireShared(t *testing.T, want bool) {
	t.Helper()
	profile, err := s.jobs.InstitutionProfileByConfiguredName(context.Background(), "default")
	if err != nil || profile == nil {
		t.Fatalf("profile: %v %v", profile, err)
	}
	if got := s.b.sharedSignInEvidence(context.Background(), profile) != ""; got != want {
		t.Fatalf("sign-in shared = %v, want %v", got, want)
	}
}

// confirmed is the scene after the owner signed in and the resolver's own page
// confirmed it, with the owner's article tab still open.
func confirmedSharedSignInScene(t *testing.T) *sharedSignInScene {
	t.Helper()
	s := newSharedSignInScene(t)
	s.open(t, s.owner, 4)
	s.signIn(t, s.owner)
	s.evidence(t, "warm_verified", time.Now())
	s.requireShared(t, true)
	return s
}

func TestSharedBindDoesNotCreateAPacedLoginWait(t *testing.T) {
	s := confirmedSharedSignInScene(t)
	paper := s.open(t, s.waiting[0], 5)
	gate, found, err := s.b.authenticationClaimCurrentGateOccurrence(t.Context(), paper.bind.AuthenticationClaimID)
	if err != nil || !found || gate.ID != paper.bind.GateOccurrenceID || gate.DetailJSON != job.SharedLoginGateDetail {
		t.Fatalf("shared bind occurrence = %+v, found=%v err=%v", gate, found, err)
	}
}

// One sign-in carries the institution's other papers on the same resolver route
// without any adapter reading an article, while the first paper's tab is open.
func TestConfirmedSignInReleasesEveryParkedPaperOnOneRoute(t *testing.T) {
	s := newSharedSignInScene(t)
	ctx := context.Background()
	s.open(t, s.owner, 4)
	s.signIn(t, s.owner)
	for range 3 {
		s.collect(runSync(t, s.b))
	}
	if len(s.offers) != 1 {
		t.Fatalf("auth_returned alone released a parked paper: %v", s.offers)
	}
	s.requireShared(t, false)

	s.evidence(t, "warm_verified", time.Now())
	domains := map[string]bool{}
	for i, id := range append([]string{s.owner}, s.waiting...) {
		if id != s.owner {
			s.open(t, id, int64(10+i))
		}
		candidate, err := s.jobs.GetBrowserCandidate(ctx, s.offers[id])
		if err != nil {
			t.Fatal(err)
		}
		domains[candidate.SafetyDomainID] = true
	}
	if len(domains) != 1 {
		t.Fatalf("safety domains = %v, want one resolver route", domains)
	}
	for _, id := range s.waiting {
		events, err := s.jobs.Events(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		shared := 0
		for _, event := range events {
			if event["kind"] == job.SignInSharedEvent {
				shared++
				if detail, _ := event["detail"].(map[string]any); detail["evidence"] != job.SignInSharedBySessionConfirmed {
					t.Fatalf("shared sign-in detail = %v", detail)
				}
			}
		}
		if shared != 1 {
			t.Fatalf("%s has %d %s events, want 1", id, shared, job.SignInSharedEvent)
		}
	}
}

// A check that read the page before the sign-in returned says nothing about
// that sign-in, however late it arrives, and does not hold back the check that
// follows it within the same minute.
func TestDelayedProbeConfirmsNothingAndTheNextOneDoes(t *testing.T) {
	s := newSharedSignInScene(t)
	s.open(t, s.owner, 4)
	before := time.Now()
	s.signIn(t, s.owner)
	s.evidence(t, "warm_verified", before)
	s.requireShared(t, false)
	s.evidence(t, "warm_verified", time.Now())
	s.requireShared(t, true)
}

// A sign-out withdraws the sharing before a bound paper gets its route: one
// paper takes the free sign-in and the others get no page to sign in on.
func TestSignOutBeforeTheRouteIsIssuedLeavesOneSignIn(t *testing.T) {
	s := confirmedSharedSignInScene(t)
	ctx := context.Background()
	first, outcome := s.bind(t, s.waiting[0], s.candidate(t, s.waiting[0]), 10)
	if outcome != "bound" {
		t.Fatalf("bind = %+v", first.bind)
	}
	// Both offers can be in the browser before either claims.
	second := explicitBind(t, s, s.waiting[1], 11)

	s.evidence(t, "signed_out", time.Now())
	s.requireShared(t, false)
	if route := s.route(t, first); route.Outcome != "issued" {
		t.Fatalf("first route after the sign-out = %+v, want the one new sign-in", route)
	}
	if route := s.route(t, second); route.Outcome != "not_eligible" {
		t.Fatalf("second route after the sign-out = %+v, want not_eligible", route)
	}
	candidate, err := s.jobs.GetBrowserCandidate(ctx, second.claim.CandidateID)
	if err != nil || candidate.Status != "eligible" {
		t.Fatalf("refused candidate = %+v, %v; want eligible again", candidate, err)
	}
}

// explicitBind claims and binds a paper from its durable candidate.
func explicitBind(t *testing.T, s *sharedSignInScene, jobID string, tab int64) boundPaper {
	t.Helper()
	ctx := context.Background()
	attempt, err := s.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := s.jobs.CurrentBrowserCandidateForJob(ctx, jobID, attempt)
	if err != nil || candidate == nil {
		t.Fatalf("candidate = %v, %v", candidate, err)
	}
	p, outcome := s.bind(t, jobID, candidate.ID, tab)
	if outcome != "bound" {
		t.Fatalf("bind = %+v", p.bind)
	}
	return p
}

// A paper that meets a sign-in page stops the sharing. Closing its tab lets the
// next waiting paper take over, although the first paper's tab is still open.
func TestDependentClosedAtTheSignInWallReleasesTheQueue(t *testing.T) {
	s := confirmedSharedSignInScene(t)
	dependent := s.open(t, s.waiting[0], 10)
	s.send(t, protocol.MsgAuthPending, dependent.job, map[string]any{})
	s.requireShared(t, false)
	// A check of the library's page does not answer the publisher's wall.
	s.evidence(t, "warm_verified", time.Now())
	s.requireShared(t, false)
	third := s.waiting[1]
	delete(s.offers, third) // an offer from while the sign-in was still shared
	s.collect(runSync(t, s.b))
	if s.offers[third] != "" {
		t.Fatalf("a paper was offered behind a standing sign-in page")
	}

	generation := s.b.arbitration.generation()
	closed := s.send(t, protocol.MsgClaimObservation, dependent.job, protocol.ClaimObservationPayload{
		RequestID: "closed-dependent", AuthenticationClaimID: dependent.bind.AuthenticationClaimID,
		BindingID: dependent.claim.BindingID, BrowserHolderGeneration: generation,
		GateOccurrenceID: dependent.bind.GateOccurrenceID,
		ObservationID:    "owner-closed-" + strconv.FormatInt(generation, 10), EventOrdinal: 1, EventKind: "owner_closed",
	})
	if ack := claimObservationAckPayload(t, closed); ack.Outcome != "applied" {
		t.Fatalf("owner_closed = %+v", ack)
	}
	s.requireShared(t, true)
	delete(s.offers, third)
	s.open(t, third, 11)
}

// An explicit open of a waiting paper opens that paper when the paper that
// signed in waits for nothing, confirmed or not.
func TestExplicitOpenOpensTheRequestedPaper(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(strconv.FormatBool(confirmed), func(t *testing.T) {
			s := newSharedSignInScene(t)
			s.open(t, s.owner, 4)
			s.signIn(t, s.owner)
			if confirmed {
				s.evidence(t, "warm_verified", time.Now())
			}
			requested := s.waiting[0]
			ctx := context.Background()
			attempt, err := s.jobs.MaterializationAttemptRevision(ctx, requested)
			if err != nil {
				t.Fatal(err)
			}
			candidate, err := s.jobs.CurrentBrowserCandidateForJob(ctx, requested, attempt)
			if err != nil {
				t.Fatal(err)
			}
			msgs := s.send(t, protocol.MsgAuthenticationClaimRequest, requested, protocol.AuthenticationClaimRequestPayload{
				RequestID: "explicit-shared", CandidateID: candidate.ID,
				MaterializationKind: "browser_tab", Trigger: "explicit",
			})
			if got := authClaimResponse(t, msgs); got.Outcome != "open_new" {
				t.Fatalf("explicit open = %+v, want open_new", got)
			}
		})
	}
}

// An extension says it can report a sign-out; only then does the daemon ask.
func TestSignOutReportIsAskedOnlyOfAPeerThatOffersIt(t *testing.T) {
	for _, offered := range []bool{false, true} {
		b, _, _, _ := newBridge(t)
		var features []string
		if offered {
			features = []string{sessionSignOutFeature}
		}
		msgs, _ := runSync(t, b, helloWithFeatures(t, WideHelloAckMinExtensionVersion, features...))
		ack := firstOfType(msgs, protocol.MsgHelloAck).Payload.(*protocol.HelloAckPayload)
		if got := slices.Contains(ack.Features, sessionSignOutFeature); got != offered {
			t.Fatalf("offered=%v advertised=%v", offered, got)
		}
	}
}
