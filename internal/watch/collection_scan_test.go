// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"papio/internal/app"
	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/job"
	"papio/internal/protocol"
)

// Run the real OpenAlex resolver, OR filters, and opaque continuation tokens.
// Each distinct 50-DOI group has its own stream of citing papers.
type citationHTTP struct {
	resolved []string
	pages    []string
	fail     string
	deep     bool
}

func citationResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func (c *citationHTTP) Do(req *http.Request) (*http.Response, error) {
	q := req.URL.Query()
	kind, filter, _ := strings.Cut(q.Get("filter"), ":")
	ids := strings.Split(filter, "|")
	if len(ids) > 50 {
		return nil, errors.New("too many seeds")
	}
	if kind == "doi" {
		c.resolved = append(c.resolved, ids...)
		if ids[0] == c.fail {
			return nil, errors.New("lookup refused")
		}
		var rows []string
		for _, doi := range ids {
			id := strings.TrimPrefix(doi, "10.5555/")
			rows = append(rows, fmt.Sprintf(`{"doi":%q,"id":"https://openalex.org/W%s"}`, doi, id))
		}
		return citationResponse(`{"results":[` + strings.Join(rows, ",") + `]}`), nil
	}
	if kind != "cites" {
		return nil, errors.New("unrestricted search")
	}
	key := ids[0] + ":" + q.Get("cursor")
	c.pages = append(c.pages, key)
	if key == c.fail {
		return nil, errors.New("search refused")
	}
	suffix, next := "new", ""
	if c.deep && q.Get("cursor") == "*" {
		next = "older"
	} else if q.Get("cursor") == "older" {
		suffix = "old"
	}
	return citationResponse(fmt.Sprintf(`{"meta":{"next_cursor":%q},"results":[{"doi":"10.5555/hit-%s-%s","title":"Paper %s %s"}]}`, next, ids[0], suffix, ids[0], suffix)), nil
}

func largeCollection(n int) *fakeCollections {
	c := &fakeCollections{dois: []string{"not-a-doi", "10.5555/1000"}}
	for i := n - 1; i >= 0; i-- {
		c.dois = append(c.dois, fmt.Sprintf("10.5555/%d", 1000+i))
	}
	return c
}

func citationRunner(watches *Store, source *citationHTTP, collections *fakeCollections) *Runner {
	multi := discovery.NewMulti(discovery.NewWithOptions(discovery.Options{Client: source, ContactEmail: "reader@example.test"}))
	return &Runner{Store: watches, Discovery: multi, Lookup: &doiOwnership{}, Collections: collections}
}

func TestCollectionCitationRotationSurvivesRestartAndEdits(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watch := createWatch(t, watches, CreateInput{Mode: ModeAlert, CadenceHours: 24, PerRunCap: 50, Filters: Filters{CitesCollection: "ABCD2345"}})
	collection := largeCollection(501)
	source := &citationHTTP{}
	first, err := citationRunner(watches, source, collection).Run(ctx, watch.ID)
	if err != nil || !first.Degraded || first.Reported != 10 || len(source.resolved) != 500 || len(source.pages) != 10 {
		t.Fatalf("first window = %+v, %v, %d DOI lookups, pages %v", first, err, len(source.resolved), source.pages)
	}
	stored, err := watches.Get(ctx, watch.ID)
	if err != nil || !strings.Contains(stored.LastError, "500 of 501 distinct DOIs") {
		t.Fatalf("rotation progress = %+v, %v", stored, err)
	}
	// Remove two earlier seeds, including the boundary, and append a new
	// tail. A numerical offset would miss the original last paper.
	collection.dois = slices.DeleteFunc(collection.dois, func(s string) bool { return s == "10.5555/1001" || s == "10.5555/1499" })
	collection.dois = append(collection.dois, "10.5555/1501")
	source = &citationHTTP{}
	second, err := citationRunner(watches, source, collection).Run(ctx, watch.ID)
	if err != nil || second.Reported != 1 || !slices.Equal(source.pages, []string{"W1500:*"}) {
		t.Fatalf("tail = %+v, %v, pages %v", second, err, source.pages)
	}
	source = &citationHTTP{}
	if _, err := citationRunner(watches, source, collection).Run(ctx, watch.ID); err != nil || source.resolved[0] != "10.5555/1000" || !slices.Contains(source.resolved, "10.5555/1501") {
		t.Fatalf("next sweep missed the new tail or failed to wrap: %v, %v", source.pages, err)
	}
}

func TestCollectionCitationCapCannotStarveTailOrDeeperPages(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watch := createWatch(t, watches, CreateInput{Mode: ModeAlert, CadenceHours: 24, PerRunCap: 1, Filters: Filters{CitesCollection: "ABCD2345"}})
	collection := largeCollection(501)
	source := &citationHTTP{deep: true}
	for _, cursor := range []string{"*", "older"} {
		for i := range 11 {
			source.pages = nil
			result, err := citationRunner(watches, source, collection).Run(ctx, watch.ID)
			want := fmt.Sprintf("W%d:%s", 1000+50*i, cursor)
			if err != nil || result.Reported != 1 || !slices.Equal(source.pages, []string{want}) {
				t.Fatalf("wanted %s: %+v, %v, pages %v", want, result, err, source.pages)
			}
		}
	}
	if entries, err := watches.Digest(ctx, watch.ID, 50); err != nil || len(entries) != 22 {
		t.Fatalf("digest = %d entries, %v; want each distinct citing paper once", len(entries), err)
	}
}

func TestCollectionCitationPartialFailuresRetryWithoutBlockingLaterGroups(t *testing.T) {
	for _, failure := range []string{"10.5555/1050", "W1050:*"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			watches := testStore(t)
			watch := createWatch(t, watches, CreateInput{Mode: ModeAlert, CadenceHours: 24, PerRunCap: 10, Filters: Filters{CitesCollection: "ABCD2345"}})
			collection := largeCollection(101)
			source := &citationHTTP{fail: failure}
			for i, want := range []string{"W1000", "W1100", "W1050"} {
				if i == 2 {
					source.fail = ""
				}
				source.pages = nil
				result, err := citationRunner(watches, source, collection).Run(ctx, watch.ID)
				if err != nil || result.Reported != 1 || (i < 2 && !result.Degraded) || !slices.Contains(source.pages, want+":*") {
					t.Fatalf("run %d: %+v, %v, pages %v", i, result, err, source.pages)
				}
			}
		})
	}
}

func TestCollectionCitationBudgetRetriesTheUnansweredPage(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watch := createWatch(t, watches, CreateInput{Mode: ModeAlert, CadenceHours: 24, PerRunCap: 1, Filters: Filters{CitesCollection: "ABCD2345"}})
	collection := largeCollection(1)
	source := &citationHTTP{deep: true, fail: "W1000:older"}
	r := citationRunner(watches, source, collection)
	r.Lookup = &doiOwnership{owned: map[string]bool{"10.5555/hit-w1000-new": true}}
	if result, err := r.Run(ctx, watch.ID); err != nil || !result.Degraded || result.Reported != 0 {
		t.Fatalf("failed continuation = %+v, %v", result, err)
	}
	source.pages, source.fail = nil, ""
	result, err := citationRunner(watches, source, collection).Run(ctx, watch.ID)
	if err != nil || result.Reported != 1 || !slices.Equal(source.pages, []string{"W1000:older"}) {
		t.Fatalf("resumed = %+v, %v, pages %v", result, err, source.pages)
	}
}

func TestCollectionCitationLookupFailureKeepsCachedHitsAndRetriesUnresolvedSeeds(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watch := createWatch(t, watches, CreateInput{Mode: ModeAlert, CadenceHours: 24, Filters: Filters{CitesCollection: "ABCD2345"}})
	collection := largeCollection(2)
	source := &citationHTTP{fail: "10.5555/1000"}
	r := citationRunner(watches, source, collection)
	r.seedIDs = map[string]string{"10.5555/1001": "W1001"}
	if result, err := r.Run(ctx, watch.ID); err != nil || !result.Degraded || result.Reported != 1 || !slices.Equal(source.pages, []string{"W1001:*"}) {
		t.Fatalf("partial mapping = %+v, %v, pages %v", result, err, source.pages)
	}
	source.pages, source.fail = nil, ""
	result, err := citationRunner(watches, source, collection).Run(ctx, watch.ID)
	if err != nil || result.Reported != 1 || !slices.Equal(source.pages, []string{"W1000:*"}) {
		t.Fatalf("resumed = %+v, %v, pages %v", result, err, source.pages)
	}
}

func TestCollectionCitationPartialSubmissionReplaysFailedPaper(t *testing.T) {
	ctx := context.Background()
	watches := testStore(t)
	watch := createWatch(t, watches, CreateInput{Mode: ModeAcquire, CadenceHours: 24, PerRunCap: 2, Filters: Filters{CitesCollection: "ABCD2345"}})
	collection := largeCollection(101)
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	service := &app.Service{Config: cfg, Jobs: &job.Store{S: watches.S}}
	var calls []string
	submitter := manifestSubmitterFunc(func(ctx context.Context, request protocol.WorkRequest, auto *bool) (string, error) {
		calls = append(calls, request.Identifiers.DOI)
		if len(calls) == 2 {
			return "", errors.New("offline")
		}
		return service.SubmitOnceWithAutoImport(ctx, request, auto)
	})
	dir := t.TempDir()
	for i, want := range []int{1, 2} {
		r := citationRunner(watches, &citationHTTP{}, collection)
		r.DataDir, r.Submitter = dir, submitter
		result, err := r.Run(ctx, watch.ID)
		if err != nil || result.Queued != want || result.Failed != 1-i {
			t.Fatalf("run %d: %+v, %v", i, result, err)
		}
	}
	if want := []string{"10.5555/hit-w1000-new", "10.5555/hit-w1050-new", "10.5555/hit-w1050-new", "10.5555/hit-w1100-new"}; !slices.Equal(calls, want) {
		t.Fatalf("unexpected submission sequence: %v", calls)
	}
}
