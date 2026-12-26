// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"testing"
	"time"

	"papio/internal/store"
)

// signInRow is one row of a shared sign-in's history, at an offset from now.
type signInRow struct {
	kind    string // a profile_evidence verdict, "wall", "back" (the walled paper returns) or "closed" (its tab)
	at      time.Duration
	profile string // default "signin-a"
	gen     int64  // default 5
}

// SharedSignIn over the histories that decide it. A paper's sign-in returned
// ten minutes ago on profile signin-a, generation 5.
func TestSharedSignInBySessionConfirmed(t *testing.T) {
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
		{"the walled paper's tab closed", []signInRow{{kind: "warm_verified", at: -9 * time.Minute},
			{kind: "wall", at: -8 * time.Minute}, {kind: "closed"}}, true},
		{"a wall that returned, not probed since", []signInRow{{kind: "warm_verified", at: -9 * time.Minute},
			{kind: "wall", at: -8 * time.Minute}, {kind: "back", at: -7 * time.Minute}}, false},
		{"a wall that returned and was probed", []signInRow{{kind: "wall", at: -8 * time.Minute},
			{kind: "back", at: -7 * time.Minute}, {kind: "warm_verified", at: -6 * time.Minute}}, true},
		{"signed out after the return", []signInRow{{kind: "signed_out", at: -8 * time.Minute}, {kind: "warm_verified", at: -7 * time.Minute}}, false},
		{"signed out after the probe", []signInRow{{kind: "warm_verified", at: -9 * time.Minute}, {kind: "signed_out", at: -8 * time.Minute}}, false},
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
			now := time.Now()
			at := func(offset time.Duration) string { return store.FormatTime(now.Add(offset)) }
			exec(`INSERT INTO daemon_authority_key(singleton, hmac_key, created_at, holder_generation)
				VALUES(1, zeroblob(32), ?, 5)`, at(0))
			exec(`UPDATE institution_profiles SET authentication_claim_id=?`, claimID)
			seedCandidate(t, js, sibling, "signin-a", "confirmed-sibling-candidate")
			exec(`INSERT INTO materialization_claims(id, candidate_id, browser_holder_generation,
				materialization_kind, binding_id, phase, created_at, updated_at)
				VALUES('confirmed-claim','confirmed-sibling-candidate',5,'browser_tab','confirmed-binding','navigated',?,?)`,
				at(-time.Hour), at(-time.Hour))
			seed := func(id string, row signInRow) {
				switch row.kind {
				case "wall", "back":
					kind := "browser.auth_pending"
					if row.kind == "back" {
						kind = "browser.auth_returned"
					}
					exec(`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?,?,?,'{}')`, sibling, at(row.at), kind)
					return
				case "closed":
					exec(`UPDATE materialization_claims SET phase='abandoned'`)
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
					VALUES(?,?,?,1,?,?,?,?,?)`, id, row.gen, row.profile, row.kind, source, at(row.at), at(row.at), at(row.at))
			}
			seed("the-return", signInRow{kind: "auth_returned", at: -10 * time.Minute})
			// The paper that signed in no longer holds the entry: the sharing
			// does not depend on its tab.
			exec(`INSERT INTO authentication_entry_leases(authentication_claim_id, lease_id, owner_id,
				browser_holder_generation, state, created_at, updated_at)
				VALUES(?,'lease-confirmed',?,5,'expired',?,?)`, claimID, owner, at(0), at(0))
			for i, row := range tc.rows {
				seed("row-"+string(rune('a'+i)), row)
			}

			got, err := js.SharedSignIn(ctx, "signin-a", 1)
			want := ""
			if tc.want {
				want = SignInSharedBySessionConfirmed
			}
			if err != nil || got != want {
				t.Fatalf("shared = %q, %v; want %q", got, err, want)
			}
			exec(`UPDATE daemon_authority_key SET holder_generation=6`)
			if stale, err := js.SharedSignIn(ctx, "signin-a", 1); err != nil || stale != "" {
				t.Fatalf("a later browser session inherited the sign-in: %q, %v", stale, err)
			}
		})
	}
}
