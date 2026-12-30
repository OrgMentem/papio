// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"maps"
	"testing"
	"time"

	"papio/internal/store"
	"papio/internal/work"
)

func resolverDownload(t *testing.T, js *Store, name, profile, doi, identity, route, evidence string) string {
	t.Helper()
	id := routeMemoryJob(t, js, name, profile, doi, routeMemoryInstitutional)
	validatedArtifact(t, js, id, name, identity)
	candidate, err := js.CandidateIDByKey(context.Background(), id, "browser:sha256:"+name)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := js.ApplyBrowserDeliveryContextToCandidate(context.Background(), id, candidate, route, evidence, ""); err != nil || !ok {
		t.Fatalf("delivery context: applied=%v err=%v", ok, err)
	}
	return id
}

// Only the job's own unsettled effect holds back its next institution.
func TestAdvanceResolverEffectScope(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		own          bool
	}{
		{"own held", "held", true},
		{"own unknown", "unknown_completion", true},
		{"sibling held", "held", false},
		{"sibling unknown", "unknown_completion", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			js := testStore(t)
			ctx := context.Background()
			id := routeMemoryJob(t, js, "ended", "first", "10.1234/ended", routeMemoryInstitutional)
			owner := routeMemoryJob(t, js, "sibling", "first", "10.1234/sibling", routeMemoryInstitutional)
			if tc.own {
				owner = id
			}
			if _, err := js.S.DB().Exec(`UPDATE jobs SET policy_json=json_set(policy_json,'$.resolver_choices',json('["first","second"]')) WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
			if _, err := js.S.DB().Exec(`INSERT INTO effect_permits
				(id,job_id,job_attempt_revision,browser_holder_generation,safety_domain_id,effect_kind,drive_attempt_id,ordinal,strategy,revision,status,created_at,updated_at)
				VALUES ('test',?,1,1,'domain','generic_drive','attempt',1,'generic','1',?,?,?)`, owner, tc.status, store.Now(), store.Now()); err != nil {
				t.Fatal(err)
			}
			actions, err := js.ListOpenHumanActionsForJobs(ctx, []string{id})
			if err != nil || len(actions) != 1 {
				t.Fatalf("open actions = %+v, %v", actions, err)
			}
			advanced, err := js.AdvanceResolver(ctx, actions[0], "first", "second", routeMemoryInstitutional, "no_entitlement")
			if err != nil || advanced == tc.own {
				t.Fatalf("advanced = %t, %v; want %t", advanced, err, !tc.own)
			}
		})
	}
}

func TestResolverSuccesses(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	const doi = "10.1234/paper"
	resolverDownload(t, js, "exact", "second", doi, "user_confirmed", "direct", "warm")
	resolverDownload(t, js, "other", "", "10.1234/other", "pass", "resolver", "fresh_auth")
	resolverDownload(t, js, "another", "", "10.1234/another", "pass", "resolver", "warm")
	resolverDownload(t, js, "different", "third", "10.12345/other", "pass", "resolver", "warm")
	resolverDownload(t, js, "oa", "open", doi, "pass", "oa", "none")
	resolverDownload(t, js, "manual", "unsigned", doi, "pass", "resolver", "none")
	resolverDownload(t, js, "review", "uncertain", doi, "review", "resolver", "warm")
	old := resolverDownload(t, js, "old", "expired", doi, "pass", "resolver", "warm")
	if _, err := js.S.DB().Exec(`UPDATE job_artifacts SET created_at=? WHERE job_id=?`, store.FormatTime(time.Now().Add(-31*24*time.Hour)), old); err != nil {
		t.Fatal(err)
	}
	id := publisherFirstJob(t, js, "rediscovery", RouteMemoryKey{Profile: "requested", DOIPrefix: "10.1234"})
	artifactFrom(t, js, id, StateAwaitingHuman, "unpaywall", "open-copy", "pass")
	got, err := js.ResolverSuccesses(ctx, work.Work{DOI: "doi:10.1234/PAPER"})
	if err != nil || !maps.Equal(got, map[string]int{"default": 1, "second": 2}) {
		t.Fatalf("scores = %v, err = %v", got, err)
	}
}

func TestResolverSuccessesPreferDistinctWorksWithinAMatchTier(t *testing.T) {
	js := testStore(t)
	for name, sample := range map[string][2]string{
		"repeat-one": {"repeat", "one"},
		"repeat-two": {"repeat", "one"},
		"broad-one":  {"broad", "one"},
		"broad-two":  {"broad", "two"},
		"single":     {"single", "two"},
		"exact":      {"exact", "target"},
	} {
		resolverDownload(t, js, name, sample[0], "10.1234/"+sample[1], "pass", "resolver", "warm")
	}
	got, err := js.ResolverSuccesses(context.Background(), work.Work{DOI: "10.1234/target"})
	if err != nil || got["single"] == 0 || got["repeat"] != got["single"] ||
		got["broad"] <= got["repeat"] || got["exact"] <= got["broad"] {
		t.Fatalf("scores = %v, err = %v", got, err)
	}
}

// Without a recorded winner, only the delivery time can show which profile
// revision produced a download.
func TestResolverSuccessesWithoutAWinnerFollowTheProfileRevision(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	w := work.Work{DOI: "10.1234/paper"}
	institutionalProfile(t, js, "default", "first", "claim")
	resolverDownload(t, js, "before", "", w.DOI, "pass", "direct", "warm")
	if got, err := js.ResolverSuccesses(ctx, w); err != nil || got["default"] == 0 {
		t.Fatalf("current revision scores = %v, err = %v", got, err)
	}
	institutionalProfile(t, js, "default", "changed", "claim")
	if got, err := js.ResolverSuccesses(ctx, w); err != nil || len(got) != 0 {
		t.Fatalf("stale revision scores = %v, err = %v", got, err)
	}
	resolverDownload(t, js, "after", "", w.DOI, "pass", "direct", "warm")
	if got, err := js.ResolverSuccesses(ctx, w); err != nil || got["default"] == 0 {
		t.Fatalf("new revision scores = %v, err = %v", got, err)
	}
}

func TestResolverSuccessesFollowWinningProfileRevision(t *testing.T) {
	js := testStore(t)
	ctx := context.Background()
	w := work.Work{DOI: "10.1234/paper"}
	profile := institutionalProfile(t, js, "winner", "first", "claim")
	id := resolverDownload(t, js, "bytes", "requested", w.DOI, "pass", "resolver", "fresh_auth")
	candidate := institutionalCandidate(t, js, profile, "winning-route", id)
	if _, err := js.S.DB().Exec(`INSERT INTO artifact_winners
		(job_id, job_attempt_revision, candidate_id, browser_holder_generation, sha256, created_at)
		VALUES (?, 1, ?, 1, 'bytes', ?)`, id, candidate.ID, store.Now()); err != nil {
		t.Fatal(err)
	}
	if got, err := js.ResolverSuccesses(ctx, w); err != nil || len(got) != 1 || got["winner"] == 0 {
		t.Fatalf("winning profile scores = %v, err = %v", got, err)
	}
	institutionalProfile(t, js, "winner", "changed", "claim")
	if got, err := js.ResolverSuccesses(ctx, w); err != nil || len(got) != 0 {
		t.Fatalf("stale revision scores = %v, err = %v", got, err)
	}
}
