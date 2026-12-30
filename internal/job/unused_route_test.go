// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"testing"
	"time"

	"papio/internal/store"
)

func issueUnusedRoute(t *testing.T, js *Store) (InstitutionalEffectPermitAcquireInput, EffectPermitIdentity) {
	t.Helper()
	ctx := context.Background()
	jobID, candidateID := permitInstitutionalJob(t, js, "unused")
	lease := time.Now().Add(time.Minute)
	claim, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
		CandidateID: candidateID, JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
		MaterializationKind: "browser_tab", BrowserHolderGeneration: 3, LeaseUntil: lease,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := js.BindMaterialization(ctx, claim.ID, claim.BindingID, 3, 1, 9); err != nil {
		t.Fatal(err)
	}
	in := InstitutionalEffectPermitAcquireInput{
		JobID: jobID, ClaimID: claim.ID, BindingID: claim.BindingID, SafetyDomainID: "domain",
		InstitutionalRequestID: "first", JobAttemptRevision: 1, BrowserHolderGeneration: 3,
		LeaseUntil: lease, Authorization: EffectPermitEvent{Kind: "browser.institutional_effect_authorized"},
	}
	if _, outcome, err := js.AcquireInstitutionalEffectPermit(ctx, in); err != nil || outcome != Acquired {
		t.Fatalf("issue: %s, %v", outcome, err)
	}
	return in, EffectPermitIdentity{Kind: Institutional, JobID: jobID, ClaimID: claim.ID,
		BindingID: claim.BindingID, EffectOrdinal: 1, InstitutionalRequestID: in.InstitutionalRequestID}
}

func TestReturnUnusedInstitutionalRoute(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	in, id := issueUnusedRoute(t, js)
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); err != nil {
		t.Fatal(err)
	}
	claim, err := js.GetMaterializationClaim(ctx, id.ClaimID)
	if err != nil || claim == nil || claim.Phase != "bound" || claim.TabID != 9 || claim.EffectOrdinal != 1 || claim.RouteIssuanceOrdinal != 1 {
		t.Fatalf("returned claim=%+v err=%v", claim, err)
	}
	// A lost response can be repeated while another job owns the global lane.
	peer := driveIdentity(permitJob(t, js, "peer"), "peer-drive", 0, "generic")
	acquireDrive(t, js, peer, "other-domain", time.Now().Add(time.Minute))
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := js.SettleEffectPermit(ctx, EffectPermitSettleInput{Identity: peer}); err != nil || outcome != Applied {
		t.Fatalf("peer settlement: %s, %v", outcome, err)
	}
	for _, ordinal := range []int64{0, 1} {
		in.ExpectedEffectOrdinal = ordinal
		if p, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); p != nil || out != Stale || !errors.Is(err, ErrEffectPermitStale) {
			t.Fatalf("reused request at ordinal %d: permit=%+v outcome=%s err=%v", ordinal, p, out, err)
		}
	}
	if _, err := js.IssueMaterializationRoute(ctx, id.ClaimID, id.BindingID, 3, 1); !errors.Is(err, ErrMaterializationStale) {
		t.Fatalf("permitless reissue: %v", err)
	}
	in.InstitutionalRequestID = "second"
	fresh, out, err := js.AcquireInstitutionalEffectPermit(ctx, in)
	if err != nil || out != Acquired || fresh == nil || fresh.EffectOrdinal == nil || *fresh.EffectOrdinal != 2 {
		t.Fatalf("fresh permit=%+v outcome=%s err=%v", fresh, out, err)
	}
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
		t.Fatalf("late return after reissue: %v", err)
	}
	// A delayed, conflicting acknowledgement must not spend the next route.
	late, outcome, err := js.SettleEffectPermit(ctx, EffectPermitSettleInput{
		Identity: id, CurrentBrowserHolderGeneration: 3,
		Navigation: &EffectPermitNavigationFence{ClaimID: id.ClaimID, BindingID: id.BindingID, RouteIssuanceOrdinal: 1, TabID: 9},
		RequiredEvents: []EffectPermitEvent{{Kind: "browser.institutional_effect_result", Detail: map[string]any{
			"claim_id": id.ClaimID, "binding_id": id.BindingID, "institutional_request_id": "first",
			"effect_ordinal": 1, "route_issuance_ordinal": 1, "tab_id": 9, "outcome": "acknowledged",
		}}},
	})
	if err != nil || outcome != EffectPermitSettleDuplicate || late == nil || late.CurrentAtSettlement {
		t.Fatalf("late navigation: %+v, %s, %v", late, outcome, err)
	}
	claim, err = js.GetMaterializationClaim(ctx, id.ClaimID)
	if err != nil || claim == nil || claim.Phase != "route_issued" || claim.RouteIssuanceOrdinal != 2 || claim.EffectOrdinal != 2 {
		t.Fatalf("fresh claim=%+v err=%v", claim, err)
	}
	var results int
	var result string
	if err := js.S.DB().QueryRowContext(ctx, `SELECT count(*), COALESCE(min(json_extract(detail_json,'$.outcome')),'')
		FROM events WHERE job_id=? AND kind='browser.institutional_effect_result'`, id.JobID).Scan(&results, &result); err != nil {
		t.Fatal(err)
	}
	if results != 1 || result != "unused" {
		t.Fatalf("first result changed: count=%d outcome=%s", results, result)
	}
	if live, err := js.LiveEffectPermit(ctx); err != nil || live == nil || live.ID != fresh.ID {
		t.Fatalf("fresh permit lost: %+v, %v", live, err)
	}
}

func TestUnusedRouteRequiresDurableProof(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	in, id := issueUnusedRoute(t, js)
	if _, err := js.S.DB().ExecContext(ctx, `CREATE TRIGGER refuse_result BEFORE INSERT ON events
		WHEN NEW.kind='browser.institutional_effect_result' BEGIN SELECT RAISE(ABORT,'failed result'); END`); err != nil {
		t.Fatal(err)
	}
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); err == nil {
		t.Fatal("accepted a return without its result")
	}
	if p, err := js.LiveEffectPermit(ctx); err != nil || p == nil || p.Status != Held {
		t.Fatalf("failed return lost occupancy: %+v, %v", p, err)
	}
	if _, err := js.S.DB().ExecContext(ctx, `DROP TRIGGER refuse_result`); err != nil {
		t.Fatal(err)
	}
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); err != nil {
		t.Fatal(err)
	}
	if err := js.BindMaterialization(ctx, id.ClaimID, id.BindingID, 3, 1, 10); err != nil {
		t.Fatal(err)
	}
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); err != nil {
		t.Fatalf("exact replay on the same bound ordinal: %v", err)
	}
	// The current tab is not the tab in the original receipt.
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 10); !errors.Is(err, ErrEffectPermitStale) {
		t.Fatalf("changed receipt: %v", err)
	}
	if err := js.RecordEvent(ctx, id.JobID, "browser.institutional_effect_result", map[string]any{
		"claim_id": id.ClaimID, "binding_id": id.BindingID, "effect_ordinal": 1,
		"institutional_request_id": id.InstitutionalRequestID, "outcome": "acknowledged",
	}); err != nil {
		t.Fatal(err)
	}
	in.ExpectedEffectOrdinal, in.InstitutionalRequestID = 1, "second"
	if _, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); out != Stale || !errors.Is(err, ErrEffectPermitStale) {
		t.Fatalf("reissued disputed route: %s, %v", out, err)
	}
	if expired, err := js.ReconcileMaterializationClaims(ctx, in.LeaseUntil.Add(time.Second)); err != nil || len(expired) != 0 {
		t.Fatalf("retired disputed route: %+v, %v", expired, err)
	}
}

func TestReturnUnusedInstitutionalRouteFences(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	_, id := issueUnusedRoute(t, js)
	for _, field := range []string{"job", "claim", "binding", "request", "effect", "generation", "route", "tab"} {
		other := id
		generation, route, tab := int64(3), int64(1), int64(9)
		switch field {
		case "job":
			other.JobID += "-other"
		case "claim":
			other.ClaimID += "-other"
		case "binding":
			other.BindingID += "-other"
		case "request":
			other.InstitutionalRequestID += "-other"
		case "effect":
			other.EffectOrdinal++
		case "generation":
			generation++
		case "route":
			route++
		case "tab":
			tab++
		}
		if err := js.ReturnUnusedInstitutionalRoute(ctx, other, generation, route, tab); !errors.Is(err, ErrEffectPermitStale) {
			t.Fatalf("wrong %s: %v", field, err)
		}
	}
	if _, err := js.AbandonStaleMaterializations(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
		t.Fatalf("fenced generation: %v", err)
	}
	if live, err := js.LiveEffectPermit(ctx); err != nil || live == nil || live.Status != Held {
		t.Fatalf("invalid return freed the lane: %+v, %v", live, err)
	}
}

func TestUnusedRouteRequiresOriginalTab(t *testing.T) {
	ctx := t.Context()
	js := testStore(t)
	in, id := issueUnusedRoute(t, js)
	if err := js.BindMaterialization(ctx, id.ClaimID, id.BindingID, 3, 1, 10); err != nil {
		t.Fatal(err)
	}
	if _, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); out != Stale || !errors.Is(err, ErrEffectPermitStale) {
		t.Fatalf("delivered the held route to a replacement tab: %s, %v", out, err)
	}
	if _, err := js.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET lease_until=created_at WHERE id=?`, id.ClaimID); err != nil {
		t.Fatal(err)
	}
	for _, generation := range []int64{3, 4} {
		if err := js.ReturnUnusedInstitutionalRoute(ctx, id, generation, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
			t.Fatalf("expired replacement binding, generation %d: %v", generation, err)
		}
		if live, err := js.LiveEffectPermit(ctx); err != nil || live == nil || live.Status != Held {
			t.Fatalf("changed tab or unconfirmed holder released the permit: %+v, %v", live, err)
		}
	}
	for _, generation := range []int64{3, 4} {
		if generation == 4 {
			if _, err := js.AbandonStaleMaterializations(ctx, generation); err != nil {
				t.Fatal(err)
			}
		}
		if err := js.ReturnUnusedInstitutionalRoute(ctx, id, generation, 1, 10); !errors.Is(err, ErrEffectPermitStale) {
			t.Fatalf("generation %d replacement tab return: %v", generation, err)
		}
		if live, err := js.LiveEffectPermit(ctx); err != nil || live == nil || live.Status != Held {
			t.Fatalf("replacement tab released the permit: %+v, %v", live, err)
		}
	}
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 4, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
		t.Fatalf("original tab cleanup: %v", err)
	}
	if live, err := js.LiveEffectPermit(ctx); err != nil || live != nil {
		t.Fatalf("original receipt failed to release the permit: %+v, %v", live, err)
	}
	claim, err := js.GetMaterializationClaim(ctx, id.ClaimID)
	if err != nil || claim == nil || claim.TabID != 10 || claim.Phase != "route_issued" {
		t.Fatalf("cleanup changed the replacement tab: %+v, %v", claim, err)
	}
}

func TestUnusedRouteHistoricalCleanup(t *testing.T) {
	for _, reason := range []string{
		"closed handoff", "cancelled job", "reconnect", "reconnect after empty observation",
		"expired claim", "expired permit", "expired permit after empty observation",
	} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			js := testStore(t)
			in, id := issueUnusedRoute(t, js)
			generation := in.BrowserHolderGeneration
			switch reason {
			case "expired claim":
				if _, err := js.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET lease_until=created_at WHERE id=?`, id.ClaimID); err != nil {
					t.Fatal(err)
				}
			case "expired permit", "expired permit after empty observation":
				if _, err := js.S.DB().ExecContext(ctx, `UPDATE effect_permits SET lease_until=created_at WHERE claim_id=?`, id.ClaimID); err != nil {
					t.Fatal(err)
				}
			case "closed handoff":
				if _, err := js.S.DB().ExecContext(ctx, `UPDATE human_actions SET status='resolved' WHERE job_id=?`, id.JobID); err != nil {
					t.Fatal(err)
				}
				// A new open action is not authority for the old receipt.
				if _, err := js.OpenHumanAction(ctx, id.JobID, "openurl_handoff", "another handoff", Access(true, "paywall")); err != nil {
					t.Fatal(err)
				}
			case "cancelled job":
				if err := js.Cancel(ctx, id.JobID, TerminalReasonCancelledByUser); err != nil {
					t.Fatal(err)
				}
			default:
				generation++
				if _, err := js.AbandonStaleMaterializations(ctx, generation); err != nil {
					t.Fatal(err)
				}
			}
			p, err := js.LiveEffectPermit(ctx)
			if err != nil || p == nil || p.Status != Held {
				t.Fatalf("lost permit without proof: %+v, %v", p, err)
			}
			if reason == "reconnect after empty observation" || reason == "expired permit after empty observation" {
				p, err = js.ReconcileEffectPermit(ctx, EffectPermitObservation{PermitID: p.ID, BrowserHolderGeneration: generation})
				if err != nil || p == nil || p.Status != UnknownCompletion {
					t.Fatalf("empty observation: %+v, %v", p, err)
				}
			}
			if err := js.ReturnUnusedInstitutionalRoute(ctx, id, generation, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("historical cleanup: %v", err)
			}
			if got, err := js.GetEffectPermit(ctx, p.ID); err != nil || got == nil || got.Status != Settled {
				t.Fatalf("historical permit: %+v, %v", got, err)
			}
			if _, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); out != Stale || !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("replayed historical request: %s, %v", out, err)
			}
			in.ExpectedEffectOrdinal, in.InstitutionalRequestID = 1, "new-request"
			if _, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); out != Stale || !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("rearmed historical claim: %s, %v", out, err)
			}
			if _, err := js.IssueMaterializationRoute(ctx, id.ClaimID, id.BindingID, 3, 1); !errors.Is(err, ErrMaterializationStale) {
				t.Fatalf("permitless replay: %v", err)
			}
			if err := js.AcknowledgeMaterializationNavigation(ctx, id.ClaimID, id.BindingID, 3, 1, 9); !errors.Is(err, ErrMaterializationStale) {
				t.Fatalf("permitless navigation: %v", err)
			}
			peer := driveIdentity(permitJob(t, js, "peer"), "peer-drive", 0, "generic")
			next := acquireDrive(t, js, peer, "domain", time.Now().Add(time.Minute))
			if err := js.ReturnUnusedInstitutionalRoute(ctx, id, generation, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("historical replay: %v", err)
			}
			if live, err := js.LiveEffectPermit(ctx); err != nil || live == nil || live.ID != next.ID {
				t.Fatalf("historical replay released the peer: %+v, %v", live, err)
			}
			claim, err := js.GetMaterializationClaim(ctx, id.ClaimID)
			if err != nil || claim == nil || claim.Phase != "route_issued" || claim.EffectOrdinal != 1 || claim.RouteIssuanceOrdinal != 1 {
				t.Fatalf("historical cleanup changed the claim: %+v, %v", claim, err)
			}
			var count int
			var outcome string
			if err := js.S.DB().QueryRowContext(ctx, `SELECT count(*), min(json_extract(detail_json,'$.outcome'))
				FROM events WHERE job_id=? AND kind='browser.institutional_effect_result'`, id.JobID).Scan(&count, &outcome); err != nil {
				t.Fatal(err)
			}
			if count != 1 || outcome != "unused" {
				t.Fatalf("historical results: %d, %q", count, outcome)
			}
		})
	}
}

func TestReturnUnusedInstitutionalRouteRejectsLostAuthority(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, mutation string }{
		{"attempt", `INSERT INTO events(job_id,at,kind,detail_json) SELECT job_id,created_at,'job.retry_requested','{}' FROM effect_permits`},
		{"missing issue tab", `UPDATE events SET detail_json=json_remove(detail_json,'$.tab_id')
			WHERE kind='browser.institutional_effect_authorized'`},
		{"wrong issue ordinal", `UPDATE events SET detail_json=json_set(detail_json,'$.route_issuance_ordinal',2)
			WHERE kind='browser.institutional_effect_authorized'`},
		{"disputed issue", `INSERT INTO events(job_id,at,kind,detail_json)
			SELECT job_id,at,kind,json_set(detail_json,'$.tab_id',10) FROM events WHERE kind='browser.institutional_effect_authorized'`},
		{"candidate", `UPDATE browser_candidates SET status='suppressed'`},
		{"domain", `UPDATE browser_candidates SET safety_domain_id='changed'`},
		{"profile", `UPDATE institution_profiles SET revision=revision+1`},
		{"expired disputed permit", `UPDATE effect_permits SET lease_until=created_at;
			INSERT INTO events(job_id,at,kind,detail_json)
			SELECT job_id,created_at,'browser.institutional_effect_result',json_object('institutional_request_id',institutional_request_id,
			'outcome','acknowledged') FROM effect_permits`},
		{"navigated", `UPDATE materialization_claims SET phase='navigated'`},
		{"disputed", `INSERT INTO events(job_id,at,kind,detail_json)
			SELECT job_id,created_at,'browser.institutional_effect_result',json_object('claim_id',claim_id,
			'binding_id',binding_id,'effect_ordinal',effect_ordinal,'institutional_request_id',institutional_request_id,
			'outcome','acknowledged') FROM effect_permits`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			js := testStore(t)
			_, id := issueUnusedRoute(t, js)
			if _, err := js.S.DB().ExecContext(ctx, tc.mutation); err != nil {
				t.Fatal(err)
			}
			if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("return: %v", err)
			}
			if _, err := js.AbandonStaleMaterializations(ctx, 4); err != nil {
				t.Fatal(err)
			}
			if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 4, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("historical return: %v", err)
			}
			if live, err := js.LiveEffectPermit(ctx); err != nil || live == nil || live.Status != Held {
				t.Fatalf("lost permit: %+v, %v", live, err)
			}
		})
	}
}

func TestUnusedRouteCannotClearReconciledDispatch(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	in, id := issueUnusedRoute(t, js)
	p, err := js.LiveEffectPermit(ctx)
	if err != nil || p == nil {
		t.Fatalf("live permit=%+v err=%v", p, err)
	}
	for _, dispatched := range []bool{false, true} {
		if _, err := js.ReconcileEffectPermit(ctx, EffectPermitObservation{
			PermitID: p.ID, BrowserHolderGeneration: 3, Dispatched: dispatched,
		}); err != nil {
			t.Fatal(err)
		}
		if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
			t.Fatalf("dispatched=%t return: %v", dispatched, err)
		}
		if _, outcome, err := js.AcquireInstitutionalEffectPermit(ctx, in); outcome == Acquired || (err != nil && !errors.Is(err, ErrEffectPermitStale)) {
			t.Fatalf("dispatched=%t replay: %s, %v", dispatched, outcome, err)
		}
	}
	if _, err := js.AbandonStaleMaterializations(ctx, 4); err != nil {
		t.Fatal(err)
	}
	// A later empty observation cannot erase the previous dispatch.
	if _, err := js.ReconcileEffectPermit(ctx, EffectPermitObservation{PermitID: p.ID, BrowserHolderGeneration: 4}); err != nil {
		t.Fatal(err)
	}
	if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 4, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
		t.Fatalf("historical dispatch: %v", err)
	}
	if live, err := js.LiveEffectPermit(ctx); err != nil || live == nil || live.ID != p.ID {
		t.Fatalf("historical return cleared dispatch: %+v, %v", live, err)
	}
}

func TestUnusedRouteHistoricalExpiry(t *testing.T) {
	for _, mode := range []string{"expired claim", "expired permit", "disputed", "later issue"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			js := testStore(t)
			in, id := issueUnusedRoute(t, js)
			if _, err := js.S.DB().ExecContext(ctx, `UPDATE effect_permits SET lease_until=created_at WHERE claim_id=?`, id.ClaimID); err != nil {
				t.Fatal(err)
			}
			if mode == "expired claim" {
				if _, err := js.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET lease_until=created_at WHERE id=?`, id.ClaimID); err != nil {
					t.Fatal(err)
				}
				if rows, err := js.ReconcileMaterializationClaims(ctx, time.Now()); err != nil || len(rows) != 0 {
					t.Fatalf("expired before receipt: %+v, %v", rows, err)
				}
			}
			if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("historical return: %v", err)
			}
			if mode != "expired claim" {
				if rows, err := js.ReconcileMaterializationClaims(ctx, time.Now()); err != nil || len(rows) != 0 {
					t.Fatalf("retired live claim: %+v, %v", rows, err)
				}
			}
			switch mode {
			case "disputed":
				if err := js.RecordEvent(ctx, id.JobID, "browser.institutional_effect_result", map[string]any{
					"institutional_request_id": id.InstitutionalRequestID, "outcome": "acknowledged",
				}); err != nil {
					t.Fatal(err)
				}
			case "later issue":
				if _, err := js.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET route_issuance_ordinal=2 WHERE id=?`, id.ClaimID); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := js.ReconcileMaterializationClaims(ctx, in.LeaseUntil.Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if mode == "disputed" || mode == "later issue" {
				if len(rows) != 0 {
					t.Fatalf("retired without uncontested proof: %+v", rows)
				}
				return
			}
			if len(rows) != 1 || rows[0].ID != id.ClaimID || rows[0].Phase != "route_issued" {
				t.Fatalf("expired claims: %+v", rows)
			}
			next, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
				CandidateID: rows[0].CandidateID, JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
				MaterializationKind: "browser_tab", BrowserHolderGeneration: 3, LeaseUntil: time.Now().Add(time.Minute),
			})
			if err != nil || next == nil || next.ID == id.ClaimID || next.BindingID == id.BindingID {
				t.Fatalf("replacement: %+v, %v", next, err)
			}
			if err := js.BindMaterialization(ctx, next.ID, next.BindingID, 3, 1, 10); err != nil {
				t.Fatal(err)
			}
			in.ExpectedEffectOrdinal, in.InstitutionalRequestID = 1, "another"
			if _, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); out != Stale || !errors.Is(err, ErrEffectPermitStale) {
				t.Fatalf("reissued old binding: %s, %v", out, err)
			}
			in.ClaimID, in.BindingID, in.ExpectedEffectOrdinal = next.ID, next.BindingID, 0
			if _, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); err != nil || out != Acquired {
				t.Fatalf("replacement permit: %s, %v", out, err)
			}
			if old, err := js.GetMaterializationClaim(ctx, id.ClaimID); err != nil || old == nil || old.Phase != "abandoned" {
				t.Fatalf("restored old claim: %+v, %v", old, err)
			}
		})
	}
}

func TestUnusedRouteRetirement(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"refusal", "expiry", "inline expiry", "second effect"} {
		t.Run(mode, func(t *testing.T) {
			js := testStore(t)
			in, id := issueUnusedRoute(t, js)
			if err := js.ReturnUnusedInstitutionalRoute(ctx, id, 3, 1, 9); err != nil {
				t.Fatal(err)
			}
			claim, err := js.GetMaterializationClaim(ctx, id.ClaimID)
			if err != nil || claim == nil {
				t.Fatalf("claim: %+v, %v", claim, err)
			}
			switch mode {
			case "refusal":
				if err := js.ReleaseUnroutedMaterializationClaim(ctx, id.ClaimID, claim.CandidateID); err != nil {
					t.Fatal(err)
				}
			case "inline expiry":
				if _, err := js.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET lease_until=? WHERE id=?`,
					store.FormatTime(time.Now().Add(-time.Minute)), id.ClaimID); err != nil {
					t.Fatal(err)
				}
			case "second effect":
				in.ExpectedEffectOrdinal, in.InstitutionalRequestID = 1, "second"
				if _, out, err := js.AcquireInstitutionalEffectPermit(ctx, in); err != nil || out != Acquired {
					t.Fatalf("second permit: %s, %v", out, err)
				}
				id.EffectOrdinal, id.InstitutionalRequestID = 2, "second"
				if _, _, err := js.SettleEffectPermit(ctx, EffectPermitSettleInput{Identity: id}); err != nil {
					t.Fatal(err)
				}
				if expired, err := js.ReconcileMaterializationClaims(ctx, in.LeaseUntil.Add(time.Second)); err != nil || len(expired) != 0 {
					t.Fatalf("unused first route hid a spent route: %+v, %v", expired, err)
				}
				return
			case "expiry":
				if expired, err := js.ReconcileMaterializationClaims(ctx, in.LeaseUntil.Add(time.Second)); err != nil || len(expired) != 1 || expired[0].ID != id.ClaimID {
					t.Fatalf("expired: %+v, %v", expired, err)
				}
			}
			next, err := js.ClaimMaterialization(ctx, MaterializationClaimInput{
				CandidateID: claim.CandidateID, JobAttemptRevision: 1, InstitutionProfileRevision: 1, RouteRevision: 1,
				MaterializationKind: "browser_tab", BrowserHolderGeneration: 3, LeaseUntil: time.Now().Add(time.Minute),
			})
			if err != nil || next == nil || next.BindingID == id.BindingID {
				t.Fatalf("replacement: %+v, %v", next, err)
			}
		})
	}
}
