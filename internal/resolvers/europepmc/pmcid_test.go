// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package europepmc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"papio/internal/resolver"
	"papio/internal/work"
)

func pmcResult(fields, urls string) string {
	return `{"hitCount":1,"resultList":{"result":[{"id":"456","source":"MED","pmid":"456","pmcid":"PMC123","doi":"10.1000/xyz",
		"title":"Some OA Paper","authorString":"Smith J, Doe A","pubYear":"2020","license":"cc by",` + fields +
		`"fullTextUrlList":{"fullTextUrl":[` + urls + `]}}]}}`
}

const publisherPDF = `{"availabilityCode":"OA","documentStyle":"pdf","site":"Publisher","url":"https://publisher.example.org/a.pdf"}`

func resolvePMC(t *testing.T, body string, requested work.Work) ([]resolver.Candidate, string) {
	t.Helper()
	var query string
	r := newResolver(serveJSON(t, http.StatusOK, nil, body, &query))
	cands, err := r.Resolve(context.Background(), requested)
	if err != nil {
		t.Fatal(err)
	}
	return cands, query
}

func TestResolveByPMCID(t *testing.T) {
	const rendered = "https://europepmc.org/api/getPdf?pmcid=PMC123"
	europePDF := strings.Replace(publisherPDF, "publisher.example.org/a.pdf", "europepmc.org/articles/PMC123?pdf=render", 1)
	for _, test := range []struct {
		name, fields, urls string
		want               []string
		version            string // of the copy PMC holds
	}{
		{"no listed PDF", `"isOpenAccess":"Y","hasPDF":"Y",`, "", []string{rendered}, resolver.VersionPublished},
		{"publisher PDF listed", `"isOpenAccess":"Y","hasPDF":"Y",`, publisherPDF,
			[]string{"https://publisher.example.org/a.pdf", rendered}, resolver.VersionPublished},
		{"Europe PMC PDF listed", `"isOpenAccess":"Y","hasPDF":"Y",`, europePDF,
			[]string{"https://europepmc.org/articles/PMC123?pdf=render"}, resolver.VersionPublished},
		{"record has no PDF", `"isOpenAccess":"Y","hasPDF":"N",`, "", nil, ""},
		{"open-access author manuscript", `"isOpenAccess":"Y","hasPDF":"Y","authMan":"Y",`, "", []string{rendered}, resolver.VersionAccepted},
		{"author manuscript beside the publisher PDF", `"isOpenAccess":"Y","hasPDF":"Y","authMan":"Y",`, publisherPDF,
			[]string{"https://publisher.example.org/a.pdf", rendered}, resolver.VersionAccepted},
		{"author manuscript outside the subset", `"isOpenAccess":"N","hasPDF":"Y","authMan":"Y",`, publisherPDF, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			cands, query := resolvePMC(t, pmcResult(test.fields, test.urls), work.Work{PMCID: "PMC123"})
			var got []string
			for _, c := range cands {
				got = append(got, c.URL)
				version := test.version
				if strings.Contains(c.URL, "publisher.example.org") {
					version = resolver.VersionPublished
				}
				if c.Version != version || c.AccessBasis != resolver.AccessOpen || c.Authority != resolver.AuthorityExactEcho ||
					!c.Direct || c.ResolvedWork.PMCID != "PMC123" || c.ResolvedWork.DOI != "10.1000/xyz" {
					t.Errorf("candidate = %+v", c)
				}
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("urls = %q, want %q", got, test.want)
			}
			if query != "PMCID:PMC123" {
				t.Errorf("query = %q", query)
			}
		})
	}
}

// Works without a PMCID must resolve exactly as before: same query, no added
// candidate, and no new identifier written onto the job.
func TestResolveWithoutPMCIDIsUnchanged(t *testing.T) {
	cands, query := resolvePMC(t, pmcResult(`"isOpenAccess":"Y","hasPDF":"Y","authMan":"Y",`, publisherPDF), work.Work{DOI: "10.1000/xyz"})
	if query != `DOI:"10.1000/xyz"` || len(cands) != 1 || cands[0].URL != "https://publisher.example.org/a.pdf" ||
		cands[0].Version != resolver.VersionPublished || cands[0].ResolvedWork.PMCID != "" {
		t.Fatalf("query = %q, candidates = %+v", query, cands)
	}
}

// A PMCID whose record is another work must not displace the work's own DOI.
func TestResolveFallsBackWhenPMCIDDoesNotAnswer(t *testing.T) {
	other := strings.NewReplacer("10.1000/xyz", "10.1000/other").Replace(pmcResult(`"isOpenAccess":"Y","hasPDF":"Y",`, ""))
	for name, pmcBody := range map[string]string{
		"no record":          `{"resultList":{"result":[]}}`,
		"contradicting DOI":  other,
		"record echoes none": strings.Replace(other, "PMC123", "PMC999", 1),
	} {
		t.Run(name, func(t *testing.T) {
			var queries []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query().Get("query")
				queries = append(queries, query)
				if strings.HasPrefix(query, "PMCID:") {
					_, _ = w.Write([]byte(pmcBody))
					return
				}
				_, _ = w.Write([]byte(pmcResult(`"isOpenAccess":"Y",`, publisherPDF)))
			}))
			t.Cleanup(srv.Close)
			admitted := 0
			r := NewWithOptions(Options{Client: srv.Client(), BaseURL: srv.URL, Admit: func(context.Context) error { admitted++; return nil }})
			cands, err := r.Resolve(context.Background(), work.Work{DOI: "10.1000/xyz", PMCID: "PMC123"})
			if err != nil || len(cands) != 1 || cands[0].ResolvedWork.DOI != "10.1000/xyz" {
				t.Fatalf("candidates = %+v, %v", cands, err)
			}
			if !slices.Equal(queries, []string{"PMCID:PMC123", `DOI:"10.1000/xyz"`}) || admitted != 1 {
				t.Fatalf("queries = %q, admitted = %d", queries, admitted)
			}
		})
	}
}

func TestLookupPMCID(t *testing.T) {
	r := newResolver(serveJSON(t, http.StatusOK, nil, pmcResult(`"isOpenAccess":"N",`, ""), nil))
	got, matched, err := r.LookupPMCID(context.Background(), "PMC123")
	if err != nil || !matched || got.PMCID != "PMC123" || got.DOI != "10.1000/xyz" || got.PMID != "456" {
		t.Fatalf("lookup = %+v, %v, %v", got, matched, err)
	}
	if _, matched, err := r.LookupPMCID(context.Background(), "PMC124"); err != nil || matched {
		t.Fatalf("a record that does not echo the PMCID matched (%v, %v)", matched, err)
	}
	if _, _, err := r.LookupPMCID(context.Background(), "123"); !errors.Is(err, resolver.ErrNotApplicable) {
		t.Fatalf("error = %v, want ErrNotApplicable", err)
	}
	down := newResolver(serveJSON(t, http.StatusServiceUnavailable, nil, "", nil))
	_, _, err = down.LookupPMCID(context.Background(), "PMC123")
	if _, temporary := resolver.Temporary(err); !temporary {
		t.Fatalf("error = %v, want a temporary one", err)
	}
}
