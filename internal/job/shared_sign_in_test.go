// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"testing"
	"time"

	"papio/internal/store"
)

// signInRow is one row of a confirmed sign-in's history, at an offset from now.
type signInRow struct {
	kind    string // a profile_evidence verdict, or "wall" for browser.auth_pending
	at      time.Duration
	profile string // default "signin-a"
	gen     int64  // default 5
}

// SignInConfirmedForProfile over the histories that decide it. The sign-in
// itself returned ten minutes ago on profile signin-a, generation 5.
func TestSignInConfirmedForProfile(t *testing.T) {
	const claimID = "claim-confirmed"
	for _, tc := range []struct {
		name string
		rows []signInRow
		want bool
	}{
		{"the return alone", nil, false},
		{"a probe before the return", []signInRow{{kind: "warm_verified", at: -11 * time.Minute}}, false},
		{"a probe after the return", []signInRow{{kind: "warm_verified", at: -9 * time.Minute}}, true},
		{"another profile's probe", []signInRow{{kind: "warm_verified", at: -9 * time.Minute, profile: "signin-b"}}, false},
		{"another browser session's probe", []signInRow{{kind: "warm_verified", at: -9 * time.Minute, gen: 4}}, false},
		{"a wall before the return", []signInRow{{kind: "wall", at: -11 * time.Minute}, {kind: "warm_verified", at: -9 * time.Minute}}, true},
		{"a wall after the probe", []signInRow{{kind: "warm_verified", at: -9 * time.Minute}, {kind: "wall", at: -8 * time.Minute}}, false},
		{"a probe over a standing wall", []signInRow{{kind: "wall", at: -8 * time.Minute}, {kind: "warm_verified", at: -7 * time.Minute}}, false},
		{"a wall that returned, not probed since", []signInRow{{kind: "warm_verified", at: -9 * time.Minute},
			{kind: "wall", at: -8 * time.Minute}, {kind: "auth_returned", at: -7 * time.Minute}}, false},
		{"a wall that returned and was probed", []signInRow{{kind: "wall", at: -8 * time.Minute},
			{kind: "auth_returned", at: -7 * time.Minute}, {kind: "warm_verified", at: -6 * time.Minute}}, true},
		{"signed out after the return", []signInRow{{kind: "signed_out", at: -8 * time.Minute}, {kind: "warm_verified", at: -7 * time.Minute}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			js := testStore(t)
			var ids []string
			for _, request := range []string{"wr_confirmed_owner", "wr_confirmed_sibling"} {
				id, err := js.CreateRequest(ctx, request, testWork(), "", "", testPolicy(), nil, PrincipalUnknown)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			owner, sibling := ids[0], ids[1]
			for _, profile := range []string{"signin-a", "signin-b"} {
				seedInstitutionProfile(t, js, profile)
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := js.S.DB().ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`UPDATE institution_profiles SET authentication_claim_id=?`, claimID)
			seedCandidate(t, js, sibling, "signin-a", "confirmed-sibling-candidate")
			now := time.Now()
			seed := func(id string, row signInRow) {
				at := store.FormatTime(now.Add(row.at))
				if row.kind == "wall" {
					exec(`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?,?,'browser.auth_pending','{}')`, sibling, at)
					return
				}
				if row.profile == "" {
					row.profile = "signin-a"
				}
				if row.gen == 0 {
					row.gen = 5
				}
				source := "probe"
				if row.kind == "auth_returned" {
					source = "auth_return"
				}
				exec(`INSERT INTO profile_evidence(observation_id, browser_holder_generation, institution_profile_id,
					institution_profile_revision, verdict, source, producer_observed_at, daemon_received_at, expires_at)
					VALUES(?,?,?,1,?,?,?,?,?)`, id, row.gen, row.profile, row.kind, source, at, at, at)
			}
			seed("the-return", signInRow{kind: "auth_returned", at: -10 * time.Minute})
			exec(`INSERT INTO authentication_entry_leases(authentication_claim_id, lease_id, owner_id,
				browser_holder_generation, state, human_owner_id, evidence_observation_id, created_at, updated_at)
				VALUES(?,'lease-confirmed',?,5,'human',?,'the-return',?,?)`,
				claimID, owner, owner, store.FormatTime(now), store.FormatTime(now))
			for i, row := range tc.rows {
				seed("row-"+string(rune('a'+i)), row)
			}

			got, err := js.SignInConfirmedForProfile(ctx, claimID, "signin-a", 1, 5)
			if err != nil || got != tc.want {
				t.Fatalf("confirmed = %v, %v; want %v", got, err, tc.want)
			}
			// The diagnosis names a holder exactly when the sign-in is not shared.
			blocker, err := js.HandoffQueueBlocker(ctx, sibling, true)
			if err != nil || (blocker == nil) != tc.want {
				t.Fatalf("queue blocker = %+v, %v; want none only when confirmed (%v)", blocker, err, tc.want)
			}
			if stale, err := js.SignInConfirmedForProfile(ctx, claimID, "signin-a", 1, 6); err != nil || stale {
				t.Fatalf("a later browser session inherited the sign-in: %v, %v", stale, err)
			}
		})
	}
}
