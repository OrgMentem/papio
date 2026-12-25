// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/protocol"
	"papio/internal/zotio"
)

const testORCID = "0000-0002-1825-0097"

// stubOpenAlex answers only the filters a follow watch must send, so a dropped
// filter returns another author's paper instead of passing unnoticed.
func stubOpenAlex(t *testing.T) (*discovery.Multi, *[]string) {
	t.Helper()
	filters := &[]string{}
	row := func(id, doi string) string {
		return fmt.Sprintf(`{"id":"https://openalex.org/%s","doi":"https://doi.org/%s","title":"%s","publication_year":2026,"authorships":[{"author":{"display_name":"Ada Example"}}]}`, id, doi, id)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		filter := r.URL.Query().Get("filter")
		*filters = append(*filters, filter)
		body := row("W66", "10.1000/other-author")
		switch filter {
		case "author.orcid:https://orcid.org/" + testORCID:
			body = row("W1", "10.1000/one") + "," + row("W2", "10.1000/two")
		case "doi:10.1000/seed-a|10.1000/seed-b":
			body = row("W20", "10.1000/seed-b") + "," + row("W10", "10.1000/seed-a")
		case "cites:W10|W20":
			body = row("W3", "10.1000/citing")
		}
		_, _ = fmt.Fprintf(w, `{"meta":{"next_cursor":null},"results":[%s]}`, body)
	}))
	t.Cleanup(server.Close)
	return discovery.NewMulti(discovery.NewWithOptions(discovery.Options{
		Client: http.DefaultClient, ContactEmail: "researcher@example.org", BaseURL: server.URL + "/works",
	})), filters
}

func digestDOIs(t *testing.T, watches *Store, id int64) string {
	t.Helper()
	entries, err := watches.Digest(context.Background(), id, 50)
	if err != nil {
		t.Fatal(err)
	}
	dois := map[string]bool{}
	for _, entry := range entries {
		dois[entry.DOI] = true
	}
	out := []string{}
	for _, doi := range []string{"10.1000/one", "10.1000/two", "10.1000/citing", "10.1000/other-author"} {
		if dois[doi] {
			out = append(out, strings.TrimPrefix(doi, "10.1000/"))
		}
	}
	return strings.Join(out, ",")
}

func TestAuthorAlertWatchReportsOnlyThatAuthorOnce(t *testing.T) {
	multi, _ := stubOpenAlex(t)
	watches := testStore(t)
	runner := &Runner{Store: watches, Discovery: multi, Lookup: &doiOwnership{}, DataDir: t.TempDir()}
	created, err := runner.Add(context.Background(), CreateInput{
		Mode: ModeAlert, CadenceHours: 168, Filters: Filters{AuthorID: "https://orcid.org/" + testORCID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Filters.AuthorID != testORCID || created.Filters.Source != "openalex" || created.Label != "author: "+testORCID {
		t.Fatalf("created = %+v", created)
	}
	first, err := runner.Run(context.Background(), created.ID)
	if err != nil || first.Reported != 2 || first.Degraded {
		t.Fatalf("first run = %+v, %v", first, err)
	}
	second, err := runner.Run(context.Background(), created.ID)
	if err != nil || second.Reported != 0 {
		t.Fatalf("second run = %+v, %v; want no duplicate", second, err)
	}
	if got := digestDOIs(t, watches, created.ID); got != "one,two" {
		t.Fatalf("digest = %q", got)
	}
}

type fakeCollections struct {
	dois []string
	err  error
}

func (f *fakeCollections) CollectionDOIs(context.Context, string) ([]string, error) {
	return f.dois, f.err
}

func TestCollectionCitationWatchFollowsEverySeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.bib")
	if err := os.WriteFile(path, []byte("@article{a, title={A}, doi={10.1000/seed-a}}\n@article{b, title={B}, doi={10.1000/seed-b}}\n@book{c, title={No DOI}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, filters := range map[string]Filters{
		"library source":    {CitesLibrary: "group"},
		"zotero collection": {CitesCollection: "ABCD2345"},
	} {
		t.Run(name, func(t *testing.T) {
			multi, requests := stubOpenAlex(t)
			watches := testStore(t)
			runner := &Runner{
				Store: watches, Discovery: multi, Lookup: &doiOwnership{}, DataDir: t.TempDir(),
				LibrarySources: []config.LibrarySource{{Name: "group", Kind: config.LibraryKindFile, Path: path, Claim: config.LibraryClaimRecordPresent}},
				Collections:    &fakeCollections{dois: []string{"10.1000/seed-b", "10.1000/seed-a", "10.1000/SEED-A"}},
			}
			created, err := runner.Add(context.Background(), CreateInput{Mode: ModeAlert, CadenceHours: 24, Filters: filters})
			if err != nil {
				t.Fatal(err)
			}
			result, err := runner.Run(context.Background(), created.ID)
			if err != nil || result.Reported != 1 {
				t.Fatalf("run = %+v, %v (requests %q)", result, err, *requests)
			}
			if got := digestDOIs(t, watches, created.ID); got != "citing" {
				t.Fatalf("digest = %q (requests %q)", got, *requests)
			}
			before := len(*requests)
			if _, err := runner.Run(context.Background(), created.ID); err != nil || len(*requests) != before+1 || (*requests)[before] != "cites:W10|W20" {
				t.Fatalf("unchanged seed set should cost only the citation search: %q, %v", *requests, err)
			}
		})
	}
}

func TestCollectionCitationWatchSeedOutcomes(t *testing.T) {
	multi, requests := stubOpenAlex(t)
	watches := testStore(t)
	collections := &fakeCollections{}
	runner := &Runner{Store: watches, Discovery: multi, Lookup: &doiOwnership{}, Collections: collections, DataDir: t.TempDir()}
	created, err := runner.Add(context.Background(), CreateInput{Mode: ModeAlert, CadenceHours: 24, Filters: Filters{CitesCollection: "ABCD2345"}})
	if err != nil {
		t.Fatal(err)
	}
	// An empty collection is reported, does not search without its filter, and
	// does not count toward the disable threshold.
	result, err := runner.Run(context.Background(), created.ID)
	if err != nil || !result.Degraded || result.Reported != 0 || len(*requests) != 0 {
		t.Fatalf("empty collection run = %+v, %v, requests %q", result, err, *requests)
	}
	stored, _ := watches.Get(context.Background(), created.ID)
	if !strings.Contains(stored.LastError, "no paper with a DOI") || stored.ConsecutiveFailures != 0 {
		t.Fatalf("stored = %+v", stored)
	}
	// An unreadable collection is a failure, not an empty one.
	collections.err = errors.New("zotio is not running")
	if _, err := runner.Run(context.Background(), created.ID); err == nil {
		t.Fatal("an unreadable collection must fail the run")
	}
	// Seeds past the bound are named.
	collections.err = nil
	for i := range discovery.MaxCitesWorks + 1 {
		collections.dois = append(collections.dois, fmt.Sprintf("10.1000/x%d", i))
	}
	if _, note, err := runner.citationSeeds(context.Background(), *created); err != nil || note == "" {
		t.Fatalf("oversized collection note = %q, %v", note, err)
	}
}

func TestFollowWatchValidation(t *testing.T) {
	watches := testStore(t)
	for _, tc := range []struct {
		name  string
		input CreateInput
		ok    bool
	}{
		{"author and venue", CreateInput{Filters: Filters{AuthorID: "A1", SourceISSN: "2167-8359"}}, true},
		{"query and venue", CreateInput{Query: "q", Filters: Filters{SourceISSN: "S1"}}, true},
		{"query and seed pinned", CreateInput{Query: "q", Filters: Filters{Cites: "10.1000/a", Source: "openalex"}}, true},
		{"query pinned to arxiv", CreateInput{Query: "q", Filters: Filters{Source: "arxiv"}}, true},
		{"query and seed unpinned", CreateInput{Query: "q", Filters: Filters{Cites: "10.1000/a"}}, false},
		{"seed pinned to arxiv", CreateInput{Filters: Filters{Cites: "10.1000/a", Source: "arxiv"}}, false},
		{"author pinned elsewhere", CreateInput{Filters: Filters{AuthorID: "A1", Source: "semanticscholar"}}, false},
		{"unknown source", CreateInput{Query: "q", Filters: Filters{Source: "scholar"}}, false},
		{"bad orcid", CreateInput{Filters: Filters{AuthorID: "0000-0002-1825-0098"}}, false},
		{"collection name for key", CreateInput{Filters: Filters{CitesCollection: "AI reading"}}, false},
		{"two citation targets", CreateInput{Filters: Filters{Cites: "10.1000/a", CitesLibrary: "group"}}, false},
		{"backfill", CreateInput{Kind: KindBackfill, Filters: Filters{AuthorID: "A1"}}, false},
	} {
		tc.input.CadenceHours = 24
		created, err := watches.Create(context.Background(), tc.input)
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalidInput)) {
			t.Errorf("%s: %+v, %v; want ok=%t", tc.name, created, err, tc.ok)
		}
	}
}

func TestAddRefusesWhatTheDaemonCannotRun(t *testing.T) {
	runner := &Runner{Store: testStore(t), Discovery: discovery.NewMulti(discovery.NewArxivWithOptions(discovery.ArxivOptions{Client: http.DefaultClient}))}
	add := func(filters Filters) error {
		_, err := runner.Add(context.Background(), CreateInput{CadenceHours: 24, Filters: filters})
		return err
	}
	if err := add(Filters{AuthorID: "A1"}); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("without openalex: %v", err)
	}
	runner.Discovery, _ = stubOpenAlex(t)
	if err := add(Filters{CitesCollection: "ABCD2345"}); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("without zotio: %v", err)
	}
	if err := add(Filters{CitesLibrary: "missing"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("unknown library source: %v", err)
	}
}

func TestEditKeepsFollowTargets(t *testing.T) {
	watches := testStore(t)
	created := createWatch(t, watches, CreateInput{CadenceHours: 24, Filters: Filters{AuthorID: "A1"}})
	from := 2025
	updated, err := watches.Edit(context.Background(), EditInput{ID: created.ID, YearFrom: &from})
	if err != nil || updated.Filters != (Filters{AuthorID: "A1", Source: "openalex", YearFrom: 2025}) {
		t.Fatalf("edited = %+v, %v", updated, err)
	}
}

// The Zotio lookup refuses more than 50 works, and the first page of a
// collection citation watch can hold more.
func TestZotioOwnershipIsLookedUpInBatches(t *testing.T) {
	lookup := &batchLookup{}
	runner := &Runner{Lookup: lookup}
	requests := appendDiscoveredRequests(nil, map[string]struct{}{}, papers("p", 0, 120))
	works := make([]protocol.WorkRequest, len(requests))
	for i, request := range requests {
		works[i] = request.Work
	}
	unowned, err := runner.unownedByZotio(context.Background(), works)
	if err != nil || len(unowned) != 120 {
		t.Fatalf("unowned = %d, %v", len(unowned), err)
	}
	if got := fmt.Sprint(lookup.sizes, lookup.localOnly); got != "[50 50 20] [false true true]" {
		t.Fatalf("batches = %s", got)
	}
}

type batchLookup struct {
	doiOwnership
	sizes     []int
	localOnly []bool
}

func (b *batchLookup) LookupWorks(ctx context.Context, request zotio.LookupWorksRequest) (*zotio.LookupWorksResult, error) {
	b.sizes = append(b.sizes, len(request.Works))
	b.localOnly = append(b.localOnly, request.LocalOnly)
	return b.doiOwnership.LookupWorks(ctx, request)
}
