// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package enrich

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"papio/internal/resolver"
	"papio/internal/work"
)

func TestLookupWorkType(t *testing.T) {
	const doi = "10.1007/978-3-319-57379-3_20"
	for _, test := range []struct {
		name, doi, body   string
		status            int
		want              work.BookContext
		failed, temporary bool
	}{
		{name: "chapter in a series names the book, not the series", doi: doi, status: 200,
			body: `{"message":{"DOI":"10.1007/978-3-319-57379-3_20","type":"book-chapter","container-title":["A Series","An  Example Book"],"ISBN":["9783319573786","9783319573793"]}}`,
			want: work.BookContext{Type: "book-chapter", Title: "An Example Book", ISBN: "9783319573793"}},
		{name: "chapter without an ISBN in its DOI uses the listed one", doi: "10.1000/ch.1", status: 200,
			body: `{"message":{"DOI":"10.1000/CH.1","type":"book-chapter","container-title":["Book"],"ISBN":["bad","978-0-306-40615-7"]}}`,
			want: work.BookContext{Type: "book-chapter", Title: "Book", ISBN: "9780306406157"}},
		{name: "one explicit parent and the electronic edition", doi: "10.1201/b12345-5", status: 200,
			body: `{"message":{"DOI":"10.1201/b12345-5","type":"book-chapter","ISBN":["9783319573786","9783319573793"],
				"isbn-type":[{"value":"9783319573793","type":"electronic"}],"relation":{"is-part-of":[
				{"id-type":"doi","id":"https://doi.org/10.1201/B12345"},{"id-type":"isbn","id":"9783319573793"}]}}}`,
			want: work.BookContext{Type: "book-chapter", DOI: "10.1201/b12345", ISBN: "9783319573793"}},
		{name: "two parents cannot disambiguate a PDF", doi: "10.1000/ch.1", status: 200,
			body: `{"message":{"DOI":"10.1000/ch.1","type":"book-chapter","relation":{"is-part-of":[
				{"id-type":"doi","id":"10.1000/book"},{"id-type":"doi","id":"10.1000/series"}]}}}`,
			want: work.BookContext{Type: "book-chapter"}},
		{name: "a version is not a parent", doi: "10.1000/ch.1", status: 200,
			body: `{"message":{"DOI":"10.1000/ch.1","type":"book-chapter","relation":{"is-version-of":[
				{"id-type":"doi","id":"10.1000/book"}],"is-part-of":[{"id-type":"doi","id":"10.1000/ch.1"}]}}}`,
			want: work.BookContext{Type: "book-chapter"}},
		{name: "monograph keeps no container", doi: "10.1000/9780306406157", status: 200,
			body: `{"message":{"DOI":"10.1000/9780306406157","type":"monograph","container-title":["A Series"]}}`,
			want: work.BookContext{Type: "monograph", ISBN: "9780306406157"}},
		{name: "article carries its type only", doi: doi, status: 200,
			body: `{"message":{"DOI":"10.1007/978-3-319-57379-3_20","type":"journal-article","container-title":["Journal"],"ISBN":["9783319573793"]}}`,
			want: work.BookContext{Type: "journal-article"}},
		{name: "unregistered is an answer", doi: doi, status: 404, body: "Resource not found.", want: work.BookContext{Type: work.WorkTypeUnknown}},
		{name: "another work's record is refused", doi: doi, status: 200, failed: true,
			body: `{"message":{"DOI":"10.1007/978-3-319-57379-3","type":"book"}}`},
		{name: "rate limit is temporary", doi: doi, status: 429, failed: true, temporary: true},
		{name: "malformed body", doi: doi, status: 200, body: "<html>", failed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/"+test.doi {
					t.Errorf("path = %q", r.URL.Path)
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			got, err := NewWithOptions(Options{BaseURL: server.URL}).LookupWorkType(context.Background(), test.doi)
			if (err != nil) != test.failed || got.Book != test.want {
				t.Fatalf("got %+v, %v; want %+v, failed=%v", got, err, test.want, test.failed)
			}
			if _, temporary := resolver.Temporary(err); err != nil && temporary != test.temporary {
				t.Fatalf("temporary = %v, want %v (%v)", temporary, test.temporary, err)
			}
		})
	}
}
