// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"slices"
	"testing"
	"time"

	"papio/internal/work"
)

func locationJob(t *testing.T, js *Store, reqID string, w work.Work) string {
	t.Helper()
	id, err := js.CreateRequest(context.Background(), reqID, w, "", "",
		Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func locationCandidate(t *testing.T, js *Store, jobID, urlKey string) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := js.InsertCandidates(ctx, jobID, []Candidate{{
		JobID: jobID, Source: "openalex", URLRedacted: "https://repo.example/" + urlKey, URLKey: urlKey, Version: "published",
		AccessBasis: "open_access", ReuseLicense: "unknown", Direct: true, IdentityConfidence: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := js.CandidateIDByKey(ctx, jobID, urlKey)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// deliverLocation takes a queued job to ready with candidate's file.
func deliverLocation(t *testing.T, js *Store, jobID string, candidate int64, sha, identity string) {
	t.Helper()
	ctx := context.Background()
	if err := js.UpsertArtifact(ctx, Artifact{SHA256: sha, SizeBytes: 1, MIME: "application/pdf", IdentityResult: identity, Path: "/artifacts/" + sha}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		from, to string
		opts     []TransitionOpt
	}{
		{StateQueued, StateResolving, nil},
		{StateResolving, StateFetching, nil},
		{StateFetching, StateValidating, []TransitionOpt{WithCandidate(candidate)}},
		{StateValidating, StateReady, []TransitionOpt{WithArtifact(sha)}},
	} {
		if err := js.Transition(ctx, jobID, step.from, step.to, nil, step.opts...); err != nil {
			t.Fatal(err)
		}
	}
}

func locationAttempt(t *testing.T, js *Store, jobID string, candidate int64, outcome string) {
	t.Helper()
	ctx := context.Background()
	attempt, err := js.StartAttempt(ctx, jobID, candidate, "fetch", "openalex")
	if err != nil {
		t.Fatal(err)
	}
	if err := js.FinishAttempt(ctx, attempt, outcome, 0, ""); err != nil {
		t.Fatal(err)
	}
}

func assertLocations(t *testing.T, js *Store, jobID string, since time.Time, want ...string) {
	t.Helper()
	got, err := js.VerifiedLocations(context.Background(), jobID, since)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("VerifiedLocations = %v, %v; want %v", got, err, want)
	}
}

func TestVerifiedLocationsRequireTheSameWorkAndAFreshAutomaticPass(t *testing.T) {
	js := testStore(t)
	since := time.Now().Add(-time.Hour)
	paper := work.Work{DOI: "10.1000/paper", PMID: "11111111"}

	teacher := locationJob(t, js, "teacher", paper)
	deliverLocation(t, js, teacher, locationCandidate(t, js, teacher, "good"), "sha-good", "pass")
	confirmed := locationJob(t, js, "confirmed", paper)
	deliverLocation(t, js, confirmed, locationCandidate(t, js, confirmed, "confirmed"), "sha-confirmed", "user_confirmed")

	assertLocations(t, js, locationJob(t, js, "same", work.Work{PMID: "11111111"}), since, "good")
	assertLocations(t, js, locationJob(t, js, "other", work.Work{PMID: "22222222"}), since)
	assertLocations(t, js, locationJob(t, js, "conflict", work.Work{DOI: "10.1000/other", PMID: "11111111"}), since)
	assertLocations(t, js, locationJob(t, js, "expired", paper), time.Now().Add(time.Hour))
	// A job learns from others, not from its own earlier file.
	assertLocations(t, js, teacher, since)
}

func TestVerifiedLocationsIgnoreASharedISBN(t *testing.T) {
	js := testStore(t)
	chapter := locationJob(t, js, "chapter", work.Work{ISBN: "9780306406157", DOI: "10.1000/chapter-1"})
	deliverLocation(t, js, chapter, locationCandidate(t, js, chapter, "chapter"), "sha-chapter", "pass")
	assertLocations(t, js, locationJob(t, js, "book", work.Work{ISBN: "9780306406157"}), time.Now().Add(-time.Hour))
}

func TestVerifiedLocationsYieldToLaterFailuresUntilVerifiedAgain(t *testing.T) {
	ctx := context.Background()
	for _, outcome := range []string{"invalid", "blocked", "retryable", "needs_review"} {
		t.Run(outcome, func(t *testing.T) {
			js := testStore(t)
			since := time.Now().Add(-time.Hour)
			paper := work.Work{PMID: "11111111"}
			teacher := locationJob(t, js, "teacher", paper)
			source := locationCandidate(t, js, teacher, "good")
			// A failure before the delivery is not evidence against it.
			locationAttempt(t, js, teacher, source, outcome)
			deliverLocation(t, js, teacher, source, "sha-good", "pass")
			reader := locationJob(t, js, "reader", paper)
			assertLocations(t, js, reader, since, "good")

			failed := locationJob(t, js, "failed", paper)
			candidate := locationCandidate(t, js, failed, "good")
			// Nothing was asked of the location, so nothing was learned.
			locationAttempt(t, js, failed, candidate, "suppressed")
			assertLocations(t, js, reader, since, "good")
			locationAttempt(t, js, failed, candidate, outcome)
			assertLocations(t, js, reader, since)

			// A cache hit cites the teacher's candidate; it did not fetch it.
			cached := locationJob(t, js, "cached", paper)
			if err := js.Transition(ctx, cached, StateQueued, StateResolving, nil); err != nil {
				t.Fatal(err)
			}
			if err := js.Transition(ctx, cached, StateResolving, StateReady, nil, WithArtifact("sha-good"), WithCandidate(source)); err != nil {
				t.Fatal(err)
			}
			assertLocations(t, js, reader, since)

			again := locationJob(t, js, "again", paper)
			deliverLocation(t, js, again, locationCandidate(t, js, again, "good"), "sha-good", "pass")
			assertLocations(t, js, reader, since, "good")
		})
	}
}

func TestVerifiedLocationsAreBoundedNewestFirstAndForgotten(t *testing.T) {
	js := testStore(t)
	since := time.Now().Add(-time.Hour)
	paper := work.Work{PMID: "11111111"}
	var ids, keys []string
	for i := range locationMemoryLimit + 1 {
		key := string(rune('a' + i))
		id := locationJob(t, js, "teacher-"+key, paper)
		deliverLocation(t, js, id, locationCandidate(t, js, id, key), "sha-"+key, "pass")
		ids, keys = append(ids, id), append([]string{key}, keys...)
	}
	reader := locationJob(t, js, "reader", paper)
	assertLocations(t, js, reader, since, keys[:locationMemoryLimit]...)

	if _, err := js.ForgetJob(context.Background(), ids[len(ids)-1], ForgetOptions{}); err != nil {
		t.Fatal(err)
	}
	assertLocations(t, js, reader, since, keys[1:]...)
}
