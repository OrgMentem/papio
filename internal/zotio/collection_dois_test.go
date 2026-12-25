// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package zotio

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

type libraryCLI struct {
	planCLI
	pages []string
	err   error
	calls []string
}

func (c *libraryCLI) RunJSON(_ context.Context, args ...string) (json.RawMessage, error) {
	c.calls = append(c.calls, strings.Join(args, " "))
	if c.err != nil {
		return nil, c.err
	}
	return json.RawMessage(c.pages[min(len(c.calls), len(c.pages))-1]), nil
}

func libraryRows(from, count int, data string) string {
	rows := make([]string, count)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"key":"K%07d","data":%s}`, from+i, data)
	}
	return strings.Join(rows, ",")
}

func TestCollectionDOIsMissingKey(t *testing.T) {
	cli := &libraryCLI{err: fmt.Errorf("collection not found")}
	if _, err := (&Service{CLI: cli}).CollectionDOIs(context.Background(), "ABCD2345"); err == nil || !strings.Contains(err.Error(), "collection not found") {
		t.Fatalf("missing key = %v", err)
	}
}

func TestCollectionDOIsReadsSelectedCollection(t *testing.T) {
	cli := &libraryCLI{pages: []string{
		`{"results":[` + libraryRows(0, 100, `{"title":"No DOI"}`) + `]}`,
		`[` + libraryRows(100, 1, `{"DOI":"https://doi.org/10.1000/A","collections":["ZZZZ9999","ABCD2345"]}`) + "," +
			libraryRows(101, 1, `{"DOI":"10.1000/a","collections":["ABCD2345"]}`) + "," +
			libraryRows(102, 1, `{"title":"No DOI","collections":["ABCD2345"]}`) + "," +
			libraryRows(103, 1, `{"DOI":"10.1000/trash","deleted":1,"collections":["ABCD2345"]}`) + `]`,
	}}
	got, err := (&Service{CLI: cli}).CollectionDOIs(context.Background(), "ABCD2345")
	if err != nil || strings.Join(got, ",") != "10.1000/a" {
		t.Fatalf("CollectionDOIs = %q, %v", got, err)
	}
	if len(cli.calls) != 2 || cli.calls[1] != "--agent collections items ABCD2345 --limit 100 --start 100" {
		t.Fatalf("calls = %q", cli.calls)
	}
}

func TestCollectionDOIsNeverReturnsAPartialCollection(t *testing.T) {
	full := `[` + libraryRows(0, 100, `{"DOI":"10.1000/a","collections":["ABCD2345"]}`) + `]`
	for name, page := range map[string]string{"offset ignored": full, "no results array": `{"meta":{}}`} {
		if got, err := (&Service{CLI: &libraryCLI{pages: []string{page}}}).CollectionDOIs(context.Background(), "ABCD2345"); err == nil {
			t.Errorf("%s: got %q, want an error", name, got)
		}
	}
}
