// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/store"
	"papio/internal/store/storetest"
)

func streamPolicy(t *testing.T, kinds ...string) Policy {
	t.Helper()
	policy, err := ResolvePolicy(config.Notify{WebhookEvents: kinds})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func TestWebhookEventsFailedActivationRetainsTheOriginalBoundary(t *testing.T) {
	ctx := context.Background()
	db, err := openTestStore(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	transition := func(id string) {
		t.Helper()
		if err := db.AppendEvent(ctx, id, "job.transition", map[string]any{"from": "resolving", "to": "ready"}); err != nil {
			t.Fatal(err)
		}
	}
	transition("before")
	if _, err := db.DB().Exec(`CREATE TEMP TRIGGER cursor_failure BEFORE INSERT ON webhook_event_cursors
		BEGIN SELECT RAISE(ABORT, 'cursor unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	sender := &resultWebhookSender{}
	router := NewRouter(RouterOptions{Ledger: NewStoreLedger(db), Webhook: sender, Policy: streamPolicy(t, "job.transition")})
	transition("terminal")
	if err := router.RunDue(ctx); err == nil || !strings.Contains(err.Error(), "cursor unavailable") || sender.calls != 0 {
		t.Fatalf("activation failure: %v, %+v", err, sender.events)
	}
	if _, err := db.DB().Exec(`DROP TRIGGER cursor_failure`); err != nil {
		t.Fatal(err)
	}
	if err := router.RunDue(ctx); err != nil || sender.calls != 1 || sender.events[0].Detail["job_id"] != "terminal" {
		t.Fatalf("cursor recovery: %v, %+v", err, sender.events)
	}
}

func TestWebhookEventsCommitCursorAndPageTogether(t *testing.T) {
	ctx := context.Background()
	dir := storetest.DataDir(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var db *store.Store
	var router *Router
	webhook, desktop := &resultWebhookSender{}, &routerSender{}
	open := func() {
		t.Helper()
		if db != nil {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		db, err = store.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		router = NewRouter(RouterOptions{Ledger: NewStoreLedger(db), Desktop: desktop, Webhook: webhook, Policy: streamPolicy(t, "job.transition")})
	}
	open()
	t.Cleanup(func() { _ = db.Close() })
	// Equal timestamps and identical transitions are still distinct events.
	if _, err := db.DB().Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<101)
		INSERT INTO events(job_id, at, kind, detail_json)
		SELECT 'job_one', ?, 'job.transition', '{"from":"queued","to":"resolving"}' FROM n`, store.FormatTime(now)); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, "job_one", "job.transition", map[string]any{"from": "resolving", "to": "ready"}); err != nil {
		t.Fatal(err)
	}
	open() // No drain ran before this restart.
	if _, err := db.DB().Exec(`CREATE TEMP TRIGGER stop_page BEFORE INSERT ON notification_intents
		WHEN (SELECT count(*) FROM notification_intents) = 1 BEGIN SELECT RAISE(ABORT, 'stop page'); END`); err != nil {
		t.Fatal(err)
	}
	if err := router.RunDueAt(ctx, now); err == nil || !strings.Contains(err.Error(), "stop page") || webhook.calls != 0 {
		t.Fatalf("interrupted page: %v, %d posts", err, webhook.calls)
	}
	open()
	if err := router.RunDueAt(ctx, now); err != nil || webhook.calls != 100 {
		t.Fatalf("first page: %v, %d posts", err, webhook.calls)
	}
	open()
	for range 2 {
		if err := router.RunDueAt(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	if webhook.calls != 102 || webhook.events[101].Detail["to"] != "ready" || len(desktop.messages) != 0 {
		t.Fatalf("terminal delivery: %d posts, last = %+v, desktop = %v", webhook.calls, webhook.events[webhook.calls-1], desktop.messages)
	}
	seen := map[string]bool{}
	for i, event := range webhook.events {
		if event.Detail["seq"] != float64(i+1) || event.DeliveryKey == "" || seen[event.DeliveryKey] {
			t.Fatalf("post %d has wrong sequence or reused key: %+v", i+1, event)
		}
		seen[event.DeliveryKey] = true
	}
}

func TestWebhookEventsUseExistingRetryAndRedactBeforeStorage(t *testing.T) {
	ctx := context.Background()
	db, err := openTestStore(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if req.Method != "POST" || req.Header.Get("Authorization") != "Bearer SECRET-token" {
			t.Errorf("wrong method or authorization")
		}
		requests <- string(body)
		if len(requests) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	build := func() *Router {
		return NewRouter(RouterOptions{Ledger: NewStoreLedger(db), Activity: db,
			Webhook: NewWebhook(server.URL+"/SECRET-path", "SECRET-token"),
			Policy:  streamPolicy(t, "job.transition", "campaign.completed")})
	}
	router := build()
	for _, e := range []struct {
		job, kind string
		detail    map[string]any
	}{
		{"job_one", "job.transition", map[string]any{"from": "resolving", "to": "retry_wait", "reason": "document_delivery_pending", "provider_request_id": "SECRET-id", "url": "https://example.test/SECRET"}},
		{"job_one", "delivery.gate_evaluated", map[string]any{"patron": "SECRET-patron"}},
		{"job_one", "job.transition", map[string]any{"from": "retry_wait", "to": "failed", "reason": "patron SECRET-details", "detail": "SECRET-detail"}},
		{"", "campaign.chunk_submitted", map[string]any{"campaign_id": "campaign_off"}},
		{"", "campaign.completed", map[string]any{"campaign_id": "campaign_one", "jobs": 1, "acquisition_complete": true, "title": "SECRET-title"}},
	} {
		if err := db.AppendEvent(ctx, e.job, e.kind, e.detail); err != nil {
			t.Fatal(err)
		}
	}
	if err := router.RunDueAt(ctx, now); !DeliveryFailed(err) || strings.Contains(err.Error(), "SECRET") || len(requests) != 3 {
		t.Fatalf("initial delivery: %d requests, %v", len(requests), err)
	}
	router = build()
	if err := router.RunDueAt(ctx, now.Add(time.Minute)); err != nil || len(requests) != 3 {
		t.Fatalf("early replay: %d requests, %v", len(requests), err)
	}
	if err := router.RunDueAt(ctx, now.Add(5*time.Minute)); err != nil || len(requests) != 4 {
		t.Fatalf("due replay: %d requests, %v", len(requests), err)
	}
	var events [4]Event
	for i := range events {
		body := <-requests
		if strings.Contains(body, "SECRET") || json.Unmarshal([]byte(body), &events[i]) != nil {
			t.Fatalf("unsafe or invalid body: %s", body)
		}
	}
	first, last := events[0], events[3]
	if first.Detail["job_id"] != "job_one" || first.Detail["reason"] != "document_delivery_pending" || first.DeliveryKey == "" || first.DeliveryKey != last.DeliveryKey || first.Detail["seq"] != last.Detail["seq"] {
		t.Fatalf("retry identity: %+v, %+v", first, last)
	}
	if events[1].Detail["reason"] != "unknown" || events[2].Kind != "campaign.completed" || events[2].Detail["acquisition_complete"] != true {
		t.Fatalf("subsequent events: %+v", events[1:3])
	}
	var leaks int
	if err := db.DB().QueryRow(`SELECT count(*) FROM notification_intents WHERE payload_json LIKE '%SECRET%'`).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("sensitive values in the delivery ledger: %d, %v", leaks, err)
	}
}

func TestWebhookEventsBindBacklogToTheReceiverNotTheBearer(t *testing.T) {
	ctx := context.Background()
	db, err := openTestStore(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	policy, err := ResolvePolicy(config.Notify{WebhookEvents: []string{"job.transition"}, WebhookCredentialRef: "env:WEBHOOK_TEST"})
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var e Event
		if err := json.NewDecoder(req.Body).Decode(&e); err != nil {
			t.Error(err)
		}
		requests <- fmt.Sprintf("%s:%s:%v", req.URL.Path, req.Header.Get("Authorization"), e.Detail["job_id"])
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ledger := NewStoreLedger(db)
	start := func(sender Sender) *Router {
		return NewRouter(RouterOptions{Ledger: ledger, Webhook: sender, Policy: policy})
	}
	record := func(id string) {
		t.Helper()
		if err := db.AppendEvent(ctx, id, "job.transition", map[string]any{"from": "resolving", "to": "ready"}); err != nil {
			t.Fatal(err)
		}
	}
	original := start(NewWebhook(server.URL+"/original", "first"))
	record("job_claimed")
	record("job_pending")
	if err := original.queueEvents(ctx, now); err != nil {
		t.Fatal(err)
	}
	due, err := ledger.DueWebhook(ctx, now, 2)
	if err != nil || len(due) != 2 {
		t.Fatalf("queued events: %v, %v", due, err)
	}
	if _, claimed, err := ledger.ClaimWebhook(ctx, due[0].ID, now); err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
	// A restart after a claim cannot prove that the receiver saw nothing.
	// Preserve only the pending leg while the credential cannot resolve.
	if err := start(nil).RunDueAt(ctx, now); err != nil {
		t.Fatal(err)
	}
	record("job_during_outage")
	recovered := start(NewWebhook(server.URL+"/original", "next"))
	if err := recovered.RunDueAt(ctx, now); err != nil {
		t.Fatal(err)
	}
	record("job_old_queue")
	if err := recovered.queueEvents(ctx, now); err != nil {
		t.Fatal(err)
	}
	record("job_old_cursor")
	replacement := start(NewWebhook(server.URL+"/replacement", "next"))
	record("job_new")
	if err := replacement.RunDueAt(ctx, now); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 3 {
		t.Fatalf("expected two posts to the original endpoint and one to the replacement, got %d", len(requests))
	}
	if got := strings.Join([]string{<-requests, <-requests, <-requests}, ","); got != "/original:Bearer next:job_pending,/original:Bearer next:job_during_outage,/replacement:Bearer next:job_new" {
		t.Fatalf("receiver history = %s", got)
	}
}

func TestWebhookEventsDoNotReplayUncertainOrUnsubscribedLegs(t *testing.T) {
	ctx := context.Background()
	db, err := openTestStore(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	sender := &resultWebhookSender{err: errors.New("connection lost at SECRET-url")}
	policy := streamPolicy(t, "campaign.chunk_submitted")
	build := func() *Router {
		return NewRouter(RouterOptions{Ledger: NewStoreLedger(db), Policy: policy, Webhook: sender})
	}
	appendChunk := func(i int) {
		t.Helper()
		if err := db.RecordSystemEvent(ctx, "campaign.chunk_submitted", map[string]any{
			"campaign_id": "campaign_test", "batch_id": fmt.Sprintf("batch-%d", i), "chunk": i, "chunks": 4, "submission_complete": i == 4,
		}); err != nil {
			t.Fatal(err)
		}
	}
	router := build()
	appendChunk(1)
	if err := router.RunDueAt(ctx, now); !DeliveryUncertain(err) || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("uncertain delivery: %v", err)
	}
	appendChunk(2)
	sender.err = &WebhookStatusError{StatusCode: http.StatusTooManyRequests}
	router = build()
	if err := router.RunDueAt(ctx, now); !DeliveryFailed(err) || sender.calls != 2 {
		t.Fatalf("first restart: %v, posts = %+v", err, sender.events)
	}
	router.SetRouting(Routing{Webhook: sender, Policy: streamPolicy(t)})
	appendChunk(3)
	router.SetRouting(Routing{Webhook: sender, Policy: policy})
	appendChunk(4)
	sender.err = nil
	router = build()
	if err := router.RunDueAt(ctx, now.Add(time.Hour)); err != nil || sender.calls != 3 || sender.events[2].Detail["submission_complete"] != true || sender.events[2].Detail["chunk"] != float64(4) {
		t.Fatalf("after resubscribe: %v, posts = %+v", err, sender.events)
	}
}
