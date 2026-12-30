// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package enrich

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"papio/internal/work"
)

func TestCitationCorrectionRequiresCompleteSplitTitleAndPrintYear(t *testing.T) {
	const match = `{"DOI":"10.1000/right","title":["Forest Survey"],"subtitle":["Observing the Canopy"],
		"author":[{"family":"Smith","given":"Ada"}],"published-print":{"date-parts":[[2024]]},
		"issued":{"date-parts":[[2023]]},"published":{"date-parts":[[2023]]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/works/10.1000/old":
			_, _ = io.WriteString(w, `{"message":{"DOI":"10.1000/old","title":["Unrelated physics"],"author":[{"family":"Green"}]}}`)
		case "/works":
			_, _ = io.WriteString(w, `{"message":{"items":[`+match+`]}}`)
		case "/works/10.1000/right":
			_, _ = io.WriteString(w, `{"message":`+match+`}`)
		default:
			t.Errorf("unexpected lookup: %s", r.URL)
		}
	}))
	defer server.Close()
	e := NewWithOptions(Options{BaseURL: server.URL + "/works"})
	for _, tc := range []struct {
		title string
		year  int
		want  string
	}{
		{"Forest Survey: Observing the Canopy", 2024, "10.1000/right"},
		{"Forest Survey", 2024, ""},
		{"Forest Survey: Observing the Coast", 2024, ""},
		{"Forest Survey: Observing the Canopy", 2023, ""},
	} {
		w := work.Work{Title: tc.title, Authors: []string{"Ada Smith"}, DOI: "10.1000/old", Year: tc.year}
		check, err := e.CheckCitation(context.Background(), w, true, func() error { return nil })
		if err != nil || check.DOI != tc.want {
			t.Fatalf("%+v: check=%+v err=%v", tc, check, err)
		}
	}
}

func TestCitationCorrectionRequiresUniqueEcho(t *testing.T) {
	const old = `{"DOI":"10.1000/old","title":["Unrelated physics"],"author":[{"family":"Green"}]}`
	const hit = `{"DOI":"10.1000/NEW","title":["The Forest Survey."],"author":[{"family":"Smith","given":"Ada"}],"issued":{"date-parts":[[2024]]}}`
	other := strings.Replace(hit, "NEW", "other", 1)
	for _, tc := range []struct {
		name, original, hits, echo string
		year                       int
		want                       string
		requests                   int
		conflict, failed           bool
	}{
		{"no year needed", old, hit, hit, 0, "10.1000/new", 3, true, false},
		{"repeated DOI", old, hit + "," + hit, hit, 2024, "10.1000/new", 3, true, false},
		{"two DOIs", old, hit + "," + other, hit, 0, "", 2, true, false},
		{"conflicting year", old, hit, hit, 2023, "", 2, true, false},
		{"conflicting given name", old, strings.Replace(hit, "Ada", "Ann", 1), hit, 0, "", 2, true, false},
		{"echo disagrees on year", old, hit, strings.Replace(hit, "2024", "2023", 1), 0, "", 3, true, false},
		{"echo disagrees on title", old, hit, strings.Replace(hit, "Forest", "River", 1), 0, "", 3, true, false},
		{"wrong DOI echo", old, hit, other, 0, "", 3, true, true},
		{"wrong original echo", other, hit, hit, 0, "", 1, false, true},
		{"same authors", strings.Replace(old, "Green", "Smith", 1), hit, hit, 0, "", 1, false, false},
		{"same title", strings.Replace(old, "Unrelated physics", "The Forest Survey", 1), hit, hit, 0, "", 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body string
				switch r.URL.Path {
				case "/works/10.1000/old":
					body = tc.original
				case "/works":
					if r.URL.Query().Get("query.title") != "The Forest Survey" || r.URL.Query().Get("query.author") != "smith" {
						t.Errorf("unexpected query: %s", r.URL)
					}
					body = `{"items":[` + tc.hits + `]}`
				case "/works/10.1000/new":
					body = tc.echo
				default:
					t.Errorf("unexpected lookup: %s", r.URL)
				}
				_, _ = io.WriteString(w, `{"message":`+body+`}`)
			}))
			defer server.Close()
			e := NewWithOptions(Options{BaseURL: server.URL + "/works"})
			w := work.Work{Title: "The Forest Survey", Authors: []string{"Smith, Ada"}, DOI: "10.1000/old", Year: tc.year}
			calls := 0
			check, err := e.CheckCitation(context.Background(), w, true, func() error {
				calls++
				if calls > tc.requests {
					return errors.New("unexpected request")
				}
				return nil
			})
			if (err != nil) != tc.failed || check.DOI != tc.want || check.Conflict != tc.conflict || calls != tc.requests {
				t.Fatalf("check=%+v err=%v requests=%d", check, err, calls)
			}
		})
	}
}

func TestCheckDOIRecordKeepsSpellingsApart(t *testing.T) {
	const one, two = "10.1000/paper", "10.1000//paper"
	const match = `{"DOI":"10.1000/PAPER","title":["Forest Survey"],"author":[{"family":"Smith","given":"Ada"}],"issued":{"date-parts":[[2024]]}}`
	conflict := strings.NewReplacer("/PAPER", "//PAPER", "Forest Survey", "River Atlas", "Smith", "Green").Replace(match)
	for _, tc := range []struct {
		name, doi, record string
		want              DOIRecordCheck
		failed            bool
	}{
		{"same work", one, match, DOIRecordMatches, false},
		{"separately registered work", two, conflict, DOIRecordConflicts, false},
		{"echo of the other spelling", two, match, "", true},
		{"no echo", one, strings.Replace(match, "10.1000/PAPER", "", 1), "", true},
		{"other year", one, strings.Replace(match, "2024", "2023", 1), DOIRecordInconclusive, false},
		{"same authors only", one, strings.Replace(match, "Forest Survey", "River Atlas", 1), DOIRecordInconclusive, false},
		{"no record", two, "", DOIRecordMissing, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if tc.record == "" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = io.WriteString(w, `{"message":`+tc.record+`}`)
			}))
			defer server.Close()
			e := NewWithOptions(Options{BaseURL: server.URL + "/works"})
			w := work.Work{Title: "Forest Survey", Authors: []string{"Ada Smith"}, Year: 2024}
			admitted := 0
			got, err := e.CheckDOIRecord(context.Background(), tc.doi, w, func() error { admitted++; return nil })
			if got != tc.want || (err != nil) != tc.failed || admitted != 1 || len(paths) != 1 || paths[0] != "/works/"+tc.doi {
				t.Fatalf("check=%q err=%v admitted=%d paths=%q", got, err, admitted, paths)
			}
			refused := errors.New("refused")
			if _, err := e.CheckDOIRecord(context.Background(), tc.doi, w, func() error { return refused }); !errors.Is(err, refused) || len(paths) != 1 {
				t.Fatalf("refused admission: err=%v paths=%q", err, paths)
			}
		})
	}
}
