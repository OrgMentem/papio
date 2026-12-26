// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package unpaywall

import (
	"context"
	"net/http"
	"testing"

	"papio/internal/resolver"
	"papio/internal/work"
)

func TestResolveReportsJournalOfPaywalledWork(t *testing.T) {
	const journal = `"is_oa":false,"journal_name":"Journal of Tests","journal_issn_l":null,"journal_issns":"0317-8471,2434-561X"}`
	for name, tc := range map[string]struct {
		body string
		want work.Venue
	}{
		"requested work": {`{"doi":"10.1000/example",` + journal, work.Venue{Container: "Journal of Tests", ISSN: "0317-8471"}},
		"another work":   {`{"doi":"10.1000/other",` + journal, work.Venue{}},
		"no journal":     {`{"doi":"10.1000/example","is_oa":false,"journal_name":null,"journal_issns":null}`, work.Venue{}},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewWithOptions(Options{ContactEmail: "contact@example.org", BaseURL: "https://api.test/v2",
				Client: clientFunc(func(*http.Request) (*http.Response, error) { return responseFor(200, tc.body, nil), nil })})
			var got work.Venue
			candidates, err := r.Resolve(resolver.WithVenueSink(context.Background(), &got), work.Work{DOI: "10.1000/example"})
			if err != nil || len(candidates) != 0 || got != tc.want {
				t.Fatalf("Resolve = %v, %v, venue %+v; want no candidates and %+v", candidates, err, got, tc.want)
			}
		})
	}
}
