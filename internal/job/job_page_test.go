// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package job

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestJobPageKeepsIdentifiersWithTheirWork(t *testing.T) {
	js := testStore(t)
	ctx := t.Context()
	first := queueWork(t, js, "multi", QueueNormal)
	second := queueWork(t, js, "empty", QueueNormal)
	queueExec(t, js, `UPDATE jobs SET created_at = (SELECT created_at FROM jobs WHERE id = ?)`, first)
	queueExec(t, js, `DELETE FROM identifiers WHERE work_request_id = 'wr_empty'`)
	want := testWork()
	want.DOI = "10.1000/multi"
	want.PMID, want.PMCID, want.ArXiv, want.ISBN, want.OpenAlex = "123", "PMC456", "2401.12345", "9780306406157", "W987"
	for kind, value := range map[string]string{"pmid": want.PMID, "pmcid": want.PMCID, "arxiv": want.ArXiv, "isbn": want.ISBN, "openalex": want.OpenAlex} {
		queueExec(t, js, `INSERT INTO identifiers(work_request_id, kind, value, raw) VALUES ('wr_multi', ?, ?, ?)`, kind, value, value)
	}
	queueExec(t, js, `UPDATE work_requests SET title=?, authors_json='["Author, A."]', year=? WHERE id='wr_multi'`, want.Title, want.Year)
	page, more, err := js.ListPage(ctx, "", 2)
	if err != nil || more || len(page) != 2 || page[0].ID != first || page[1].ID != second || !reflect.DeepEqual(page[0].Work, want) || page[1].Work.HasIdentifier() {
		t.Fatalf("page=%+v more=%v err=%v", page, more, err)
	}
	for _, row := range page {
		got, err := js.Get(ctx, row.ID)
		if err != nil || !reflect.DeepEqual(*got, row) {
			t.Fatalf("Get=%+v err=%v, page row=%+v", got, err, row)
		}
	}
	queueExec(t, js, `UPDATE jobs SET policy_json='{' WHERE id=?`, second)
	page, more, err = js.ListPage(ctx, "", 1)
	if err != nil || !more || len(page) != 1 || page[0].ID != first {
		t.Fatalf("probe: page=%+v more=%v err=%v", page, more, err)
	}
	if _, _, err := js.ListPage(ctx, "", 2); err == nil || !strings.Contains(err.Error(), second) {
		t.Fatalf("expected policy error for %s, got %v", second, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := js.ListPage(cancelled, "", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled page: %v", err)
	}
}
