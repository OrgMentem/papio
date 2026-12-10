// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"testing"

	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

const routeMemoryInstitutional = "institutional route"

var routeMemoryElsevier = RouteMemoryKey{Profile: "example", DOIPrefix: "10.1016"}

// routeMemoryJob parks a job for doi on profile with an open handoff whose
// detail is the given route, as exhaustion does.
func routeMemoryJob(t *testing.T, js *Store, reqID, profile, doi, detail string) string {
	t.Helper()
	ctx := context.Background()
	policy := Policy{AccessMode: "delegated", DesiredVersion: "any", Resolver: profile, FetchMaxBytes: 1 << 20}
	id, err := js.CreateRequest(ctx, reqID, work.Work{DOI: doi, Title: "A Paper"}, "", "", policy, nil, PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]string{{StateQueued, StateResolving}, {StateResolving, StateFetching}, {StateFetching, StateAwaitingHuman}} {
		if err := js.Transition(ctx, id, step[0], step[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := js.OpenHumanAction(ctx, id, "openurl_handoff", detail, Access(true, "paywall")); err != nil {
		t.Fatal(err)
	}
	return id
}

// publisherFirstJob records the publisher-first offer exactly as route
// selection does and parks the job on it.
func publisherFirstJob(t *testing.T, js *Store, reqID string, key RouteMemoryKey) string {
	t.Helper()
	id := routeMemoryJob(t, js, reqID, key.Profile, key.DOIPrefix+"/"+reqID, PublisherFirstHandoffDetail)
	if recorded, err := js.RecordPublisherFirstOffer(context.Background(), id, "sciencedirect", key); err != nil || !recorded {
		t.Fatalf("publisher-first offer recorded=%v err=%v", recorded, err)
	}
	return id
}

// validatedArtifact moves a parked job through validation with a main
// artifact whose identity check gave identity.
func validatedArtifact(t *testing.T, js *Store, jobID, sha, identity string) {
	t.Helper()
	ctx := context.Background()
	if err := js.UpsertArtifact(ctx, Artifact{SHA256: sha, SizeBytes: 1, MIME: "application/pdf", IdentityResult: identity, Path: "/artifacts/" + sha}); err != nil {
		t.Fatal(err)
	}
	if err := js.Transition(ctx, jobID, StateAwaitingHuman, StateFetching, nil); err != nil {
		t.Fatal(err)
	}
	if err := js.Transition(ctx, jobID, StateFetching, StateValidating, nil); err != nil {
		t.Fatal(err)
	}
	to := StateReady
	if identity != "pass" && identity != "user_confirmed" {
		to = StateNeedsReview
	}
	if err := js.Transition(ctx, jobID, StateValidating, to, nil, WithArtifact(sha)); err != nil {
		t.Fatal(err)
	}
}

func assertLibraryFirst(t *testing.T, js *Store, key RouteMemoryKey, want bool) {
	t.Helper()
	got, err := js.LibraryFirst(context.Background(), key)
	if err != nil || got != want {
		t.Fatalf("LibraryFirst(%+v) = %v, %v; want %v", key, got, err, want)
	}
}

func TestRouteMemoryLearnsFromAValidatedLibraryPDFAfterAPublisherRefusal(t *testing.T) {
	ctx := context.Background()
	dir := storetest.DataDir(t)
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	js := &Store{S: db}

	refused := publisherFirstJob(t, js, "refused", routeMemoryElsevier)
	if fell, err := js.FallBackFromPublisherFirstHandoff(ctx, refused, routeMemoryInstitutional, "no_entitlement"); err != nil || !fell {
		t.Fatalf("fallback=%v err=%v", fell, err)
	}
	// The refusal alone teaches nothing: the library has not produced a PDF.
	assertLibraryFirst(t, js, routeMemoryElsevier, false)
	validatedArtifact(t, js, refused, "sha-library", "pass")
	assertLibraryFirst(t, js, routeMemoryElsevier, true)
	// Scoped to the profile and the registrant prefix.
	assertLibraryFirst(t, js, RouteMemoryKey{Profile: "other", DOIPrefix: "10.1016"}, false)
	assertLibraryFirst(t, js, RouteMemoryKey{Profile: "example", DOIPrefix: "10.1080"}, false)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	js = &Store{S: db}
	assertLibraryFirst(t, js, routeMemoryElsevier, true)

	// A later validated publisher-first PDF for the same key clears it.
	later := publisherFirstJob(t, js, "later", routeMemoryElsevier)
	validatedArtifact(t, js, later, "sha-publisher", "pass")
	assertLibraryFirst(t, js, routeMemoryElsevier, false)
}

func TestRouteMemoryIgnoresUnvalidatedAndNonRefusalEvidence(t *testing.T) {
	ctx := context.Background()
	t.Run("identity failure", func(t *testing.T) {
		js := testStore(t)
		id := publisherFirstJob(t, js, "identity", routeMemoryElsevier)
		if fell, err := js.FallBackFromPublisherFirstHandoff(ctx, id, routeMemoryInstitutional, "no_entitlement"); err != nil || !fell {
			t.Fatalf("fallback=%v err=%v", fell, err)
		}
		validatedArtifact(t, js, id, "sha-wrong-paper", "fail")
		assertLibraryFirst(t, js, routeMemoryElsevier, false)
	})
	t.Run("publisher failure that is not a refusal", func(t *testing.T) {
		js := testStore(t)
		id := publisherFirstJob(t, js, "drift", routeMemoryElsevier)
		if fell, err := js.FallBackFromPublisherFirstHandoff(ctx, id, routeMemoryInstitutional, "ui_changed"); err != nil || !fell {
			t.Fatalf("fallback=%v err=%v", fell, err)
		}
		validatedArtifact(t, js, id, "sha-library", "pass")
		assertLibraryFirst(t, js, routeMemoryElsevier, false)
	})
	t.Run("library refusal before an open-access PDF", func(t *testing.T) {
		js := testStore(t)
		id := publisherFirstJob(t, js, "oa", routeMemoryElsevier)
		if fell, err := js.FallBackFromPublisherFirstHandoff(ctx, id, routeMemoryInstitutional, "no_entitlement"); err != nil || !fell {
			t.Fatalf("fallback=%v err=%v", fell, err)
		}
		if err := js.RecordNoEntitlementRequeue(ctx, id, "no_entitlement"); err != nil {
			t.Fatal(err)
		}
		validatedArtifact(t, js, id, "sha-open-access", "pass")
		assertLibraryFirst(t, js, routeMemoryElsevier, false)
	})
	t.Run("job outside route memory", func(t *testing.T) {
		js := testStore(t)
		id := routeMemoryJob(t, js, "no-memory", "example", "10.1016/no-memory", PublisherFirstHandoffDetail)
		if recorded, err := js.RecordPublisherFirstOffer(ctx, id, "sciencedirect", RouteMemoryKey{}); err != nil || !recorded {
			t.Fatalf("recorded=%v err=%v", recorded, err)
		}
		if fell, err := js.FallBackFromPublisherFirstHandoff(ctx, id, routeMemoryInstitutional, "no_entitlement"); err != nil || !fell {
			t.Fatalf("fallback=%v err=%v", fell, err)
		}
		validatedArtifact(t, js, id, "sha-library", "pass")
		assertLibraryFirst(t, js, routeMemoryElsevier, false)
	})
}

func TestNewRouteMemoryKeyNeedsARegistrantPrefix(t *testing.T) {
	if key, ok := NewRouteMemoryKey("", "10.1016"); !ok || key.Profile != "default" {
		t.Fatalf("unnamed profile key=%+v ok=%v", key, ok)
	}
	for _, prefix := range []string{"", "10.", "11.1016", "10.10a6", "10.1016/x"} {
		if _, ok := NewRouteMemoryKey("example", prefix); ok {
			t.Fatalf("prefix %q accepted", prefix)
		}
	}
}

// A library-first job gets its publisher route once; the publisher route is
// its last institutional attempt, so a publisher failure never reopens the
// library route.
func TestLibraryFirstFallsBackToThePublisherOnce(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	id := routeMemoryJob(t, js, "library-first", "example", "10.1016/library-first", routeMemoryInstitutional)
	if recorded, err := js.RecordLibraryFirstOffer(ctx, id, "sciencedirect", routeMemoryElsevier); err != nil || !recorded {
		t.Fatalf("library-first recorded=%v err=%v", recorded, err)
	}
	if recorded, err := js.RecordPublisherFirstOffer(ctx, id, "sciencedirect", routeMemoryElsevier); err != nil || recorded {
		t.Fatalf("second first-route offer recorded=%v err=%v", recorded, err)
	}
	fell, err := js.FallBackToPublisherAfterLibraryFirst(ctx, id, routeMemoryInstitutional, "no_entitlement")
	if err != nil || !fell {
		t.Fatalf("fallback=%v err=%v", fell, err)
	}
	open, err := js.ListOpenHumanActionsForJobs(ctx, []string{id})
	if err != nil || len(open) != 1 || open[0].Detail != PublisherFirstHandoffDetail {
		t.Fatalf("open=%+v err=%v", open, err)
	}
	if attempt, err := js.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
		t.Fatalf("attempt=%d err=%v", attempt, err)
	}
	if fell, err := js.FallBackToPublisherAfterLibraryFirst(ctx, id, routeMemoryInstitutional, "no_entitlement"); err != nil || fell {
		t.Fatalf("second library-first fallback=%v err=%v", fell, err)
	}
	if fell, err := js.FallBackFromPublisherFirstHandoff(ctx, id, routeMemoryInstitutional, "no_entitlement"); err != nil || fell {
		t.Fatalf("publisher fallback reopened the library route=%v err=%v", fell, err)
	}
	if attempt, err := js.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 2 {
		t.Fatalf("attempt after refused fallbacks=%d err=%v", attempt, err)
	}
	// The publisher route succeeding for a library-first job clears memory
	// that a refused-then-library job wrote.
	teacher := publisherFirstJob(t, js, "teacher", routeMemoryElsevier)
	if fell, err := js.FallBackFromPublisherFirstHandoff(ctx, teacher, routeMemoryInstitutional, "no_entitlement"); err != nil || !fell {
		t.Fatalf("teacher fallback=%v err=%v", fell, err)
	}
	validatedArtifact(t, js, teacher, "sha-teacher", "pass")
	assertLibraryFirst(t, js, routeMemoryElsevier, true)
	validatedArtifact(t, js, id, "sha-publisher-fallback", "pass")
	assertLibraryFirst(t, js, routeMemoryElsevier, false)
}

// A library refusal on a job that was never library-first is the ordinary
// requeue, not a publisher fallback; so is one whose library route already
// proved empty, or whose open handoff is another route.
func TestLibraryFirstFallbackRefusesOtherJobs(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	libraryFirst := func(reqID, detail string) string {
		t.Helper()
		id := routeMemoryJob(t, js, reqID, "example", "10.1016/"+reqID, detail)
		if recorded, err := js.RecordLibraryFirstOffer(ctx, id, "sciencedirect", routeMemoryElsevier); err != nil || !recorded {
			t.Fatalf("library-first recorded=%v err=%v", recorded, err)
		}
		return id
	}
	ordinary := routeMemoryJob(t, js, "ordinary", "example", "10.1016/ordinary", routeMemoryInstitutional)
	spent := libraryFirst("spent", routeMemoryInstitutional)
	if err := js.RecordNoEntitlementRequeue(ctx, spent, "no_entitlement"); err != nil {
		t.Fatal(err)
	}
	otherRoute := libraryFirst("other-route", "open-access route")
	for name, id := range map[string]string{"ordinary": ordinary, "spent": spent, "other route": otherRoute} {
		if fell, err := js.FallBackToPublisherAfterLibraryFirst(ctx, id, routeMemoryInstitutional, "no_entitlement"); err != nil || fell {
			t.Fatalf("%s: fallback=%v err=%v", name, fell, err)
		}
		if attempt, err := js.MaterializationAttemptRevision(ctx, id); err != nil || attempt != 1 {
			t.Fatalf("%s: attempt=%d err=%v", name, attempt, err)
		}
	}
}

// An operator's explicit publisher retry is outside the automatic route
// order, so its PDF must not count as evidence for either route.
func TestExplicitPublisherRetryDropsTheRouteWitness(t *testing.T) {
	ctx := context.Background()
	js := testStore(t)
	id, action := publisherFailure(t, js)
	if _, err := js.S.DB().Exec(`INSERT INTO route_memory_witnesses(job_id,institution_profile,doi_prefix,route,updated_at)
		VALUES(?,?,?,?,?)`, id, "example", "10.1016", routeWitnessLibraryAfterRefusal, store.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := js.RetryPublisherHandoff(ctx, action, 1); err != nil {
		t.Fatal(err)
	}
	var witnesses int
	if err := js.S.DB().QueryRow(`SELECT COUNT(*) FROM route_memory_witnesses WHERE job_id=?`, id).Scan(&witnesses); err != nil || witnesses != 0 {
		t.Fatalf("witnesses=%d err=%v", witnesses, err)
	}
}
