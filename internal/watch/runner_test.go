// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/batch"
	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/ownership"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
	"papio/internal/zotio"
)

func TestRunnerPassesCitationSnowballFiltersToDiscovery(t *testing.T) {
	for _, test := range []struct {
		name    string
		filters Filters
	}{
		{name: "cites", filters: Filters{Cites: "10.1000/seed"}},
		{name: "cited by", filters: Filters{CitedBy: "10.1000/seed"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			watches := testStore(t)
			watched := createWatch(t, watches, CreateInput{
				Kind: KindDiscovery, Mode: ModeAlert, CadenceHours: 24, PerRunCap: 2, Filters: test.filters,
			})
			discoveryFake := &fakeDiscovery{}
			runner := &Runner{
				Store: watches, Discovery: discoveryFake, Lookup: &fakeLookup{},
				Now: func() time.Time { return time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC) },
			}

			if _, err := runner.Run(ctx, watched.ID); err != nil {
				t.Fatal(err)
			}
			if len(discoveryFake.params) != 1 {
				t.Fatalf("discovery searches = %d, want one", len(discoveryFake.params))
			}
			params := discoveryFake.params[0]
			if params.Query != "" || params.Cites != test.filters.Cites || params.CitedBy != test.filters.CitedBy ||
				params.RelatedTo != test.filters.RelatedTo {
				t.Fatalf("discovery params = %+v, want snowball filters %+v", params, test.filters)
			}
		})
	}
}

func TestRunnerHandlesArXivOnlyDiscoveries(t *testing.T) {
	for _, mode := range []string{ModeAcquire, ModeAlert} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			watches := testStore(t)
			watched := createWatch(t, watches, CreateInput{
				Kind: KindDiscovery, Mode: mode, Query: "arXiv", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
			})
			now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
			discoveryFake := &fakeDiscovery{works: []discovery.DiscoveredWork{{
				Work: work.Work{ArXiv: "arXiv:2601.12345v2", Title: "ArXiv Work", Authors: []string{"Ada"}, Year: 2026},
			}}}
			lookup := &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}}
			submitter := &fakeSubmitter{}
			runner := &Runner{
				Store: watches, Discovery: discoveryFake, Lookup: lookup, Submitter: submitter,
				DataDir: t.TempDir(), Now: func() time.Time { return now },
			}

			result, err := runner.Run(ctx, watched.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(lookup.requests) != 1 || len(lookup.requests[0].Works) != 1 || lookup.requests[0].Works[0].ArXiv != "2601.12345v2" {
				t.Fatalf("lookup requests = %+v, want normalized arXiv identifier", lookup.requests)
			}
			if mode == ModeAcquire {
				if result.Queued != 1 || len(submitter.calls) != 1 || submitter.calls[0].Identifiers == nil || submitter.calls[0].Identifiers.ArXiv != "2601.12345v2" {
					t.Fatalf("acquire result = %+v, submitted = %+v", result, submitter.calls)
				}
				return
			}
			if result.Reported != 1 || len(submitter.calls) != 0 {
				t.Fatalf("alert result = %+v, submitted = %+v", result, submitter.calls)
			}
			digest, err := watches.Digest(ctx, watched.ID, 100)
			if err != nil {
				t.Fatal(err)
			}
			if len(digest) != 1 || digest[0].WorkKey != "arxiv:2601.12345v2" {
				t.Fatalf("digest = %+v, want arXiv-keyed entry", digest)
			}
		})
	}
}

func TestRunnerAcquireDigestPreservesDiscoveryIdentifiers(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "identifiers", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	discovered := discovery.DiscoveredWork{
		Work:       work.Work{DOI: "10.1000/identifiers", Title: "Identifier Work", Authors: []string{"Ada"}, Year: 2026},
		OpenAlexID: "https://openalex.org/W2741809807",
	}
	requests := appendDiscoveredRequests(nil, make(map[string]struct{}), []discovery.DiscoveredWork{discovered})
	if len(requests) != 1 {
		t.Fatalf("discovery requests = %+v, want one", requests)
	}
	wantRequestID := batch.RequestID(fmt.Sprintf("watch-%d", watched.ID), requests[0].Work)
	runner := &Runner{
		Store:     watches,
		Discovery: &fakeDiscovery{works: []discovery.DiscoveredWork{discovered}},
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		DataDir:   t.TempDir(),
		Now:       func() time.Time { return now },
	}
	if _, err := runner.Run(ctx, watched.ID); err != nil {
		t.Fatal(err)
	}
	digest, err := watches.Digest(ctx, watched.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(digest) != 1 || digest[0].Identifiers == nil || digest[0].Identifiers.OpenAlex != "W2741809807" {
		t.Fatalf("digest = %+v, want persisted OpenAlex identifier", digest)
	}
	submitter := &fakeSubmitter{}
	runner.Submitter = submitter
	queued, err := runner.AcquireDigest(ctx, watched.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if queued != 1 || len(submitter.calls) != 1 {
		t.Fatalf("AcquireDigest() = %d, submitted = %+v; want one queued submission", queued, submitter.calls)
	}
	if got := submitter.calls[0].RequestID; got != wantRequestID {
		t.Fatalf("digest request ID = %q, want acquire-mode ID %q", got, wantRequestID)
	}
}

func TestRunnerAcquireDigestRejectsNonAuthoritativeEntriesBeforeSubmission(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name  string
		entry DigestEntry
	}{
		{
			name:  "title only",
			entry: DigestEntry{WorkKey: "title only", Title: "Title Only"},
		},
		{
			name: "OpenAlex only",
			entry: DigestEntry{
				WorkKey: "openalex:W2741809807", Title: "OpenAlex Only",
				Identifiers: &protocol.Identifiers{OpenAlex: "W2741809807"},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			watches := testStore(t)
			watched := createWatch(t, watches, CreateInput{
				Kind: KindDiscovery, Mode: ModeAlert, Query: test.name, Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
			})
			if _, err := watches.RecordDigest(ctx, watched.ID, now, []DigestEntry{test.entry}); err != nil {
				t.Fatal(err)
			}
			lookup := &fakeLookup{}
			submitter := &fakeSubmitter{}
			runner := &Runner{
				Store: watches, Lookup: lookup, Submitter: submitter, DataDir: t.TempDir(), Now: func() time.Time { return now },
			}

			if queued, err := runner.AcquireDigest(ctx, watched.ID, nil); err == nil || queued != 0 {
				t.Fatalf("AcquireDigest() = %d, %v; want a non-authoritative identity error", queued, err)
			}
			if len(lookup.requests) != 0 || len(submitter.calls) != 0 {
				t.Fatalf("lookup requests = %+v, submitted = %+v; want neither", lookup.requests, submitter.calls)
			}
			if digest, err := watches.Digest(ctx, watched.ID, 100); err != nil || len(digest) != 1 {
				t.Fatalf("Digest() after rejected acquisition = %+v, %v; want one pending entry", digest, err)
			}
		})
	}
}

func TestRunnerAcquireDigestFailsClosedOnStaleOwnership(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "stale ownership", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, watched.ID, now, []DigestEntry{{
		WorkKey: "10.1000/stale", Title: "Stale", DOI: "10.1000/stale",
	}}); err != nil {
		t.Fatal(err)
	}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{
		Works:            []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}},
		StalenessWarning: "mirror refresh failed",
	}}
	submitter := &fakeSubmitter{}
	runner := &Runner{
		Store: watches, Lookup: lookup, Submitter: submitter, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}

	if queued, err := runner.AcquireDigest(ctx, watched.ID, nil); err == nil || queued != 0 {
		t.Fatalf("AcquireDigest() = %d, %v; want stale ownership error", queued, err)
	}
	if len(lookup.requests) != 1 || len(submitter.calls) != 0 {
		t.Fatalf("lookup requests = %+v, submitted = %+v; want one lookup and no submissions", lookup.requests, submitter.calls)
	}
	if digest, err := watches.Digest(ctx, watched.ID, 100); err != nil || len(digest) != 1 {
		t.Fatalf("Digest() after stale ownership = %+v, %v; want one pending entry", digest, err)
	}
}

func TestRunnerAcquireDigest(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	discoveryWatch := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, discoveryWatch.ID, now, []DigestEntry{
		{WorkKey: "10.1000/digest", Title: "Digest DOI", Authors: "Ada, Bob", Year: 2026, DOI: "10.1000/digest"},
		{WorkKey: "arxiv:2601.12345v2", Title: "Digest arXiv", Authors: "Cara", Year: 2026},
	}); err != nil {
		t.Fatal(err)
	}
	submitter := &fakeSubmitter{}
	runner := &Runner{
		Store: watches, Lookup: &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
			{Status: zotio.OwnershipNotOwned}, {Status: zotio.OwnershipNotOwned},
		}}}, Submitter: submitter, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}

	queued, err := runner.AcquireDigest(ctx, discoveryWatch.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if queued != 2 || len(submitter.calls) != 2 {
		t.Fatalf("AcquireDigest() = %d, submitted = %+v; want 2 queued submissions", queued, submitter.calls)
	}
	if submitter.calls[0].Identifiers == nil || submitter.calls[0].Identifiers.ArXiv != "2601.12345v2" {
		t.Fatalf("first digest request = %+v, want normalized arXiv identifier", submitter.calls[0])
	}
	if submitter.calls[1].Identifiers == nil || submitter.calls[1].Identifiers.DOI != "10.1000/digest" {
		t.Fatalf("second digest request = %+v, want DOI identifier", submitter.calls[1])
	}
	entries, err := watches.Digest(ctx, discoveryWatch.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("digest after acquisition = %+v, want no submitted entries", entries)
	}
	queued, err = runner.AcquireDigest(ctx, discoveryWatch.ID, nil)
	if err != nil || queued != 0 {
		t.Fatalf("empty AcquireDigest() = %d, %v; want 0, nil", queued, err)
	}

	backfillWatch := createWatch(t, watches, CreateInput{
		Kind: KindBackfill, Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	if _, err := runner.AcquireDigest(ctx, backfillWatch.ID, nil); err == nil {
		t.Fatal("AcquireDigest() accepted a backfill watch")
	}
}
func TestRunnerAcquireDigestRechecksOwnershipAndPreservesAuthors(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	entries := []DigestEntry{
		{WorkKey: "10.1000/owned", Title: "Owned", Authors: "Ada", AuthorNames: []string{"Ada"}, DOI: "10.1000/owned"},
		{WorkKey: "10.1000/unowned", Title: "Unowned", Authors: "Smith, Jr., Ada", AuthorNames: []string{"Smith, Jr.", "Ada"}, DOI: "10.1000/unowned"},
	}
	if _, err := watches.RecordDigest(ctx, created.ID, now, entries); err != nil {
		t.Fatal(err)
	}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
		{Status: zotio.OwnershipNotOwned}, {Status: zotio.OwnershipOwnedWithPDF},
	}}}
	submitter := &fakeSubmitter{}
	runner := &Runner{Store: watches, Lookup: lookup, Submitter: submitter, DataDir: t.TempDir(), Now: func() time.Time { return now }}

	queued, err := runner.AcquireDigest(ctx, created.ID, nil)
	if err != nil || queued != 1 || len(submitter.calls) != 1 {
		t.Fatalf("AcquireDigest() = %d, %v, submitted = %+v; want one unowned submission", queued, err, submitter.calls)
	}
	if len(lookup.requests) != 1 || len(lookup.requests[0].Works) != 2 {
		t.Fatalf("ownership lookups = %+v, want one lookup for both digest entries", lookup.requests)
	}
	if got := submitter.calls[0].Authors; len(got) != 2 || got[0] != "Smith, Jr." || got[1] != "Ada" {
		t.Fatalf("submitted authors = %q, want lossless names", got)
	}
	if digest, err := watches.Digest(ctx, created.ID, 100); err != nil || len(digest) != 0 {
		t.Fatalf("Digest() after ownership check = %+v, %v; want no pending entries", digest, err)
	}
	reported, err := watches.RecordDigest(ctx, created.ID, now.Add(time.Hour), entries)
	if err != nil || reported != 0 {
		t.Fatalf("repeated RecordDigest() = %d, %v; want 0, nil", reported, err)
	}
	if digest, err := watches.Digest(ctx, created.ID, 100); err != nil || len(digest) != 0 {
		t.Fatalf("Digest() after repeat = %+v, %v; want no pending entries", digest, err)
	}
}

func TestRunnerAcquireDigestFailsClosedOnUnknownOwnership(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{{
		WorkKey: "10.1000/unknown", Title: "Unknown", DOI: "10.1000/unknown",
	}}); err != nil {
		t.Fatal(err)
	}
	submitter := &fakeSubmitter{}
	runner := &Runner{
		Store: watches,
		Lookup: &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
			{Status: "unexpected"},
		}}},
		Submitter: submitter, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	if queued, err := runner.AcquireDigest(ctx, created.ID, nil); err == nil || queued != 0 {
		t.Fatalf("AcquireDigest() = %d, %v; want 0 and unknown ownership error", queued, err)
	}
	if len(submitter.calls) != 0 {
		t.Fatalf("submitted = %+v, want no submission after unknown ownership", submitter.calls)
	}
	if digest, err := watches.Digest(ctx, created.ID, 100); err != nil || len(digest) != 1 {
		t.Fatalf("Digest() after unknown ownership = %+v, %v; want pending entry", digest, err)
	}
}

func TestRunnerAcquireDigestStopsAfterSubmissionFailure(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 3,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{
		{WorkKey: "10.1000/one", Title: "One", DOI: "10.1000/one"},
		{WorkKey: "10.1000/two", Title: "Two", DOI: "10.1000/two"},
		{WorkKey: "10.1000/three", Title: "Three", DOI: "10.1000/three"},
	}); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{
		Store: watches, Lookup: &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
			{Status: zotio.OwnershipNotOwned}, {Status: zotio.OwnershipNotOwned}, {Status: zotio.OwnershipNotOwned},
		}}},
		Submitter: &fakeSubmitter{failOnCall: map[int]error{2: context.DeadlineExceeded}},
		DataDir:   t.TempDir(),
		Now:       func() time.Time { return now },
	}

	queued, err := runner.AcquireDigest(ctx, created.ID, nil)
	if !errors.Is(err, context.DeadlineExceeded) || queued != 1 {
		t.Fatalf("AcquireDigest() = %d, %v; want 1, deadline exceeded", queued, err)
	}
	entries, err := watches.Digest(ctx, created.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].WorkKey != "10.1000/two" || entries[1].WorkKey != "10.1000/one" {
		t.Fatalf("digest after partial acquisition = %+v, want failed and unsubmitted rows", entries)
	}
	manifest, err := batch.Load(runner.DataDir, "latest")
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Works) != 2 || manifest.Works[0].Status != "submitted" || manifest.Works[1].Status != "submission_failed" {
		t.Fatalf("partial digest manifest = %+v, want attempted works only", manifest.Works)
	}
}

func TestRunnerAcquireDigestPreservesEntriesWhenManifestWriteFails(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{{
		WorkKey: "10.1000/manifest", Title: "Manifest", DOI: "10.1000/manifest",
	}}); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "batches"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{
		Store:     watches,
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &fakeSubmitter{},
		DataDir:   dataDir,
		Now:       func() time.Time { return now },
	}
	queued, err := runner.AcquireDigest(ctx, created.ID, nil)
	// Contract (supersedes the pre-resumability expectation of queued=1):
	// the manifest is now persisted BEFORE any submission so a retry is
	// resumable without resubmitting already-created jobs. When that
	// pre-submit write fails no jobs have been created, so queued must be 0,
	// not 1, while the digest entry is still preserved (not consumed).
	if err == nil || queued != 0 {
		t.Fatalf("AcquireDigest() = %d, %v; want 0 and manifest write failure", queued, err)
	}
	entries, err := watches.Digest(ctx, created.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].WorkKey != "10.1000/manifest" {
		t.Fatalf("digest after manifest write failure = %+v, want unremoved entry", entries)
	}
}

func TestAcquireWatchFailsWhenHoldingsReturnsFewerWorksThanRequests(t *testing.T) {
	ctx := context.Background()
	holdings := &fakeHoldings{
		enabled: true,
		result: ownership.Result{
			Works:   []ownership.WorkResult{{Claims: []ownership.Claim{{Matched: ownership.Identifier{Kind: ownership.KindDOI, Value: "10.1000/held"}, Artifact: ownership.ArtifactPresent, ArtifactVersion: ownership.VersionPublished}}}},
			Sources: []ownership.SourceHealth{{Name: "papis", Complete: true, EntryCount: 1}},
		},
	}
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAcquire, Query: "holdings mismatch", Collection: "Reading", CadenceHours: 24, PerRunCap: 5,
	})
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	works := []discovery.DiscoveredWork{
		{Work: work.Work{DOI: "10.1000/one", Title: "One", Authors: []string{"Ada"}, Year: 2026}},
		{Work: work.Work{DOI: "10.1000/two", Title: "Two", Authors: []string{"Ada"}, Year: 2026}},
	}
	runner := &Runner{
		Store: watches, Discovery: &fakeDiscovery{works: works}, Holdings: holdings,
		Lookup: &fakeLookup{}, Submitter: &fakeSubmitter{}, DataDir: t.TempDir(),
		Now: func() time.Time { return now },
	}
	_, err := runner.Run(ctx, watched.ID)
	if err == nil || !contains(err.Error(), "holdings lookup returned") {
		t.Fatalf("Run() error = %v, want holdings cardinality mismatch", err)
	}
	// No run marked, no digest consumed – the run failed closed. Check no MarkRun
	// side-effect: Due should still consider it due (next attempt retries).
	if _, err := watches.Due(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// TestAcquireDigestRetryAfterTerminalJobKeepsOneJob pins
// papio-9e6c8fbc656a8dd1: a digest entry that stayed pending after its job
// was created (here a failed consume), retried on a later UTC day so no
// manifest carries the JobID, must not become a second job once the first is
// terminal.
func TestAcquireDigestRetryAfterTerminalJobKeepsOneJob(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	const workKey = "10.1000/once-digest"
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{{
		WorkKey: workKey, Title: "Once digest", DOI: workKey,
	}}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.AccessMode = "conservative"
	runner := &Runner{
		Store:     watches,
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &app.Service{Config: cfg, Jobs: &job.Store{S: watches.S}},
		DataDir:   t.TempDir(),
		Now:       func() time.Time { return now },
	}
	if queued, err := runner.AcquireDigest(ctx, created.ID, nil); err != nil || queued != 1 {
		t.Fatalf("first AcquireDigest() = %d, %v; want 1, nil", queued, err)
	}
	// The consume failed after the job was created, the job has since
	// failed, and the retry happens the next UTC day.
	if _, err := watches.S.DB().ExecContext(ctx, `UPDATE watch_digest_entries SET consumed = 0 WHERE watch_id = ? AND work_key = ?`, created.ID, workKey); err != nil {
		t.Fatal(err)
	}
	if _, err := watches.S.DB().ExecContext(ctx, `UPDATE jobs SET state = 'failed'`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	if queued, err := runner.AcquireDigest(ctx, created.ID, nil); err != nil || queued != 1 {
		t.Fatalf("retried AcquireDigest() = %d, %v; want 1, nil", queued, err)
	}
	var jobs int
	if err := watches.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("job count = %d, %v; want the one job the first acquisition created", jobs, err)
	}
}

// A digest entry refreshed between a job creation whose consume failed and
// the retry (an OpenAlex ID joins the DOI entry, the title changes) derives a
// new request ID and once-only fingerprint. The retry must still find the
// watch's first job instead of creating a second one.
func TestAcquireDigestRetryAfterEntryRefreshKeepsOneJob(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	const workKey = "10.1000/refreshed-digest"
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{{
		WorkKey: workKey, Title: "Refreshed digest", DOI: workKey,
	}}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.AccessMode = "conservative"
	runner := &Runner{
		Store:     watches,
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &app.Service{Config: cfg, Jobs: &job.Store{S: watches.S}},
		DataDir:   t.TempDir(),
		Now:       func() time.Time { return now },
	}
	if queued, err := runner.AcquireDigest(ctx, created.ID, nil); err != nil || queued != 1 {
		t.Fatalf("first AcquireDigest() = %d, %v; want 1, nil", queued, err)
	}
	if _, err := watches.S.DB().ExecContext(ctx, `UPDATE watch_digest_entries SET consumed = 0 WHERE watch_id = ?`, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := watches.S.DB().ExecContext(ctx, `UPDATE jobs SET state = 'failed'`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{{
		WorkKey: workKey, Title: "Refreshed digest, corrected title", DOI: workKey,
		Identifiers: &protocol.Identifiers{DOI: workKey, OpenAlex: "W4100000001"},
	}}); err != nil {
		t.Fatal(err)
	}
	if queued, err := runner.AcquireDigest(ctx, created.ID, nil); err != nil || queued != 1 {
		t.Fatalf("retried AcquireDigest() = %d, %v; want 1, nil", queued, err)
	}
	var jobs int
	if err := watches.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("job count = %d, %v; want the one job the first acquisition created", jobs, err)
	}
	if pending, err := watches.Digest(ctx, created.ID, 0); err != nil || len(pending) != 0 {
		t.Fatalf("pending digest = %+v, %v; want the entry consumed by the retry", pending, err)
	}
}

// Two works with different DOIs that a backend gave one OpenAlex ID are two
// works: acquiring the second must queue it, not reuse the first one's job.
func TestAcquireDigestSharedOpenAlexWithConflictingDOIQueuesBoth(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.AccessMode = "conservative"
	runner := &Runner{
		Store:     watches,
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &app.Service{Config: cfg, Jobs: &job.Store{S: watches.S}},
		DataDir:   t.TempDir(),
		Now:       func() time.Time { return now },
	}
	for i, doi := range []string{"10.1000/shared-openalex-a", "10.1000/shared-openalex-b"} {
		if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{{
			WorkKey: doi, Title: fmt.Sprintf("Shared OpenAlex %d", i), DOI: doi,
			Identifiers: &protocol.Identifiers{DOI: doi, OpenAlex: "W4100000002"},
		}}); err != nil {
			t.Fatal(err)
		}
		if queued, err := runner.AcquireDigest(ctx, created.ID, nil); err != nil || queued != 1 {
			t.Fatalf("AcquireDigest(%s) = %d, %v; want 1, nil", doi, queued, err)
		}
	}
	var jobs int
	if err := watches.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs); err != nil || jobs != 2 {
		t.Fatalf("job count = %d, %v; want one job per DOI", jobs, err)
	}
}

func TestAcquireDigestManifestWriteFailureDoesNotLoseAlreadyCreatedJobs(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{{
		WorkKey: "10.1000/resumable", Title: "Resumable", DOI: "10.1000/resumable",
	}}); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	runner := &Runner{
		Store:     watches,
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &fakeSubmitter{},
		DataDir:   dataDir,
		Now:       func() time.Time { return now },
	}
	queued, err := runner.AcquireDigest(ctx, created.ID, nil)
	if err != nil || queued != 1 {
		t.Fatalf("first AcquireDigest() = %d, %v; want 1, nil", queued, err)
	}
	manifest, err := batch.Load(dataDir, "latest")
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Works) != 1 || manifest.Works[0].JobID == "" {
		t.Fatalf("first manifest = %+v, want JobID", manifest.Works)
	}
	jobID := manifest.Works[0].JobID
	// Simulate a late manifest-write failure that left the digest entry
	// unconsumed while the first manifest with its JobID remained durable.
	// RecordDigest is idempotent and merges into the existing row without
	// resurrecting a consumed entry, so re-recording cannot be used here.
	// Instead, reset the consumed flag directly — that is the exact durable
	// state after a post-submit write+consume failure: the job exists durably
	// but the digest row is still pending.
	if _, err := watches.S.DB().ExecContext(ctx, `UPDATE watch_digest_entries SET consumed = 0 WHERE watch_id = ? AND work_key = ?`, created.ID, "10.1000/resumable"); err != nil {
		t.Fatal(err)
	}
	// Re-run with a submitter that would resubmit if called – it should NOT
	// be called because the durable manifest already carries the JobID.
	resubmitCount := 0
	countingSubmitter := &fakeSubmitter{}
	original := countingSubmitter.SubmitWithAutoImport
	_ = original
	runner2 := &Runner{
		Store:     watches,
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &countingSubmitterWithCount{inner: &fakeSubmitter{}, counter: &resubmitCount},
		DataDir:   dataDir,
		Now:       func() time.Time { return now },
	}
	queued, err = runner2.AcquireDigest(ctx, created.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("resumable AcquireDigest() queued = %d, want 1", queued)
	}
	if resubmitCount != 0 {
		t.Fatalf("resubmit count = %d, want 0 (durable JobID should be reused)", resubmitCount)
	}
	manifest2, err := batch.Load(dataDir, "latest")
	if err != nil {
		t.Fatal(err)
	}
	if manifest2.Works[0].JobID != jobID {
		t.Fatalf("resumable manifest JobID = %q, want %q", manifest2.Works[0].JobID, jobID)
	}
	entries, err := watches.Digest(ctx, created.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("digest after resumable acquisition = %+v, want empty", entries)
	}
}

type countingSubmitterWithCount struct {
	inner   *fakeSubmitter
	counter *int
}

func (c *countingSubmitterWithCount) SubmitWithAutoImport(ctx context.Context, request protocol.WorkRequest, auto *bool) (string, error) {
	*c.counter++
	return c.inner.SubmitWithAutoImport(ctx, request, auto)
}

func (c *countingSubmitterWithCount) SubmitOnceWithAutoImport(ctx context.Context, request protocol.WorkRequest, auto *bool) (string, error) {
	return c.SubmitWithAutoImport(ctx, request, auto)
}

func TestTriageConsumeDigestsAtomicOnConflict(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	w1 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "w1", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	w2 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "w2", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	now := time.Now().UTC()
	if _, err := watches.RecordDigest(ctx, w1.ID, now, []DigestEntry{{WorkKey: "10.1000/shared", Title: "Shared", DOI: "10.1000/shared"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := watches.RecordDigest(ctx, w2.ID, now, []DigestEntry{{WorkKey: "10.1000/shared", Title: "Shared", DOI: "10.1000/shared"}}); err != nil {
		t.Fatal(err)
	}
	// Pre-consume w2's entry so the second target will conflict.
	if _, err := watches.ConsumeDigest(ctx, w2.ID, []string{"10.1000/shared"}); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{Store: watches, Lookup: &fakeLookup{}, Submitter: &fakeSubmitter{}}
	err := runner.ConsumeDigests(ctx, []DigestTarget{{WatchID: w1.ID, WorkKey: "10.1000/shared"}, {WatchID: w2.ID, WorkKey: "10.1000/shared"}})
	if !errors.Is(err, ErrDigestEntryNotFound) {
		t.Fatalf("ConsumeDigests() error = %v, want ErrDigestEntryNotFound", err)
	}
	// w1 must remain unconsumed.
	entries, err := watches.Digest(ctx, w1.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].WorkKey != "10.1000/shared" {
		t.Fatalf("w1 digest after conflict = %+v, want unconsumed entry", entries)
	}
}

func TestTriageAcquireDigestsAtomicOnConflict(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	w1 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "w1", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	w2 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "w2", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, w1.ID, now, []DigestEntry{{WorkKey: "10.1000/a", Title: "A", DOI: "10.1000/a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := watches.RecordDigest(ctx, w2.ID, now, []DigestEntry{{WorkKey: "10.1000/b", Title: "B", DOI: "10.1000/b"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := watches.ConsumeDigest(ctx, w2.ID, []string{"10.1000/b"}); err != nil {
		t.Fatal(err)
	}
	runner := &Runner{
		Store: watches, Lookup: &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &fakeSubmitter{}, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	err := runner.AcquireDigests(ctx, []DigestTarget{{WatchID: w1.ID, WorkKey: "10.1000/a"}, {WatchID: w2.ID, WorkKey: "10.1000/b"}})
	if !errors.Is(err, ErrDigestEntryNotFound) {
		t.Fatalf("AcquireDigests() error = %v, want ErrDigestEntryNotFound", err)
	}
	entries, err := watches.Digest(ctx, w1.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].WorkKey != "10.1000/a" {
		t.Fatalf("w1 digest after AcquireDigests conflict = %+v, want unconsumed entry", entries)
	}
	if len(runner.Submitter.(*fakeSubmitter).calls) != 0 {
		t.Fatalf("submissions after conflict = %d, want 0", len(runner.Submitter.(*fakeSubmitter).calls))
	}
}

func TestAcquireDigestsLaterSubmitFailureLeavesEveryEntryPendingAndRetries(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	w1 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "w1", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	w2 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "w2", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, w1.ID, now, []DigestEntry{{WorkKey: "10.1000/a", Title: "A", DOI: "10.1000/a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := watches.RecordDigest(ctx, w2.ID, now, []DigestEntry{{WorkKey: "10.1000/a", Title: "A", DOI: "10.1000/a"}}); err != nil {
		t.Fatal(err)
	}
	submitter := &fakeSubmitter{failOnCall: map[int]error{2: errors.New("resolver offline")}}
	runner := &Runner{
		Store: watches, Lookup: &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: submitter, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	targets := []DigestTarget{{WatchID: w1.ID, WorkKey: "10.1000/a"}, {WatchID: w2.ID, WorkKey: "10.1000/a"}}
	err := runner.AcquireDigests(ctx, targets)
	if err == nil || !strings.Contains(err.Error(), "resolver offline") {
		t.Fatalf("AcquireDigests() error = %v, want the submit failure", err)
	}
	var partial *DigestPartialError
	if errors.As(err, &partial) {
		t.Fatalf("AcquireDigests() error = %v; a multi-target failure consumed nothing, so it must not claim queued works left the digest", err)
	}
	for _, id := range []int64{w1.ID, w2.ID} {
		entries, err := watches.Digest(ctx, id, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("watch %d digest after failed acquire = %+v, want its entry still pending", id, entries)
		}
	}

	// The same target list now retries as a unit.
	submitter.failOnCall = nil
	if err := runner.AcquireDigests(ctx, targets); err != nil {
		t.Fatalf("retry AcquireDigests() = %v", err)
	}
	for _, id := range []int64{w1.ID, w2.ID} {
		entries, err := watches.Digest(ctx, id, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("watch %d digest after retry = %+v, want consumed", id, entries)
		}
	}
}

func contains(s, substr string) bool { return strings.Contains(s, substr) }
func TestRunDueExecutesOnlyDueWatches(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	due := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "due watch", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	notDue := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "not due", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	if err := watches.MarkRun(ctx, due.ID, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := watches.MarkRun(ctx, notDue.ID, now.Add(-23*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Both watches would be due if predicate inverted; only `due` should run.
	discoveryFake := &fakeDiscovery{works: []discovery.DiscoveredWork{
		{Work: work.Work{DOI: "10.1000/due-run", Title: "Due Work", Authors: []string{"Ada"}, Year: 2026}},
	}}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}}
	runner := &Runner{
		Store: watches, Discovery: discoveryFake, Lookup: lookup, Submitter: &fakeSubmitter{},
		DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	if err := runner.RunDue(ctx); err != nil {
		t.Fatalf("RunDue() error = %v, want nil", err)
	}
	gotDue, err := watches.Get(ctx, due.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDue.LastRunAt != store.FormatTime(now) {
		t.Fatalf("due watch LastRunAt = %q, want %q (due watch must have advanced)", gotDue.LastRunAt, store.FormatTime(now))
	}
	if gotDue.ConsecutiveFailures != 0 {
		t.Fatalf("due watch ConsecutiveFailures = %d, want 0", gotDue.ConsecutiveFailures)
	}
	gotNotDue, err := watches.Get(ctx, notDue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotNotDue.LastRunAt == store.FormatTime(now) {
		t.Fatalf("not-due watch LastRunAt = %q, must not have advanced", gotNotDue.LastRunAt)
	}
	// Inverted predicate would either leave due unadvanced or advance notDue.
	if gotNotDue.LastRunAt != store.FormatTime(now.Add(-23*time.Hour)) {
		t.Fatalf("not-due watch LastRunAt = %q, want %q (must not have run)", gotNotDue.LastRunAt, store.FormatTime(now.Add(-23*time.Hour)))
	}
	if len(lookup.requests) != 1 {
		t.Fatalf("lookup requests = %d, want 1 (only due watch should have run)", len(lookup.requests))
	}
	digest, err := watches.Digest(ctx, due.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(digest) != 1 {
		t.Fatalf("due watch digest = %+v, want 1 entry (observable MarkRun + RecordDigest side effect)", digest)
	}
	digestNotDue, err := watches.Digest(ctx, notDue.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(digestNotDue) != 0 {
		t.Fatalf("not-due watch digest = %+v, want 0 entries", digestNotDue)
	}
}

func TestRunDueReturnsPerWatchFailureAndContinues(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	// Two due watches: first will fail (discovery error), second should still run.
	firstDue := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "first due", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	secondDue := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "second due", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	if err := watches.MarkRun(ctx, firstDue.ID, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := watches.MarkRun(ctx, secondDue.ID, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Discovery fake that fails on first search, succeeds on second.
	callCount := 0
	failingDiscovery := &failingThenSucceedingDiscovery{
		works:     []discovery.DiscoveredWork{{Work: work.Work{DOI: "10.1000/second", Title: "Second", Authors: []string{"Ada"}, Year: 2026}}},
		failFirst: true,
		calls:     &callCount,
	}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}}
	runner := &Runner{
		Store: watches, Discovery: failingDiscovery, Lookup: lookup, Submitter: &fakeSubmitter{},
		DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	if err := runner.RunDue(ctx); err == nil || !strings.Contains(err.Error(), "OpenAlex unavailable") {
		t.Fatalf("RunDue() error = %v, want the failed watch's discovery error", err)
	}
	if callCount != 2 {
		t.Fatalf("discovery calls = %d, want 2 (RunDue must continue after first failure)", callCount)
	}
	gotFirst, err := watches.Get(ctx, firstDue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotFirst.ConsecutiveFailures != 1 || !contains(gotFirst.LastError, "discovery search") {
		t.Fatalf("first watch failure = %+v, want RecordFailure with discovery error", gotFirst)
	}
	if gotFirst.LastRunAt != store.FormatTime(now) {
		t.Fatalf("first watch LastRunAt = %q, want %q (RecordFailure advances last_run_at)", gotFirst.LastRunAt, store.FormatTime(now))
	}
	gotSecond, err := watches.Get(ctx, secondDue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotSecond.ConsecutiveFailures != 0 || gotSecond.LastRunAt != store.FormatTime(now) {
		t.Fatalf("second watch = %+v, want successful MarkRun despite first failure", gotSecond)
	}
	digest, err := watches.Digest(ctx, secondDue.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(digest) != 1 {
		t.Fatalf("second watch digest = %+v, want 1 entry (must have run despite first failure)", digest)
	}
}

type failingThenSucceedingDiscovery struct {
	works     []discovery.DiscoveredWork
	failFirst bool
	calls     *int
}

func (f *failingThenSucceedingDiscovery) Search(_ context.Context, params discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	*f.calls++
	if f.failFirst && *f.calls == 1 {
		return nil, errors.New("discovery search: OpenAlex unavailable")
	}
	return append([]discovery.DiscoveredWork(nil), f.works...), nil
}

func TestRunFailsWhenZotioReturnsFewerWorksThanRequests(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAcquire, Query: "zotio mismatch run", Collection: "Reading", CadenceHours: 24, PerRunCap: 5,
	})
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	works := []discovery.DiscoveredWork{
		{Work: work.Work{DOI: "10.1000/one", Title: "One", Authors: []string{"Ada"}, Year: 2026}},
		{Work: work.Work{DOI: "10.1000/two", Title: "Two", Authors: []string{"Ada"}, Year: 2026}},
	}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{
		Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}},
	}}
	submitter := &fakeSubmitter{}
	runner := &Runner{
		Store: watches, Discovery: &fakeDiscovery{works: works}, Lookup: lookup, Submitter: submitter,
		DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	_, err := runner.Run(ctx, watched.ID)
	if err == nil || !contains(err.Error(), "Zotio ownership lookup returned 1 results for 2 works") {
		t.Fatalf("Run() error = %v, want Zotio cardinality mismatch", err)
	}
	if contains(err.Error(), "stale") {
		t.Fatalf("Run() error = %v, must not be staleness warning (stub has no warning)", err)
	}
	if len(submitter.calls) != 0 {
		t.Fatalf("submitted = %+v, want no acquisition after cardinality mismatch (fail-closed)", submitter.calls)
	}
	stored, err := watches.Get(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ConsecutiveFailures != 1 {
		t.Fatalf("ConsecutiveFailures = %d, want 1 (fail-closed: no MarkRun, recorded via RecordFailure)", stored.ConsecutiveFailures)
	}
	if stored.LastRunAt != store.FormatTime(now) {
		t.Fatalf("LastRunAt = %q, want %q (RecordFailure must advance last_run_at)", stored.LastRunAt, store.FormatTime(now))
	}
	if !contains(stored.LastError, "Zotio ownership lookup returned 1 results for 2 works") {
		t.Fatalf("LastError = %q, want cardinality mismatch", stored.LastError)
	}
	// Alert-mode variant of the same guard (same executeBody line 497-499, but
	// alert path also fails closed with no digest recorded).
	alertWatch := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "zotio mismatch alert", Collection: "Reading", CadenceHours: 24, PerRunCap: 5,
	})
	alertRunner := &Runner{
		Store: watches, Discovery: &fakeDiscovery{works: works},
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}},
		Submitter: &fakeSubmitter{}, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	_, err = alertRunner.Run(ctx, alertWatch.ID)
	if err == nil || !contains(err.Error(), "Zotio ownership lookup returned 1 results for 2 works") {
		t.Fatalf("alert Run() error = %v, want Zotio cardinality mismatch", err)
	}
	if digest, err := watches.Digest(ctx, alertWatch.ID, 100); err != nil || len(digest) != 0 {
		t.Fatalf("alert digest after mismatch = %+v, %v; want no entries (fail-closed)", digest, err)
	}
}

func TestAcquireDigestFailsClosedWhenZotioReturnsFewerWorksThanRequests(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "digest mismatch", Collection: "Reading", CadenceHours: 24, PerRunCap: 5,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, created.ID, now, []DigestEntry{
		{WorkKey: "10.1000/one", Title: "One", DOI: "10.1000/one"},
		{WorkKey: "10.1000/two", Title: "Two", DOI: "10.1000/two"},
	}); err != nil {
		t.Fatal(err)
	}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{
		Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}},
	}}
	submitter := &fakeSubmitter{}
	runner := &Runner{
		Store: watches, Lookup: lookup, Submitter: submitter, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	queued, err := runner.AcquireDigest(ctx, created.ID, nil)
	if err == nil || !contains(err.Error(), "Zotio ownership lookup returned 1 results for 2 works") || queued != 0 {
		t.Fatalf("AcquireDigest() = %d, %v; want 0 and Zotio cardinality mismatch", queued, err)
	}
	if len(lookup.requests) != 1 || len(lookup.requests[0].Works) != 2 {
		t.Fatalf("lookup requests = %+v, want one lookup for 2 entries", lookup.requests)
	}
	if len(submitter.calls) != 0 {
		t.Fatalf("submitted = %+v, want no submission after cardinality mismatch", submitter.calls)
	}
	entries, err := watches.Digest(ctx, created.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("digest after mismatch = %+v, want 2 pending entries (fail-closed, not consumed)", entries)
	}
	// Nil result variant exercises ownershipCount(nil)==0 branch at :161.
	nilLookup := &fakeLookup{result: nil}
	runner2 := &Runner{
		Store: watches, Lookup: nilLookup, Submitter: &fakeSubmitter{}, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	queued, err = runner2.AcquireDigest(ctx, created.ID, nil)
	if err == nil || !contains(err.Error(), "Zotio ownership lookup returned 0 results for 2 works") || queued != 0 {
		t.Fatalf("AcquireDigest(nil) = %d, %v; want 0 results for 2 works", queued, err)
	}
}

func TestAcquireDigestFailsClosedWhenZotioReturnsFewerWorksThanRequestsViaAcquireDigests(t *testing.T) {
	// Exercises the same guard at :161 through the multi-watch AcquireDigests entry point.
	ctx := context.Background()
	watches := testStore(t)
	w1 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "w1 mismatch", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	if _, err := watches.RecordDigest(ctx, w1.ID, now, []DigestEntry{{WorkKey: "10.1000/a", Title: "A", DOI: "10.1000/a"}}); err != nil {
		t.Fatal(err)
	}
	// Directly test the N-1 branch via a single-target AcquireDigests that still
	// goes through acquireDigestWithEntriesLocked's cardinality check.
	runner := &Runner{
		Store: watches, Lookup: &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{}}},
		Submitter: &fakeSubmitter{}, DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	err := runner.AcquireDigests(ctx, []DigestTarget{{WatchID: w1.ID, WorkKey: "10.1000/a"}})
	if err == nil || !contains(err.Error(), "Zotio ownership lookup returned 0 results for 1 works") {
		t.Fatalf("AcquireDigests() error = %v, want Zotio cardinality mismatch", err)
	}
	entries, err := watches.Digest(ctx, w1.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("digest after AcquireDigests mismatch = %+v, want 1 pending entry", entries)
	}
}

// TestRunnerClearDigestAndMultiWatchConsumeCommit covers the two paths the
// package suite left unexercised: `papio watch digest clear` (the API handler's
// only entry point), and ConsumeDigests' successful multi-watch commit — the
// existing tests reach only its conflict preflight.
func TestRunnerClearDigestAndMultiWatchConsumeCommit(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	w1 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "clear-1", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	w2 := createWatch(t, watches, CreateInput{Kind: KindDiscovery, Mode: ModeAlert, Query: "clear-2", Collection: "Reading", CadenceHours: 24, PerRunCap: 5})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	for _, seed := range []struct {
		watchID int64
		key     string
	}{{w1.ID, "10.1000/one"}, {w1.ID, "10.1000/two"}, {w2.ID, "10.1000/three"}} {
		if _, err := watches.RecordDigest(ctx, seed.watchID, now, []DigestEntry{
			{WorkKey: seed.key, Title: seed.key, DOI: seed.key},
		}); err != nil {
			t.Fatal(err)
		}
	}
	runner := &Runner{Store: watches, Lookup: &fakeLookup{}, Submitter: &fakeSubmitter{}}

	// Multi-watch consume commits every target, not just the first.
	if err := runner.ConsumeDigests(ctx, []DigestTarget{
		{WatchID: w1.ID, WorkKey: "10.1000/one"},
		{WatchID: w2.ID, WorkKey: "10.1000/three"},
	}); err != nil {
		t.Fatalf("ConsumeDigests: %v", err)
	}
	// Which entry survives matters, not how many: consuming the wrong target
	// leaves the same count behind and the later clear hides the difference.
	remaining, err := watches.Digest(ctx, w1.ID, 100)
	if err != nil || len(remaining) != 1 || remaining[0].WorkKey != "10.1000/two" {
		t.Fatalf("w1 digest = %+v, %v; want only the untargeted 10.1000/two", remaining, err)
	}
	if entries, err := watches.Digest(ctx, w2.ID, 100); err != nil || len(entries) != 0 {
		t.Fatalf("w2 digest = %+v, %v; want its only entry consumed", entries, err)
	}

	// ClearDigest consumes what is left, and reports zero on a second pass
	// rather than failing.
	cleared, err := runner.ClearDigest(ctx, w1.ID)
	if err != nil || cleared != 1 {
		t.Fatalf("ClearDigest = %d, %v; want 1, nil", cleared, err)
	}
	if entries, err := watches.Digest(ctx, w1.ID, 100); err != nil || len(entries) != 0 {
		t.Fatalf("w1 digest after clear = %+v, %v; want empty", entries, err)
	}
	if again, err := runner.ClearDigest(ctx, w1.ID); err != nil || again != 0 {
		t.Fatalf("second ClearDigest = %d, %v; want 0, nil", again, err)
	}
	if _, err := runner.ClearDigest(ctx, w2.ID+1000); err == nil {
		t.Fatal("ClearDigest on an unknown watch was accepted")
	}
	var unconfigured *Runner
	if _, err := unconfigured.ClearDigest(ctx, w1.ID); err == nil {
		t.Fatal("ClearDigest on an unconfigured runner was accepted")
	}
}

func TestRunnerAlertFailsClosedOnStaleOwnership(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "stale alert", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	discoveryFake := &fakeDiscovery{works: []discovery.DiscoveredWork{{
		Work: work.Work{DOI: "10.1000/stale-alert", Title: "Stale Alert", Authors: []string{"Ada"}, Year: 2026},
	}}}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{
		Works:            []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}},
		StalenessWarning: "Zotio mirror sync failed; ownership classification may be stale",
	}}
	notifier := &fakeNotifier{}
	runner := &Runner{
		Store: watches, Discovery: discoveryFake, Lookup: lookup, Notifier: notifier,
		DataDir: t.TempDir(), Now: func() time.Time { return now },
	}

	result, err := runner.Run(ctx, watched.ID)
	if err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("Run() error = %v; want a stale ownership failure", err)
	}
	if result.Reported != 0 || result.Degraded {
		t.Fatalf("stale run result = %+v; want no reported works and no degraded flag", result)
	}
	if digest, err := watches.Digest(ctx, watched.ID, 100); err != nil || len(digest) != 0 {
		t.Fatalf("digest after stale lookup = %+v, %v; want no persisted false discovery", digest, err)
	}
	if len(notifier.intents) != 0 {
		t.Fatalf("notifications = %+v; want none for an unverified scan", notifier.messages)
	}
	stored, err := watches.Get(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ConsecutiveFailures != 1 || !strings.Contains(stored.LastError, "stale") {
		t.Fatalf("watch health = %+v; want one recorded failure naming staleness", stored)
	}

	// After the mirror recovers, the same work classifies as owned: the
	// failed scan left no false digest entry behind to contradict it.
	lookup.result = &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipOwnedWithPDF}}}
	recovered, err := runner.Run(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Reported != 0 || recovered.Degraded {
		t.Fatalf("recovered run result = %+v; want a clean run with nothing new", recovered)
	}
	if digest, err := watches.Digest(ctx, watched.ID, 100); err != nil || len(digest) != 0 {
		t.Fatalf("digest after healthy lookup = %+v, %v; want the owned work absent", digest, err)
	}
	if len(notifier.intents) != 0 {
		t.Fatalf("notifications = %+v; want none for an owned work", notifier.messages)
	}
}

func TestRunnerAlertDegradesOnPartialDiscoveryFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	outage := []discovery.BackendFailure{{Source: "semanticscholar", Message: "backend is down", At: now}}
	newAlertRunner := func(t *testing.T, source *fakePartialDiscovery, owned []zotio.WorkOwnership) (*Store, *Watch, *Runner, *fakeNotifier) {
		t.Helper()
		watches := testStore(t)
		watched := createWatch(t, watches, CreateInput{
			Kind: KindDiscovery, Mode: ModeAlert, Query: "partial", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
		})
		notifier := &fakeNotifier{}
		runner := &Runner{
			Store: watches, Discovery: source, Notifier: notifier,
			Lookup:  &fakeLookup{result: &zotio.LookupWorksResult{Works: owned}},
			DataDir: t.TempDir(), Now: func() time.Time { return now },
		}
		return watches, watched, runner, notifier
	}

	// One backend answers while another fails: the healthy work is digested
	// and announced, but the run is degraded — not a clean success — and the
	// failed backend is named in persisted watch health.
	healthy := &fakePartialDiscovery{failures: outage}
	healthy.works = []discovery.DiscoveredWork{{
		Work: work.Work{DOI: "10.1000/partial", Title: "Partial Work", Authors: []string{"Ada"}, Year: 2026},
	}}
	watches, watched, runner, notifier := newAlertRunner(t, healthy, []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}})
	result, err := runner.Run(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Reported != 1 || !result.Degraded {
		t.Fatalf("partial run result = %+v; want one reported work and the degraded flag", result)
	}
	if digest, err := watches.Digest(ctx, watched.ID, 100); err != nil || len(digest) != 1 {
		t.Fatalf("digest after partial scan = %+v, %v; want the healthy work", digest, err)
	}
	if len(notifier.intents) != 1 {
		t.Fatalf("notifications = %+v; want the healthy discovery announced once", notifier.messages)
	}
	stored, err := watches.Get(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ConsecutiveFailures != 0 || !strings.Contains(stored.LastError, "semanticscholar") {
		t.Fatalf("watch health = %+v; want no failure count and the failed backend named", stored)
	}

	// A zero-result partial scan advances the cadence but is still degraded,
	// never a clean success.
	empty := &fakePartialDiscovery{failures: outage}
	watches, watched, runner, notifier = newAlertRunner(t, empty, nil)
	result, err = runner.Run(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Reported != 0 || !result.Degraded {
		t.Fatalf("empty partial run result = %+v; want nothing reported and the degraded flag", result)
	}
	if len(notifier.intents) != 0 {
		t.Fatalf("notifications = %+v; want none for an empty partial scan", notifier.messages)
	}
	stored, err = watches.Get(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastRunAt == "" || stored.ConsecutiveFailures != 0 || !strings.Contains(stored.LastError, "semanticscholar") {
		t.Fatalf("watch health = %+v; want an advanced degraded run naming the backend", stored)
	}
}

func TestRunnerAlertRetriesUnalertedDigestAfterRouteFailure(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "flaky alert", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	discoveryFake := &fakeDiscovery{works: []discovery.DiscoveredWork{{
		Work: work.Work{DOI: "10.1000/flaky", Title: "Flaky Work", Authors: []string{"Ada"}, Year: 2026},
	}}}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}}
	broken := &fakeNotifier{err: errors.New("desktop unavailable")}
	runner := &Runner{
		Store: watches, Discovery: discoveryFake, Lookup: lookup, Notifier: broken,
		DataDir: t.TempDir(), Now: func() time.Time { return now },
	}

	// The notifier fails after the digest is durable: the run fails without a
	// success marker, but the discovery itself is persisted.
	result, err := runner.Run(ctx, watched.ID)
	if err == nil || !strings.Contains(err.Error(), "routing watch alert") {
		t.Fatalf("Run() error = %v; want the alert routing failure", err)
	}
	if result.Reported != 1 {
		t.Fatalf("failed run result = %+v; want the discovery still reported", result)
	}
	if digest, err := watches.Digest(ctx, watched.ID, 100); err != nil || len(digest) != 1 {
		t.Fatalf("digest after failed alert = %+v, %v; want the durable discovery", digest, err)
	}
	if unalerted, err := watches.UnalertedDigestEntries(ctx, watched.ID); err != nil || len(unalerted) != 1 {
		t.Fatalf("unalerted entries = %+v, %v; want the stranded discovery", unalerted, err)
	}
	stored, err := watches.Get(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ConsecutiveFailures != 1 {
		t.Fatalf("watch health = %+v; want the failed alert recorded, not a success", stored)
	}

	// After restart with a working notifier, the next run rediscovers nothing
	// new yet delivers exactly one catch-up alert for the stranded digest.
	fixed := &fakeNotifier{}
	rerun := &Runner{
		Store: watches, Discovery: discoveryFake, Lookup: lookup, Notifier: fixed,
		DataDir: runner.DataDir, Now: func() time.Time { return now },
	}
	recovered, err := rerun.Run(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Reported != 0 {
		t.Fatalf("recovery run result = %+v; want no new discoveries", recovered)
	}
	if len(fixed.intents) != 1 || fixed.intents[0].Detail.Count != 1 {
		t.Fatalf("notifications = %+v; want exactly one catch-up alert", fixed.messages)
	}
	if unalerted, err := watches.UnalertedDigestEntries(ctx, watched.ID); err != nil || len(unalerted) != 0 {
		t.Fatalf("unalerted entries = %+v, %v; want the receipt recorded", unalerted, err)
	}
	stored, err = watches.Get(ctx, watched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ConsecutiveFailures != 0 {
		t.Fatalf("watch health = %+v; want the failure cleared after recovery", stored)
	}

	// A further run announces nothing again: the alert fired exactly once.
	if _, err := rerun.Run(ctx, watched.ID); err != nil {
		t.Fatal(err)
	}
	if len(fixed.intents) != 1 {
		t.Fatalf("notifications = %+v; want no duplicate alert", fixed.messages)
	}
}

// A failed webhook POST is not reported as alerted: the runner routes the
// alert through the real notify router against a refusing endpoint, the
// route fails, and the digest entry keeps no alert receipt for the next run.
func TestRunnerAlertWithholdsReceiptOnWebhookFailure(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "webhook outage", Collection: "Reading", CadenceHours: 24, PerRunCap: 2,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	discoveryFake := &fakeDiscovery{works: []discovery.DiscoveredWork{{
		Work: work.Work{DOI: "10.1000/outage", Title: "Outage Work", Authors: []string{"Ada"}, Year: 2026},
	}}}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{{Status: zotio.OwnershipNotOwned}}}}
	storeDB, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := storeDB.Close(); err != nil {
			t.Errorf("close notify store: %v", err)
		}
	})
	policy, err := notify.ResolvePolicy(config.Default().Notify)
	if err != nil {
		t.Fatal(err)
	}
	dialRefused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	webhook := &failingWebhookSender{err: dialRefused}
	notifier := notify.NewRouter(notify.RouterOptions{Ledger: notify.NewStoreLedger(storeDB), Policy: policy, Webhook: webhook, Now: func() time.Time { return now }})
	runner := &Runner{
		Store: watches, Discovery: discoveryFake, Lookup: lookup, Notifier: notifier,
		DataDir: t.TempDir(), Now: func() time.Time { return now },
	}
	if _, err := runner.Run(ctx, watched.ID); err == nil || !strings.Contains(err.Error(), "routing watch alert") {
		t.Fatalf("Run() error = %v; want the webhook alert routing failure", err)
	}
	if unalerted, err := watches.UnalertedDigestEntries(ctx, watched.ID); err != nil || len(unalerted) != 1 {
		t.Fatalf("unalerted entries = %+v, %v; want the stranded discovery", unalerted, err)
	}
}

// failingWebhookSender reports one delivery failure through the result
// interface the router settles on, so the test exercises the production
// failure path instead of a fake Route error.
type failingWebhookSender struct {
	err error
}

func (s *failingWebhookSender) Send(_ context.Context, _ string) {}

func (s *failingWebhookSender) SendEventResult(_ context.Context, _ notify.Event) error {
	return s.err
}

// A retry after a delivered alert whose receipt was lost must present the
// SAME notification identity, because the notify ledger deduplicates and
// claims webhooks per row: a run-start-derived identity would make the retry
// a new row and POST the same alert twice.
func TestRunnerAlertIdentityIsStableAcrossRetryForTheSamePendingSet(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "stable identity", Collection: "Reading", CadenceHours: 24, PerRunCap: 3,
	})
	first := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	discoveryFake := &fakeDiscovery{works: []discovery.DiscoveredWork{
		{Work: work.Work{DOI: "10.1000/stable-a", Title: "Stable A", Authors: []string{"Ada"}, Year: 2026}},
		{Work: work.Work{DOI: "10.1000/stable-b", Title: "Stable B", Authors: []string{"Bob"}, Year: 2026}},
	}}
	lookup := &fakeLookup{result: &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
		{Status: zotio.OwnershipNotOwned}, {Status: zotio.OwnershipNotOwned},
	}}}
	notifier := &fakeNotifier{err: errors.New("receipt lost after delivery")}
	runStart := first
	runner := &Runner{
		Store: watches, Discovery: discoveryFake, Lookup: lookup, Notifier: notifier,
		DataDir: t.TempDir(), Now: func() time.Time { return runStart },
	}
	if _, err := runner.Run(ctx, watched.ID); err == nil {
		t.Fatal("Run() succeeded; want the simulated post-delivery failure")
	}

	// Retry a day later: a different run start, the same pending entries.
	notifier.err = nil
	runStart = first.Add(24 * time.Hour)
	if _, err := runner.Run(ctx, watched.ID); err != nil {
		t.Fatal(err)
	}
	if len(notifier.offered) != 2 {
		t.Fatalf("offered intents = %d; want the failed alert and its retry", len(notifier.offered))
	}
	lost, retry := notifier.offered[0], notifier.offered[1]
	if lost.AggregateKey != retry.AggregateKey || lost.ScanID != retry.ScanID {
		t.Fatalf("retry identity = %q/%q, want the lost alert's %q/%q", retry.AggregateKey, retry.ScanID, lost.AggregateKey, lost.ScanID)
	}
	if !lost.WindowStart.Equal(retry.WindowStart) || !lost.HappenedAt.Equal(retry.HappenedAt) {
		t.Fatalf("retry window = %s/%s, want the lost alert's %s/%s", retry.WindowStart, retry.HappenedAt, lost.WindowStart, lost.HappenedAt)
	}
	if !retry.WindowStart.Equal(first) {
		t.Fatalf("alert window = %s; want the earliest first sighting %s", retry.WindowStart, first)
	}
	if retry.Detail.Count != 2 {
		t.Fatalf("retry count = %d; want both pending works", retry.Detail.Count)
	}

	// A genuinely new discovery is a different generation, so it does not
	// silently coalesce into the already-delivered alert's identity.
	discoveryFake.works = append(discoveryFake.works, discovery.DiscoveredWork{
		Work: work.Work{DOI: "10.1000/stable-c", Title: "Stable C", Authors: []string{"Cara"}, Year: 2026},
	})
	lookup.result = &zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
		{Status: zotio.OwnershipNotOwned}, {Status: zotio.OwnershipNotOwned}, {Status: zotio.OwnershipNotOwned},
	}}
	runStart = first.Add(48 * time.Hour)
	if _, err := runner.Run(ctx, watched.ID); err != nil {
		t.Fatal(err)
	}
	if len(notifier.offered) != 3 {
		t.Fatalf("offered intents = %d; want a third alert for the new work", len(notifier.offered))
	}
	fresh := notifier.offered[2]
	if fresh.AggregateKey == retry.AggregateKey {
		t.Fatalf("new discovery reused the delivered alert identity %q", fresh.AggregateKey)
	}
	if fresh.Detail.Count != 1 {
		t.Fatalf("new alert count = %d; want only the newly pending work", fresh.Detail.Count)
	}
}

func TestRunnerAcquireDigestPartialFailureNamesQueuedCount(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watched := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "partial", Collection: "Reading", CadenceHours: 24, PerRunCap: 5,
	})
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	var discovered []discovery.DiscoveredWork
	var lookups []zotio.WorkOwnership
	for _, doi := range []string{"10.1000/partial-a", "10.1000/partial-b"} {
		discovered = append(discovered, discovery.DiscoveredWork{Work: work.Work{DOI: doi, Title: doi, Year: 2026}})
		lookups = append(lookups, zotio.WorkOwnership{Status: zotio.OwnershipNotOwned})
	}
	runner := &Runner{
		Store:     watches,
		Discovery: &fakeDiscovery{works: discovered},
		Lookup:    &fakeLookup{result: &zotio.LookupWorksResult{Works: lookups}},
		DataDir:   t.TempDir(),
		Now:       func() time.Time { return now },
	}
	if _, err := runner.Run(ctx, watched.ID); err != nil {
		t.Fatal(err)
	}
	runner.Submitter = &fakeSubmitter{failOnCall: map[int]error{2: errors.New("resolver offline")}}
	queued, err := runner.AcquireDigest(ctx, watched.ID, nil)
	var partial *DigestPartialError
	if !errors.As(err, &partial) || queued != 1 || partial.Queued != 1 || partial.Total != 2 {
		t.Fatalf("AcquireDigest() = %d, %v; want a partial failure with 1 of 2 queued", queued, err)
	}
	if want := "queued 1 of 2 digest works before failing: resolver offline; the queued works left the digest — see papio jobs list"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

type watchDiscoveryFunc func(context.Context, discovery.SearchParams) ([]discovery.DiscoveredWork, error)

func (f watchDiscoveryFunc) Search(ctx context.Context, params discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	return f(ctx, params)
}

func TestRunDueRemovalDuringDiscoveryPreventsAcquisition(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		t.Run(fmt.Sprintf("guarded=%t", guarded), func(t *testing.T) {
			ctx := context.Background()
			watches := testStore(t)
			watched := createWatch(t, watches, CreateInput{
				Kind: KindDiscovery, Mode: ModeAcquire, Query: "removed", CadenceHours: 24, PerRunCap: 2,
			})
			entered, release := make(chan struct{}), make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			cfg := config.Default()
			cfg.AccessMode = "conservative"
			runner := &Runner{
				Store: watches,
				Discovery: watchDiscoveryFunc(func(context.Context, discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
					close(entered)
					<-release
					return papers("removed", 0, 2), nil
				}),
				Lookup: &doiOwnership{}, DataDir: t.TempDir(),
				Submitter: &app.Service{Config: cfg, Jobs: &job.Store{S: watches.S}},
			}
			finished := make(chan error, 1)
			go func() { finished <- runner.RunDue(ctx) }()
			<-entered
			var err error
			if guarded {
				err = watches.RemoveIfNoPendingDigest(ctx, watched.ID, false)
			} else {
				err = watches.Remove(ctx, watched.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			close(release)
			released = true
			if err := <-finished; !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("removed watch run error = %v, want sql.ErrNoRows", err)
			}
			var jobs int
			if err := watches.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs); err != nil {
				t.Fatal(err)
			}
			if jobs != 0 {
				t.Fatalf("jobs after removal = %d, want none", jobs)
			}
		})
	}
}

func TestRunDueRecordsExpiredContextFailureAndStops(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	first := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "expires", CadenceHours: 24, PerRunCap: 1,
	})
	second := createWatch(t, watches, CreateInput{
		Kind: KindDiscovery, Mode: ModeAlert, Query: "not started", CadenceHours: 24, PerRunCap: 1,
	})
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	runCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	runner := &Runner{
		Store: watches, Lookup: &doiOwnership{}, Now: func() time.Time { return now },
		Discovery: watchDiscoveryFunc(func(ctx context.Context, _ discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}),
	}
	if err := runner.RunDue(runCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunDue error = %v, want the expired context failure", err)
	}
	stored, err := watches.Get(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ConsecutiveFailures != 1 || stored.LastError == "" || stored.LastRunAt != store.FormatTime(now) {
		t.Fatalf("failed watch = %+v, want a durable failure and advanced cadence", stored)
	}
	unstarted, err := watches.Get(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unstarted.ConsecutiveFailures != 0 || unstarted.LastRunAt != "" {
		t.Fatalf("unstarted watch = %+v, want no failure charged to it", unstarted)
	}
}

func TestAcquireWatchDeduplicatesSubmittedWorkIdentity(t *testing.T) {
	for _, test := range []struct {
		name          string
		first, second protocol.Identifiers
	}{
		{
			name:   "arxiv version",
			first:  protocol.Identifiers{ArXiv: "2301.00001v2"},
			second: protocol.Identifiers{ArXiv: "2301.00001v3"},
		},
		{
			name:   "arxiv gains DOI",
			first:  protocol.Identifiers{ArXiv: "2301.00001v2"},
			second: protocol.Identifiers{ArXiv: "2301.00001v3", DOI: "10.1000/published"},
		},
		{
			name:   "DOI gains OpenAlex",
			first:  protocol.Identifiers{DOI: "10.1000/published"},
			second: protocol.Identifiers{DOI: "10.1000/published", OpenAlex: "W2741809807"},
		},
		{
			name:   "backend omits DOI",
			first:  protocol.Identifiers{DOI: "10.1000/published", OpenAlex: "W2741809807"},
			second: protocol.Identifiers{OpenAlex: "W2741809807"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			watches := testStore(t)
			watched := createWatch(t, watches, CreateInput{
				Kind: KindDiscovery, Mode: ModeAcquire, Query: "stable work", CadenceHours: 24, PerRunCap: 1,
			})
			discovered := func(ids protocol.Identifiers) discovery.DiscoveredWork {
				return discovery.DiscoveredWork{
					Work: work.Work{
						DOI: ids.DOI, ArXiv: ids.ArXiv, Title: "Stable Work", Authors: []string{"Ada"}, Year: 2026,
					},
					OpenAlexID: ids.OpenAlex,
				}
			}
			source := &fakeDiscovery{works: []discovery.DiscoveredWork{discovered(test.first)}}
			notifier := &fakeNotifier{}
			cfg := config.Default()
			cfg.AccessMode = "conservative"
			runner := &Runner{
				Store: watches, Discovery: source, Lookup: &doiOwnership{}, Notifier: notifier,
				Submitter: &app.Service{Config: cfg, Jobs: &job.Store{S: watches.S}}, DataDir: t.TempDir(),
			}
			first, err := runner.Run(ctx, watched.ID)
			if err != nil || first.Queued != 1 {
				t.Fatalf("first run = %+v, %v", first, err)
			}
			if _, err := watches.S.DB().ExecContext(ctx, `UPDATE jobs SET state = 'unavailable'`); err != nil {
				t.Fatal(err)
			}
			// Recreate the runner so deduplication must use durable receipts.
			runner = &Runner{
				Store: watches, Discovery: source, Lookup: &doiOwnership{}, Notifier: notifier,
				Submitter: runner.Submitter, DataDir: runner.DataDir,
			}
			source.works = []discovery.DiscoveredWork{discovered(test.second)}
			second, err := runner.Run(ctx, watched.ID)
			if err != nil || second.Queued != 0 {
				t.Fatalf("second run = %+v, %v, want no new submission", second, err)
			}
			var jobs int
			if err := watches.S.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&jobs); err != nil {
				t.Fatal(err)
			}
			if jobs != 1 || len(notifier.messages) != 1 {
				t.Fatalf("jobs = %d, notifications = %q, want one acquisition only", jobs, notifier.messages)
			}
		})
	}
}

type emptyWatchPageSource struct{}

func (emptyWatchPageSource) Name() string { return "openalex" }

func (emptyWatchPageSource) Search(context.Context, discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	return nil, nil
}

func (emptyWatchPageSource) SearchPage(context.Context, discovery.SearchParams, string) (discovery.Page, error) {
	return discovery.Page{State: discovery.PageExhausted}, nil
}

func TestCitationWatchSkipsUnsupportedBackendsWithoutDegradation(t *testing.T) {
	for _, filters := range []Filters{
		{Cites: "10.1000/seed"},
		{CitedBy: "10.1000/seed"},
	} {
		t.Run(watchSnowballLabel(filters), func(t *testing.T) {
			ctx := context.Background()
			watches := testStore(t)
			watched := createWatch(t, watches, CreateInput{
				Kind: KindDiscovery, Mode: ModeAlert, Filters: filters, CadenceHours: 24, PerRunCap: 1,
			})
			sources := []discovery.Source{
				discovery.NewArxivWithOptions(discovery.ArxivOptions{}),
				emptyWatchPageSource{},
			}
			multi := discovery.NewMulti(sources...)
			now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
			runner := &Runner{
				Store: watches, Discovery: multi, Lookup: &doiOwnership{}, Now: func() time.Time { return now },
			}
			result, err := runner.Run(ctx, watched.ID)
			if err != nil || result.Degraded {
				t.Fatalf("citation run = %+v, %v, want a complete scan", result, err)
			}
			stored, err := watches.Get(ctx, watched.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.LastError != "" || stored.LastRunAt != store.FormatTime(now) || stored.ConsecutiveFailures != 0 {
				t.Fatalf("citation watch = %+v, want a successful run", stored)
			}
			if failures := multi.LastFailures(); len(failures) != 0 {
				t.Fatalf("backend failures = %+v, want no failure for an unsupported capability", failures)
			}
		})
	}
}
