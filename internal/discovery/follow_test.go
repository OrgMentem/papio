// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// openAlexStub records every request and answers with the given function.
func openAlexStub(t *testing.T, answer func(url.Values) string) (*Client, *[]url.Values) {
	t.Helper()
	requests := &[]url.Values{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.URL.Query())
		_, _ = w.Write([]byte(answer(r.URL.Query())))
	}))
	t.Cleanup(server.Close)
	return NewWithOptions(Options{Client: http.DefaultClient, ContactEmail: "researcher@example.org", BaseURL: server.URL + "/works"}), requests
}

func workIDs(from, count int) []string {
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("W%d", from+i)
	}
	return ids
}

func TestFollowTargetsBuildOpenAlexFilters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params SearchParams
		want   string
	}{
		{"orcid", SearchParams{AuthorID: "https://orcid.org/0000-0002-1825-0097"}, "author.orcid:https://orcid.org/0000-0002-1825-0097"},
		{"author id", SearchParams{AuthorID: "https://openalex.org/A5023888391"}, "authorships.author.id:A5023888391"},
		{"issn", SearchParams{SourceISSN: "21678359"}, "primary_location.source.issn:2167-8359"},
		{"source id", SearchParams{SourceISSN: "s1983995261"}, "primary_location.source.id:S1983995261"},
		{"all filters", SearchParams{YearFrom: 2025, OAOnly: true, AuthorID: "A1", SourceISSN: "S2", CitesWorks: []string{"W1", "W2"}},
			"from_publication_date:2025-01-01,open_access.is_oa:true,authorships.author.id:A1,primary_location.source.id:S2,cites:W1|W2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := openAlexStub(t, func(url.Values) string { return `{"results":[]}` })
			if _, err := client.SearchPage(context.Background(), tc.params, ""); err != nil {
				t.Fatal(err)
			}
			if len(*requests) != 1 {
				t.Fatalf("requests = %d, want 1", len(*requests))
			}
			got := (*requests)[0]
			if got.Get("filter") != tc.want || got.Get("sort") != "publication_date:desc" {
				t.Fatalf("filter = %q sort = %q, want %q newest first", got.Get("filter"), got.Get("sort"), tc.want)
			}
		})
	}
}

func TestNormalizeFollowIDsRejectMistakes(t *testing.T) {
	for _, value := range []string{"", "Ada Lovelace", "0000-0002-1825-0098", "W123", "A1,cites:W2", "A1|A2"} {
		if got, err := NormalizeAuthorID(value); err == nil {
			t.Errorf("NormalizeAuthorID(%q) = %q, want an error", value, got)
		}
	}
	for _, value := range []string{"", "PeerJ", "2167-8358", "A123", "S1|S2"} {
		if got, err := NormalizeVenueID(value); err == nil {
			t.Errorf("NormalizeVenueID(%q) = %q, want an error", value, got)
		}
	}
	// An X check character is valid in both schemes, in either case.
	if got, err := NormalizeAuthorID("0000-0002-1694-233x"); err != nil || got != "0000-0002-1694-233X" {
		t.Errorf("ORCID with X = %q, %v", got, err)
	}
	if got, err := NormalizeVenueID("2434-561x"); err != nil || got != "2434-561X" {
		t.Errorf("ISSN with X = %q, %v", got, err)
	}
}

func TestCitingSearchAsksEveryChunkThenWalksPendingOnes(t *testing.T) {
	// Chunk 1 (W100…) and chunk 3 (W200…) have more than one page; chunk 2 is
	// one short page.
	client, requests := openAlexStub(t, func(query url.Values) string {
		row := func(id string, year int) string {
			return fmt.Sprintf(`{"id":"https://openalex.org/%s","doi":"https://doi.org/10.1000/%s","title":"%s","publication_year":%d}`, id, id, id, year)
		}
		first, cursor := strings.Split(strings.TrimPrefix(query.Get("filter"), "cites:"), "|")[0], query.Get("cursor")
		switch first + " " + cursor {
		case "W100 *":
			return `{"meta":{"next_cursor":"a2"},"results":[` + row("W901", 2020) + "," + row("W902", 2019) + `]}`
		case "W150 *":
			return `{"meta":{"next_cursor":"b2"},"results":[` + row("W903", 2026) + `]}`
		case "W200 *":
			return `{"meta":{"next_cursor":"c2"},"results":[` + row("W901", 2020) + "," + row("W904", 2025) + `]}`
		case "W200 c2":
			return `{"results":[` + row("W906", 2018) + `]}`
		case "W100 a2":
			return `{"meta":{"next_cursor":null},"results":[` + row("W905", 2018) + `]}`
		}
		return `{"error":"unexpected"`
	})
	params := SearchParams{CitesWorks: workIDs(100, 120), Limit: 2}
	page, err := client.SearchPage(context.Background(), params, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(*requests) != 3 || pageTitles(page.Works) != "W903, W904, W901, W902" || page.State != PageMore {
		t.Fatalf("first page = %q %s after %d requests, want every chunk once, merged newest first", pageTitles(page.Works), page.State, len(*requests))
	}
	if page, err = client.SearchPage(context.Background(), params, page.Next); err != nil || pageTitles(page.Works) != "W905" || page.State != PageMore {
		t.Fatalf("second page = %+v, %v", page, err)
	}
	// The one-page chunk is skipped; the third chunk resumes at c2.
	prior := page.Next
	page, err = client.SearchPage(context.Background(), params, page.Next)
	if err != nil || pageTitles(page.Works) != "W906" || page.State != PageExhausted || len(*requests) != 5 {
		t.Fatalf("third page = %+v, %v", page, err)
	}
	// A changed collection must not resume in another chunk.
	params.CitesWorks = params.CitesWorks[1:]
	if _, err := client.SearchPage(context.Background(), params, prior); !errors.Is(err, ErrInvalidPageToken) {
		t.Fatalf("token for another seed set: %v, want ErrInvalidPageToken", err)
	}
}

func TestCitingSearchKeepsNewestDateBeforeTitleMatch(t *testing.T) {
	client, _ := openAlexStub(t, func(query url.Values) string {
		if strings.HasPrefix(query.Get("filter"), "cites:W1|") {
			return `{"results":[{"title":"the exact query title","doi":"10.1000/old","publication_year":2026,"publication_date":"2026-01-01"}]}`
		}
		return `{"results":[{"title":"other","doi":"10.1000/new","publication_year":2026,"publication_date":"2026-12-01"}]}`
	})
	page, err := NewMulti(client).SearchPages(context.Background(), SearchParams{Query: "the exact query title", CitesWorks: workIDs(1, 51), Limit: 1}, nil)
	if err != nil || len(page.Works) != 2 || page.Works[0].Work.DOI != "10.1000/new" {
		t.Fatalf("first hit = %+v, %v", page.Works, err)
	}
}

func TestCitingSearchBoundsAndChecksSeeds(t *testing.T) {
	client, requests := openAlexStub(t, func(url.Values) string { return `{"results":[]}` })
	for name, ids := range map[string][]string{"too many": workIDs(1, MaxCitesWorks+1), "injected filter": {"W1,is_oa:true"}} {
		if _, err := client.SearchPage(context.Background(), SearchParams{CitesWorks: ids}, ""); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if len(*requests) != 0 {
		t.Fatalf("invalid seeds cost %d requests", len(*requests))
	}
}

func TestResolveWorkIDsBatchesAndOmitsUnknown(t *testing.T) {
	client, requests := openAlexStub(t, func(query url.Values) string {
		var rows []string
		for i, doi := range strings.Split(strings.TrimPrefix(query.Get("filter"), "doi:"), "|") {
			if doi != "10.1000/unknown" {
				rows = append(rows, fmt.Sprintf(`{"id":"https://openalex.org/W%d","doi":"https://doi.org/%s"}`, i+1, doi))
			}
		}
		return `{"results":[` + strings.Join(rows, ",") + `]}`
	})
	dois := []string{"10.1000/unknown", "10.1000/a,b", "https://doi.org/10.1000/p0"}
	for i := range 60 {
		dois = append(dois, fmt.Sprintf("10.1000/p%d", i))
	}
	got, err := client.ResolveWorkIDs(context.Background(), dois)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 60 || got["10.1000/unknown"] != "" || got["10.1000/a,b"] != "" {
		t.Fatalf("resolved %d DOIs: %v", len(got), got)
	}
	if len(*requests) != 2 {
		t.Fatalf("requests = %d, want 2 for 61 distinct DOIs", len(*requests))
	}
}

func TestOnlyOpenAlexAnswersFollowTargets(t *testing.T) {
	refuse := HTTPClient(refusingClient{t})
	for _, source := range []Source{
		NewArxivWithOptions(ArxivOptions{Client: refuse}),
		NewSemanticScholarWithOptions(SemanticScholarOptions{Client: refuse}),
	} {
		for _, params := range []SearchParams{{Query: "q", AuthorID: "A1"}, {Query: "q", SourceISSN: "S1"}, {Query: "q", CitesWorks: []string{"W1"}}} {
			if _, err := source.Search(context.Background(), params); !errors.Is(err, ErrUnsupportedParams) {
				t.Errorf("%s %+v: %v, want ErrUnsupportedParams", source.Name(), params, err)
			}
		}
	}
}

type refusingClient struct{ t *testing.T }

func (c refusingClient) Do(*http.Request) (*http.Response, error) {
	c.t.Error("an unsupported search reached the network")
	return nil, errors.New("refused")
}

func TestDiscoveredWorkKeepsFollowIDs(t *testing.T) {
	client, _ := openAlexStub(t, func(url.Values) string {
		return `{"results":[{"id":"https://openalex.org/W1","title":"T","authorships":[
			{"author":{"id":"https://openalex.org/A7","display_name":"Ada Example","orcid":"https://orcid.org/0000-0002-1825-0097"}},
			{"author":{"display_name":"No Identifier"}}],
			"primary_location":{"source":{"id":"https://openalex.org/S9","display_name":"Journal","issn_l":"2167-8359"}}}]}`
	})
	works, err := client.Search(context.Background(), SearchParams{Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(works[0])
	for _, want := range []string{
		`"author_ids":[{"name":"Ada Example","openalex_id":"A7","orcid":"0000-0002-1825-0097"}]`,
		`"venue":{"name":"Journal","openalex_id":"S9","issn":"2167-8359"}`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("work = %s\nwant %s", data, want)
		}
	}
	data, _ = json.Marshal(WithoutFollowIDs(works)[0])
	if strings.Contains(string(data), "author_ids") || strings.Contains(string(data), "venue") {
		t.Errorf("v1 work = %s", data)
	}
	if works[0].Venue == nil {
		t.Error("WithoutFollowIDs changed its input")
	}
}

// A scan position stored before follow targets existed must stay usable.
func TestFollowFieldsKeepExistingFingerprints(t *testing.T) {
	const before = "63ca619de48796d1"
	if got := searchFingerprint(SearchParams{Query: "resilient discovery", YearFrom: 2020, Cites: "10.1000/a"}); got != before {
		t.Fatalf("fingerprint = %s, want %s", got, before)
	}
}
