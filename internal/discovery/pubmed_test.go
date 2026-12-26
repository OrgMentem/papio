// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package discovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"reflect"
	"strings"
	"testing"

	"papio/internal/zotio"
)

// pubmedStub answers E-utilities requests in memory, keyed by utility name.
type pubmedStub struct {
	status    int
	responses map[string]string
	requests  []*url.URL
}

func (s *pubmedStub) Do(req *http.Request) (*http.Response, error) {
	s.requests = append(s.requests, req.URL)
	status := s.status
	if status == 0 {
		status = http.StatusOK
	}
	body, ok := s.responses[path.Base(req.URL.Path)]
	if !ok && status == http.StatusOK {
		return nil, fmt.Errorf("unexpected request to %s", req.URL.Path)
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

// esearchXML is an ESearch answer for count matches with the given page of PMIDs.
func esearchXML(count int, ids ...string) string {
	var list strings.Builder
	for _, id := range ids {
		list.WriteString("<Id>" + id + "</Id>")
	}
	return fmt.Sprintf("<eSearchResult><Count>%d</Count><IdList>%s</IdList></eSearchResult>", count, list.String())
}

func pubmedFixtures(t *testing.T) *pubmedStub {
	t.Helper()
	read := func(name string) string {
		data, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return &pubmedStub{responses: map[string]string{
		"esearch.fcgi": read("pubmed_esearch.xml"), "esummary.fcgi": read("pubmed_esummary.json"),
	}}
}

func TestPubMedSearchMapsRecordsInOneSearchAndOneBatch(t *testing.T) {
	stub := pubmedFixtures(t)
	client := NewPubMedWithOptions(PubMedOptions{Client: stub, ContactEmail: "reader@example.test", APIKey: " synthetic-key "})
	works, err := client.Search(context.Background(), SearchParams{
		Query: "asthma[mh] OR wheeze", Limit: 500, YearFrom: 2020, YearTo: 2024, OAOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.requests) != 2 {
		t.Fatalf("requests = %v, want one esearch and one esummary", stub.requests)
	}
	common := map[string]string{
		"db": "pubmed", "tool": "papio", "email": "reader@example.test", "api_key": "synthetic-key",
	}
	for i, want := range []map[string]string{
		{
			"term": "(asthma[mh] OR wheeze) AND free full text[sb]", "retmax": "50", "sort": "relevance", "retmode": "xml",
			"datetype": "pdat", "mindate": "2020", "maxdate": "2024",
		},
		{"id": "90000001,90000002,90000003", "retmode": "json"},
	} {
		got := stub.requests[i]
		if got.Scheme != "https" || got.Host != "eutils.ncbi.nlm.nih.gov" {
			t.Errorf("request %d went to %s", i, got.Host)
		}
		for key, value := range common {
			want[key] = value
		}
		for key := range got.Query() {
			if got.Query().Get(key) != want[key] {
				t.Errorf("request %d %s = %q, want %q", i, key, got.Query().Get(key), want[key])
			}
		}
		if len(got.Query()) != len(want) {
			t.Errorf("request %d parameters = %v, want %v", i, got.Query(), want)
		}
	}

	// The third record has no summary, so it is dropped.
	if len(works) != 2 {
		t.Fatalf("works = %+v, want 2", works)
	}
	first := works[0]
	if first.Work.PMID != "90000001" || first.Work.DOI != "10.5555/synthetic.001" || first.Work.Year != 2024 ||
		first.Work.Title != "Effects of Exempli gratia on test & control groups." ||
		first.Work.Container != "Journal of synthetic medicine" || first.ISSN != "1234-5678" {
		t.Errorf("first = %+v", first)
	}
	if want := []string{"Example, AB", "van der Sample, C Jr", "Synthetic Trial Group"}; !reflect.DeepEqual(first.Work.Authors, want) {
		t.Errorf("authors = %q, want %q", first.Work.Authors, want)
	}
	if !first.IsOA || first.Source != "pubmed" || first.MatchKind != MatchUnscored {
		t.Errorf("first = %+v", first)
	}
	second := works[1]
	if second.Work.PMID != "90000002" || second.Work.DOI != "" || second.Work.Year != 1998 ||
		second.Work.Container != "Old Synth J" || second.ISSN != "2222-3333" ||
		!reflect.DeepEqual(second.Work.Authors, []string{"Mononym"}) {
		t.Errorf("second = %+v", second)
	}
}

func TestPubMedAnonymousAndOpenEndedRequests(t *testing.T) {
	for _, tc := range []struct {
		name             string
		params           SearchParams
		from, to, sorted string
	}{
		{"no years", SearchParams{Query: "asthma"}, "", "", "relevance"},
		{"from only", SearchParams{Query: "asthma", YearFrom: 2020}, "2020", "3000", "relevance"},
		{"to only, scheduled", SearchParams{Query: "asthma", YearTo: 2020, Slim: true}, "1000", "2020", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := pubmedFixtures(t)
			works, err := NewPubMedWithOptions(PubMedOptions{Client: stub}).Search(context.Background(), tc.params)
			if err != nil {
				t.Fatal(err)
			}
			query := stub.requests[0].Query()
			if query.Get("term") != "asthma" || query.Get("mindate") != tc.from || query.Get("maxdate") != tc.to || query.Get("sort") != tc.sorted {
				t.Fatalf("query = %v", query)
			}
			if query.Has("api_key") || query.Has("email") {
				t.Fatalf("unconfigured credentials were sent: %v", query)
			}
			if works[0].IsOA {
				t.Fatal("a record was called open access without the filter's evidence")
			}
		})
	}
}

// pmidOwnership is a Zotio library that holds one PMID.
type pmidOwnership string

func (owned pmidOwnership) LookupWorks(_ context.Context, request zotio.LookupWorksRequest) (*zotio.LookupWorksResult, error) {
	result := &zotio.LookupWorksResult{Works: make([]zotio.WorkOwnership, len(request.Works))}
	for i, lookup := range request.Works {
		result.Works[i].Status = zotio.OwnershipNotOwned
		if lookup.PMID == string(owned) {
			result.Works[i] = zotio.WorkOwnership{Status: zotio.OwnershipOwnedWithPDF, ItemKey: "SYNTH001"}
		}
	}
	return result, nil
}

func TestPubMedPMIDOnlyRecordIsMarkedOwned(t *testing.T) {
	works, err := NewMulti(NewPubMedWithOptions(PubMedOptions{Client: pubmedFixtures(t)})).
		Search(context.Background(), SearchParams{Query: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	if warning := ClassifyOwnership(context.Background(), works, pmidOwnership("90000002")); warning != "" {
		t.Fatal(warning)
	}
	if len(works) != 2 || works[0].Owned || !works[1].Owned || works[1].OwnedItemKey != "SYNTH001" || works[1].Work.DOI != "" {
		t.Fatalf("works = %+v, want only the PMID-only record owned", works)
	}
}

func TestPubMedEmptyResultIsNotAFailure(t *testing.T) {
	stub := &pubmedStub{responses: map[string]string{"esearch.fcgi": esearchXML(0)}}
	client := NewPubMedWithOptions(PubMedOptions{Client: stub})
	works, err := client.Search(context.Background(), SearchParams{Query: "nothing"})
	if err != nil || works == nil || len(works) != 0 {
		t.Fatalf("works = %v, err = %v; want an empty result", works, err)
	}
	page, err := client.SearchPage(context.Background(), SearchParams{Query: "nothing"}, "")
	if err != nil || page.State != PageExhausted || page.Next != "" {
		t.Fatalf("page = %+v, err = %v", page, err)
	}
	if len(stub.requests) != 2 {
		t.Fatalf("requests = %v, want no esummary for an empty result", stub.requests)
	}
}

func TestPubMedFailuresAreNotEmptyResults(t *testing.T) {
	found := esearchXML(1, "90000001")
	for _, tc := range []struct {
		name            string
		status          int
		key             string
		search, summary string
		want            string
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, search: `{"error":"API rate limit exceeded"}`, want: "HTTP 429"},
		{name: "server error", status: http.StatusBadGateway, want: "HTTP 502"},
		{name: "rejected key", status: http.StatusBadRequest, key: "synthetic-key", search: `{"error":"API key invalid"}`, want: "check the configured NCBI API key"},
		{name: "not JSON", search: `<html>maintenance</html>`, want: "invalid response"},
		{name: "no result fields", search: `<eSearchResult/>`, want: "invalid result count"},
		{name: "not an ESearch answer", search: `<html></html>`, want: "invalid response"},
		{name: "search backend error", search: `<eSearchResult><ERROR>Search Backend failed</ERROR></eSearchResult>`, want: "Search Backend failed"},
		// NCBI answers an unknown tag with the hits of the bare words.
		{name: "unknown field tag", search: `<eSearchResult><Count>1</Count><IdList><Id>90000001</Id></IdList><ErrorList><FieldNotFound>auhtor</FieldNotFound></ErrorList></eSearchResult>`, want: "unknown field tag [auhtor]"},
		{name: "bad count", search: `<eSearchResult><Count>many</Count><IdList/></eSearchResult>`, want: "invalid result count"},
		{name: "bad PMID", search: esearchXML(1, "x"), want: "invalid PMID"},
		{name: "IDs missing", search: esearchXML(5), want: "empty page"},
		{name: "malformed summary", search: found, summary: `{"result":{"90000001":{"title":7}}}`, want: "invalid summary for PMID 90000001"},
		{name: "no usable summary", search: found, summary: `{"result":{"uids":[]}}`, want: "no usable summary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &pubmedStub{status: tc.status, responses: map[string]string{"esearch.fcgi": tc.search, "esummary.fcgi": tc.summary}}
			works, err := NewPubMedWithOptions(PubMedOptions{Client: stub, APIKey: tc.key}).
				Search(context.Background(), SearchParams{Query: "synthetic"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || works != nil {
				t.Fatalf("works = %v, err = %v; want an error with %q", works, err, tc.want)
			}
			if tc.status != 0 && len(stub.requests) != 1 {
				t.Fatalf("requests = %d, want no retry after HTTP %d", len(stub.requests), tc.status)
			}
			if tc.key != "" && strings.Contains(err.Error(), tc.key) {
				t.Fatal("error names the API key")
			}
		})
	}
}

func TestPubMedCitationSeedsAreUnsupportedWithoutARequest(t *testing.T) {
	for name, params := range map[string]SearchParams{
		"cites": {Cites: "10.5555/seed"}, "cited-by": {CitedBy: "10.5555/seed"},
		"related-to": {RelatedTo: "10.5555/seed"}, "with query": {Query: "asthma", Cites: "10.5555/seed"},
	} {
		stub := &pubmedStub{}
		client := NewPubMedWithOptions(PubMedOptions{Client: stub})
		_, searchErr := client.Search(context.Background(), params)
		_, pageErr := client.SearchPage(context.Background(), params, "")
		for _, err := range []error{searchErr, pageErr} {
			if !errors.Is(err, ErrUnsupportedParams) || !strings.Contains(err.Error(), "pubmed: citation snowball is not supported") {
				t.Errorf("%s: err = %v, want the unsupported-search error", name, err)
			}
		}
		if len(stub.requests) != 0 {
			t.Errorf("%s: sent %v", name, stub.requests)
		}
	}
}

func TestPubMedSearchPageStates(t *testing.T) {
	params := SearchParams{Query: "synthetic", Limit: 3}
	for _, tc := range []struct {
		name, count   string
		offset        int
		state         PageState
		start, retmax string
	}{
		{"more", "10", 0, PageMore, "", "3"},
		{"exhausted counts the dropped record", "9", 6, PageExhausted, "6", "3"},
		{"window", "20000", 9996, PageTruncated, "9996", "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := pubmedFixtures(t)
			stub.responses["esearch.fcgi"] = strings.Replace(stub.responses["esearch.fcgi"], "<Count>3</Count>", "<Count>"+tc.count+"</Count>", 1)
			token := ""
			if tc.offset > 0 {
				token = offsetPageToken("pubmed", params, tc.offset)
			}
			page, err := NewPubMedWithOptions(PubMedOptions{Client: stub}).SearchPage(context.Background(), params, token)
			if err != nil {
				t.Fatal(err)
			}
			query := stub.requests[0].Query()
			if page.State != tc.state || query.Get("retstart") != tc.start || query.Get("retmax") != tc.retmax {
				t.Fatalf("page = %+v, query = %v", page, query)
			}
			want := ""
			if tc.state == PageMore {
				want = offsetPageToken("pubmed", params, tc.offset+3)
			}
			if page.Next != want {
				t.Fatalf("next = %q, want %q", page.Next, want)
			}
		})
	}
	stub := &pubmedStub{}
	_, err := NewPubMedWithOptions(PubMedOptions{Client: stub}).
		SearchPage(context.Background(), params, offsetPageToken("arxiv", params, 3))
	if !errors.Is(err, ErrInvalidPageToken) || len(stub.requests) != 0 {
		t.Fatalf("err = %v, requests = %v; want another backend's token refused", err, stub.requests)
	}
}

// Same title, authors and year, different PMIDs: two records, not one.
func TestMultiKeepsDistinctPMIDsAndMergesEqualOnes(t *testing.T) {
	reply := func(pmid string) DiscoveredWork {
		discovered := DiscoveredWork{}
		discovered.Work.PMID, discovered.Work.Title, discovered.Work.Year = pmid, "Authors' reply", 2024
		discovered.Work.Authors = []string{"Example, AB"}
		return discovered
	}
	works, err := NewMulti(&fakeSource{name: "pubmed", works: []DiscoveredWork{reply("90000001"), reply("90000002"), reply("90000001")}}).
		Search(context.Background(), SearchParams{Query: "reply"})
	if err != nil || len(works) != 2 {
		t.Fatalf("works = %+v, err = %v; want 2", works, err)
	}
}

func TestSanitizeErrorRedactsTheNCBIContactAndKey(t *testing.T) {
	got := SanitizeError(errors.New("refused email=reader@example.test&api_key=synthetic-key"))
	if strings.Contains(got, "reader@") || strings.Contains(got, "synthetic-key") {
		t.Fatalf("sanitized = %q", got)
	}
}

// A shared DOI keeps the preferred backend's row, which must still carry the
// PMID: a library that holds the paper only by PMID matches on nothing else.
func TestMultiMergeKeepsThePMIDOfTheDroppedRow(t *testing.T) {
	row := func(doi, pmid string) DiscoveredWork {
		discovered := DiscoveredWork{}
		discovered.Work.DOI, discovered.Work.PMID, discovered.Work.Title = doi, pmid, "A shared record"
		return discovered
	}
	openalex := &fakeSource{name: "openalex", works: []DiscoveredWork{row("10.5555/shared", ""), row("10.5555/other", "")}}
	pubmed := &fakeSource{name: "pubmed", works: []DiscoveredWork{
		row("10.5555/shared", "90000001"),
		// The same PMID under another DOI is not merged into the first row.
		row("10.5555/conflict", "90000001"),
	}}
	works, err := NewMulti(openalex, pubmed).Search(context.Background(), SearchParams{Query: "shared"})
	if err != nil || len(works) != 3 {
		t.Fatalf("works = %+v, err = %v; want 3", works, err)
	}
	byDOI := map[string]DiscoveredWork{}
	for _, work := range works {
		byDOI[work.Work.DOI] = work
	}
	if kept := byDOI["10.5555/shared"]; kept.Source != "openalex" || kept.Work.PMID != "90000001" {
		t.Errorf("kept = %+v, want the OpenAlex row with PubMed's PMID", kept)
	}
	if byDOI["10.5555/other"].Work.PMID != "" || byDOI["10.5555/conflict"].Work.PMID != "90000001" {
		t.Errorf("works = %+v", works)
	}
}
