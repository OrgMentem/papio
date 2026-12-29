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
