// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/protocol"
)

// sharedSignInScene is one institution with a paper that holds its sign-in and
// two papers parked behind it, driven through real frames.
type sharedSignInScene struct {
	b                *Bridge
	jobs             *job.Store
	claimID          string
	owner            string
	dependent, third string
	depCandidate     string
	ownerBinding     string
	frames           int
	thirdCandidate   string
}

func newSharedSignInScene(t *testing.T) *sharedSignInScene {
	t.Helper()
	b, jobs, _, _ := newBridge(t)
	s := &sharedSignInScene{b: b, jobs: jobs, claimID: "claim-shared-sign-in"}
	s.owner = parkInstitutional(t, jobs, "shared-owner", handoffWork(), "")
	s.dependent = parkInstitutional(t, jobs, "shared-dependent", handoffWork(), "")
	s.third = parkInstitutional(t, jobs, "shared-third", handoffWork(), "")
	runSync(t, b, authClaimHello(t))
	seedAuthenticationClaimProfile(t, jobs, s.claimID)
	// Seeding revises the profile the hello created. Age that revision past
	// uncorrelatedEvidenceQuarantine, as in an institution configured before today.
	if _, err := jobs.S.DB().ExecContext(context.Background(),
		`UPDATE institution_profiles SET updated_at='2026-01-01T00:00:00.000000000Z'`); err != nil {
		t.Fatal(err)
	}
	ownerCandidate := explicitMaterializationCandidate(t, jobs, s.owner, "domain-shared-owner")
	s.depCandidate = explicitMaterializationCandidate(t, jobs, s.dependent, "domain-shared-dependent")
	s.thirdCandidate = explicitMaterializationCandidate(t, jobs, s.third, "domain-shared-third")
	granted, _ := runSync(t, b, inFrame(t, protocol.MsgAuthenticationClaimRequest, s.owner,
		protocol.AuthenticationClaimRequestPayload{
			RequestID: "shared-req", CandidateID: ownerCandidate,
			MaterializationKind: "browser_tab", Trigger: "automatic",
		}))
	if grant := authClaimResponse(t, granted); grant.Outcome != "open_new" {
		t.Fatalf("owner grant = %+v, want open_new", grant)
	}
	s.ownerBinding = bindCandidate(t, b, s.owner, ownerCandidate, "shared-owner", 4)
	s.send(t, protocol.MsgAuthPending, s.owner, map[string]any{})
	return s
}

func (s *sharedSignInScene) send(t *testing.T, typ, jobID string, payload any) []*protocol.BrowserMessage {
	t.Helper()
	msgs, _ := runSync(t, s.b, inFrame(t, typ, jobID, payload))
	return msgs
}

// nextAt gives each session frame its own time. inFrame reuses one msg_id, so
// two frames with one time are a replay, which the evidence table ignores.
func (s *sharedSignInScene) nextAt() string {
	s.frames++
	return time.Date(2026, 12, 1, 12, 0, s.frames, 0, time.UTC).Format(time.RFC3339)
}

// signInReturns sends what the extension sends when a sign-in completes: the
// job's auth_returned, then the uncorrelated session frame.
func (s *sharedSignInScene) signInReturns(t *testing.T, jobID string, elapsed int) []*protocol.BrowserMessage {
	t.Helper()
	msgs := s.send(t, protocol.MsgAuthReturned, jobID, map[string]any{"elapsed_ms": elapsed})
	return append(msgs, s.send(t, protocol.MsgSessionEvidence, "",
		map[string]any{"evidence": "auth_returned", "at": s.nextAt()})...)
}

func (s *sharedSignInScene) probeConfirms(t *testing.T) []*protocol.BrowserMessage {
	t.Helper()
	return s.send(t, protocol.MsgSessionEvidence, "",
		map[string]any{"evidence": "warm_verified", "at": s.nextAt()})
}

func (s *sharedSignInScene) openProbeWindow() {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	clear(s.b.lastSessionEvidenceAt)
}

func (s *sharedSignInScene) requireShared(t *testing.T, want bool) {
	t.Helper()
	profile, err := s.jobs.InstitutionProfileByConfiguredName(context.Background(), "default")
	if err != nil || profile == nil {
		t.Fatalf("profile: %v %v", profile, err)
	}
	lease, found, err := s.jobs.GetAuthenticationEntryLease(context.Background(), s.claimID)
	if err != nil || !found {
		t.Fatalf("lease found=%v err=%v", found, err)
	}
	if got := s.b.sharedSignInEvidence(context.Background(), lease, profile) != ""; got != want {
		t.Fatalf("sign-in shared = %v, want %v (lease %+v)", got, want, lease)
	}
}

// One sign-in carries the institution's other papers without any adapter
// reading an article: the resolver's own page confirms the session after the
// sign-in returned, and every parked paper is offered and binds its own tab.
func TestConfirmedSignInReleasesEveryParkedPaper(t *testing.T) {
	s := newSharedSignInScene(t)
	ctx := context.Background()

	msgs := s.signInReturns(t, s.owner, 60000)
	for range 2 {
		polled, _ := runSync(t, s.b)
		msgs = append(msgs, polled...)
	}
	if offersForJob(msgs, s.dependent)+offersForJob(msgs, s.third) != 0 {
		t.Fatalf("auth_returned alone released a parked paper: %v", msgs)
	}
	s.requireShared(t, false)

	// Seconds later, inside the window auth_returned's session frame opened.
	msgs = s.probeConfirms(t)
	polled, _ := runSync(t, s.b)
	msgs = append(msgs, polled...)
	if offersForJob(msgs, s.dependent) == 0 || offersForJob(msgs, s.third) == 0 {
		t.Fatalf("a confirmed sign-in left a parked paper unoffered: %v", msgs)
	}

	bindCandidate(t, s.b, s.dependent, s.depCandidate, "shared-dep", 9)
	bindCandidate(t, s.b, s.third, s.thirdCandidate, "shared-third", 10)
	lease, _, err := s.jobs.GetAuthenticationEntryLease(ctx, s.claimID)
	if err != nil || lease.HumanOwnerID != s.owner || lease.OwnerBindingID != s.ownerBinding || lease.EntitledAt != "" {
		t.Fatalf("lease after shared binds = %+v, %v; want the owner's, not marked entitled", lease, err)
	}
	for _, id := range []string{s.dependent, s.third} {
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

// A probe on its own never shares anything: received before the sign-in
// returned, it says nothing about that sign-in.
func TestProbeBeforeTheReturnSharesNothing(t *testing.T) {
	s := newSharedSignInScene(t)
	msgs := s.probeConfirms(t)
	msgs = append(msgs, s.signInReturns(t, s.owner, 60000)...)
	polled, _ := runSync(t, s.b)
	msgs = append(msgs, polled...)
	if offersForJob(msgs, s.dependent)+offersForJob(msgs, s.third) != 0 {
		t.Fatalf("a probe older than the sign-in released a parked paper: %v", msgs)
	}
	s.requireShared(t, false)
}

// The library's page can read signed in while the publisher route still asks
// for a sign-in. The first paper that meets such a page stops the sharing, so
// the institution shows one sign-in page and not one per paper. Only that
// paper's own return followed by a new probe shares again.
func TestSignInPageAfterSharingWithdrawsIt(t *testing.T) {
	s := newSharedSignInScene(t)
	s.signInReturns(t, s.owner, 60000)
	s.probeConfirms(t)
	s.requireShared(t, true)
	bindCandidate(t, s.b, s.dependent, s.depCandidate, "shared-wall", 9)

	s.send(t, protocol.MsgAuthPending, s.dependent, map[string]any{})
	s.requireShared(t, false)
	s.openProbeWindow()
	s.probeConfirms(t)
	s.requireShared(t, false)
	// An offer already sent may be refreshed, but the bind refuses a surface.
	claimed := s.send(t, protocol.MsgInstitutionalClaimRequest, s.third, protocol.InstitutionalClaimRequestPayload{
		RequestID: "shared-wall-third-claim", CandidateID: s.thirdCandidate, MaterializationKind: "browser_tab",
	})
	claim := firstOfType(claimed, protocol.MsgInstitutionalClaimResponse).Payload.(*protocol.InstitutionalClaimResponsePayload)
	if claim.Outcome == "claimed" {
		bound := s.send(t, protocol.MsgInstitutionalBindRequest, s.third, protocol.InstitutionalBindRequestPayload{
			RequestID: "shared-wall-third-bind", ClaimID: claim.ClaimID, BindingID: claim.BindingID, TabID: 10,
		})
		if got := firstOfType(bound, protocol.MsgInstitutionalBindResponse).Payload.(*protocol.InstitutionalBindResponsePayload); got.Outcome != "not_eligible" {
			t.Fatalf("bind while another paper is at a sign-in page = %+v, want not_eligible", got)
		}
	}

	s.signInReturns(t, s.dependent, 30000)
	s.requireShared(t, false)
	s.openProbeWindow()
	s.probeConfirms(t)
	s.requireShared(t, true)
}
