// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"testing"
	"time"

	"papio/internal/store"
	"papio/internal/store/storetest"
)

func TestQueueMissingPDFNewItemsWindow(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, storetest.DataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The user cancelled the job of CANCEL01, so only an explicit request or
	// a timed run may ask for it again.
	now := store.Now()
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO work_requests (id, created_at) VALUES ('request_zotio_CANCEL01', ?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO jobs (id, work_request_id, state, policy_json, created_at, updated_at) VALUES ('job_cancelled', 'request_zotio_CANCEL01', 'cancelled', '{}', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	cli := &fakeCLI{items: []MissingPDFItem{
		{Key: "TOONEW01", Title: "Paper a", DOI: "10.1000/a", DateAdded: "2026-07-15T12:00:31Z"},
		{Key: "NEWITEM1", Title: "Paper b", DOI: "10.1000/b", DateAdded: "2026-07-15T12:00:30Z"},
		{Key: "CANCEL01", Title: "Paper c", DOI: "10.1000/c", DateAdded: "2026-07-15T12:00:20Z"},
		// Saved in the second in which the window opened.
		{Key: "BOUNDARY", Title: "Paper d", DOI: "10.1000/d", DateAdded: "2026-07-15T12:00:00Z"},
		{Key: "BACKLOG1", Title: "Paper e", DOI: "10.1000/e", DateAdded: "2026-07-15T11:59:59Z"},
		{Key: "NODATE01", Title: "Paper f", DOI: "10.1000/f"},
	}}
	submitter := &fakeSubmitter{}
	service := &Service{CLI: cli, Submitter: submitter, Store: db}
	window := &NewItems{
		After:   time.Date(2026, 7, 15, 12, 0, 0, 500, time.UTC),
		Through: time.Date(2026, 7, 15, 12, 0, 30, 0, time.UTC),
	}
	result, err := service.QueueMissingPDF(ctx, QueueOptions{Limit: 10, New: window})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, request := range submitter.requests {
		keys = append(keys, request.ZotioItemKey)
	}
	if len(keys) != 2 || keys[0] != "BOUNDARY" || keys[1] != "NEWITEM1" || !result.NextNew.IsZero() {
		t.Fatalf("submitted %v (skipped %+v, next %v), want only the new items, oldest first", keys, result.Skipped, result.NextNew)
	}

	// Over the cap, the run says where the next one starts.
	submitter.requests = nil
	result, err = service.QueueMissingPDF(ctx, QueueOptions{Limit: 1, New: window})
	if err != nil {
		t.Fatal(err)
	}
	if len(submitter.requests) != 1 || submitter.requests[0].ZotioItemKey != "BOUNDARY" ||
		!result.NextNew.Equal(time.Date(2026, 7, 15, 12, 0, 30, 0, time.UTC)) {
		t.Fatalf("submitted %+v, next %v; want the oldest item and the time of the one left", submitter.requests, result.NextNew)
	}
}
