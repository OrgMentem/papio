// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package openalex

import (
	"context"
	"net/http"
	"testing"

	"papio/internal/resolver"
	"papio/internal/work"
)

func TestResolveReportsJournalOfPaywalledWork(t *testing.T) {
	record := func(doi, sourceType string) string {
		return `{"id":"https://openalex.org/W1","doi":"https://doi.org/` + doi + `","open_access":{"is_oa":false},
			"primary_location":{"source":{"display_name":"Journal of Tests","issn_l":"0317-8471","issn":null,"type":"` + sourceType + `"}}}`
	}
	want := work.Venue{Container: "Journal of Tests", ISSN: "0317-8471"}
	for name, tc := range map[string]struct {
		requested work.Work
		body      string
		want      work.Venue
	}{
		"journal":      {work.Work{DOI: "10.1000/example"}, record("10.1000/example", "journal"), want},
		"repository":   {work.Work{DOI: "10.1000/example"}, record("10.1000/example", "repository"), work.Venue{}},
		"another work": {work.Work{DOI: "10.1000/example"}, record("10.1000/other", "journal"), work.Venue{}},
		"no source":    {work.Work{DOI: "10.1000/example"}, `{"doi":"10.1000/example","primary_location":{"source":null}}`, work.Venue{}},
		"title search": {work.Work{Title: "A Paper"}, `{"results":[` + record("10.1000/example", "journal") + `]}`, work.Venue{}},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewWithOptions(Options{ContactEmail: "contact@example.org", BaseURL: "https://api.test/works",
				Client: clientFunc(func(*http.Request) (*http.Response, error) { return responseFor(200, tc.body, nil), nil })})
			var got work.Venue
			candidates, err := r.Resolve(resolver.WithVenueSink(context.Background(), &got), tc.requested)
			if err != nil || len(candidates) != 0 || got != tc.want {
				t.Fatalf("Resolve = %v, %v, venue %+v; want no candidates and %+v", candidates, err, got, tc.want)
			}
		})
	}
}
