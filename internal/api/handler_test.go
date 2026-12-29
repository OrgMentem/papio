// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/batch"
	"papio/internal/bootstrap"
	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/drive"
	"papio/internal/grab"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/ownership"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/triage"
	"papio/internal/update"
	"papio/internal/watch"
	"papio/internal/work"
	"papio/internal/zotio"
)

func testSystem(t *testing.T) *bootstrap.System {
	t.Helper()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	// Adoption is a filesystem contract: pin the root to this test's data
	// dir so nothing here ever reaches the real <downloads>/papio default.
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	return system
}

func TestRouterCapturesDisabledReturnsEmptyResults(t *testing.T) {
	system := testSystem(t)
	system.Captures = nil
	router := Router(system)

	var rows []json.RawMessage
	if rpcErr := callMethod(t, router, "adapter.captures.list", struct{}{}, &rows); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if rows == nil || len(rows) != 0 {
		t.Fatalf("capture list = %#v, want non-nil empty list", rows)
	}

	var purged CapturePurgeResult
	if rpcErr := callMethod(t, router, "adapter.captures.purge", map[string]string{"host": "provider.example.com"}, &purged); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if purged.Removed != 0 {
		t.Fatalf("removed = %d, want 0", purged.Removed)
	}
}

func TestAdapterCaptureV1ReturnsStructuredRoutineOutcomes(t *testing.T) {
	system := testSystem(t)
	system.Captures = nil
	router := Router(system)
	params := map[string]any{
		"url": "https://provider.example/article/42", "provider": "provider", "scenario": "success",
	}
	var result AdapterCaptureResult
	if rpcErr := callMethod(t, router, "adapter.capture_v1", params, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Outcome != "not_permitted" || result.Detail == "" {
		t.Fatalf("capture result = %#v", result)
	}

	params["url"] = "http://provider.example/article/42"
	if rpcErr := callMethod(t, router, "adapter.capture_v1", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("invalid URL RPC error = %#v, want invalid_argument", rpcErr)
	}
}

func callMethod(t *testing.T, router ipc.Router, method string, params any, result any) *ipc.RPCError {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	data, rpcErr := router.Handle(context.Background(), ipc.Request{Method: method, Params: raw})
	if rpcErr == nil && result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			t.Fatalf("decode %s result: %v (%s)", method, err, data)
		}
	}
	return rpcErr
}

func TestTriageSnapshotCountsAndDismiss(t *testing.T) {
	system := testSystem(t)
	watched, err := system.Watches.Create(context.Background(), watch.CreateInput{
		Query: "triage API", Filters: watch.Filters{YearFrom: 2020, OAOnly: true},
		Collection: "Reading", CadenceHours: 24, PerRunCap: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := system.Watches.RecordDigest(context.Background(), watched.ID, time.Now(), []watch.DigestEntry{{
		WorkKey: "10.1000/triage-api", Title: "Triage API", DOI: "10.1000/triage-api", Abstract: "Context",
	}}); err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	var snapshot triage.Snapshot
	if rpcErr := callMethod(t, router, "triage.snapshot", map[string]any{"limit": 100}, &snapshot); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if snapshot.Schema != triage.SchemaVersion || len(snapshot.Items) != 1 || snapshot.Items[0].WatchHit == nil {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	var outcome triageDecideResult
	if rpcErr := callMethod(t, router, "triage.decide", map[string]any{
		"item_id": snapshot.Items[0].ID, "op": "dismiss", "watch_scope": "all",
	}, &outcome); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if outcome.Outcome != "applied" {
		t.Fatalf("dismiss outcome = %+v", outcome)
	}
	var counts triage.Counts
	if rpcErr := callMethod(t, router, "triage.counts", map[string]any{}, &counts); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if counts.PendingTotal != 0 || counts.WatchHits != 0 {
		t.Fatalf("counts after dismiss = %+v", counts)
	}
}

// TestTriageDecideTransportSeamsShareOneMutation proves that the API and
// browser adapters leave the same durable state for one normalized decision.
func TestTriageDecideTransportSeamsShareOneMutation(t *testing.T) {
	seed := func(t *testing.T, system *bootstrap.System) (string, []int64) {
		t.Helper()
		ctx := context.Background()
		ids := make([]int64, 0, 2)
		for i := range 2 {
			watched, err := system.Watches.Create(ctx, watch.CreateInput{
				Query: fmt.Sprintf("shared mutation %d", i), Filters: watch.Filters{YearFrom: 2020},
				Collection: "Reading", CadenceHours: 24, PerRunCap: 5,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := system.Watches.RecordDigest(ctx, watched.ID, time.Now(), []watch.DigestEntry{{
				WorkKey: "10.1000/shared-transport-mutation", DOI: "10.1000/shared-transport-mutation", Title: "Shared mutation",
			}}); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, watched.ID)
		}
		snapshot, err := system.Triage.Snapshot(ctx, triage.SnapshotRequest{Limit: 10})
		if err != nil || len(snapshot.Items) != 1 {
			t.Fatalf("snapshot = %+v, %v, want one grouped hit", snapshot, err)
		}
		return snapshot.Items[0].ID, ids
	}
	surviving := func(t *testing.T, system *bootstrap.System, ids []int64) []int64 {
		t.Helper()
		alive := make([]int64, 0, len(ids))
		for _, id := range ids {
			entries, err := system.Watches.Digest(context.Background(), id, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				alive = append(alive, id)
			}
		}
		return alive
	}

	apiSystem := testSystem(t)
	apiItemID, apiWatchIDs := seed(t, apiSystem)
	var apiResult triageDecideResult
	if rpcErr := callMethod(t, Router(apiSystem), "triage.decide", map[string]any{
		"item_id": apiItemID, "op": "dismiss", "watch_scope": []int64{apiWatchIDs[1]},
	}, &apiResult); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if apiResult.Outcome != "applied" {
		t.Fatalf("API result = %+v, want applied", apiResult)
	}

	browserSystem := testSystem(t)
	browserItemID, browserWatchIDs := seed(t, browserSystem)
	ctx := context.Background()
	const sessionID = "sess-shared-000000000000000000000000"
	if _, err := browserSystem.Browser.Sync(ctx, sessionID, false, []json.RawMessage{
		json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"shared-hello-1","seq":0,"payload":{"extension_version":"1.2.3"}}`),
	}); err != nil {
		t.Fatalf("browser hello: %v", err)
	}
	frame, err := json.Marshal(map[string]any{
		"protocol": protocol.BrowserProtocolVersion, "type": protocol.MsgTriageDecide,
		"msg_id": "shared-decide-1", "seq": 1,
		"payload": protocol.TriageDecidePayload{
			RequestID: "shared-decision-001", ItemID: browserItemID, Op: "dismiss",
			WatchScope: json.RawMessage(fmt.Sprintf("[%d]", browserWatchIDs[1])),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	frames, err := browserSystem.Browser.Sync(ctx, sessionID, false, []json.RawMessage{frame})
	if err != nil {
		t.Fatalf("browser decision: %v", err)
	}
	var browserResult *protocol.TriageDecideResultPayload
	for _, raw := range frames {
		message, err := protocol.DecodeBrowserMessage(raw)
		if err != nil {
			t.Fatal(err)
		}
		if message.Type == protocol.MsgTriageDecideResult {
			browserResult = message.Payload.(*protocol.TriageDecideResultPayload)
		}
	}
	if browserResult == nil || browserResult.Outcome != "applied" {
		t.Fatalf("browser result = %+v, want applied", browserResult)
	}
	apiState := surviving(t, apiSystem, apiWatchIDs)
	browserState := surviving(t, browserSystem, browserWatchIDs)
	if want := []int64{apiWatchIDs[0]}; !slices.Equal(apiState, want) {
		t.Fatalf("API durable state = %v, want %v", apiState, want)
	}
	if want := []int64{browserWatchIDs[0]}; !slices.Equal(browserState, want) {
		t.Fatalf("browser durable state = %v, want %v", browserState, want)
	}
	if len(apiState) != len(browserState) {
		t.Fatalf("transport durable state lengths differ: API %v, browser %v", apiState, browserState)
	}
}

// stats.get is the CLI's and MCP's only route to the acquisition value read
// model the extension already reads over stats_request, so it must decode into
// the same snake_case shape the rest of the JSON surface uses.
func TestStatsGetReportsTheAcquisitionReadModel(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, "wr_stats_api", work.Work{DOI: "10.1000/stats", Title: "Stats"}, "", "",
		job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil); err != nil {
		t.Fatal(err)
	}

	raw, rpcErr := Router(system).Handle(ctx, ipc.Request{Method: "stats.get", Params: json.RawMessage(`{}`)})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var wire struct {
		AcquiredTotal int `json:"acquired_total"`
		Access        struct {
			Other int `json:"other"`
		} `json:"access"`
		Series []struct {
			Acquired int `json:"acquired"`
		} `json:"series"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode stats: %v (%s)", err, raw)
	}
	if wire.AcquiredTotal != 1 {
		t.Fatalf("acquired_total = %d, want 1 (%s)", wire.AcquiredTotal, raw)
	}
	// No accepted candidate was recorded, so the acquisition lands in other.
	if wire.Access.Other != 1 {
		t.Fatalf("access breakdown = %+v, want the job counted under other", wire.Access)
	}
	if len(wire.Series) == 0 {
		t.Fatalf("series = %v, want weekly buckets", wire.Series)
	}
}

// A retraction notice is not a watch hit, so triage.decide must route it to the
// owning source instead of looking for a digest entry that will never exist.
type stubRetractionSource struct {
	item    triage.Item
	applied bool
	err     error
	acked   []string
}

func (s *stubRetractionSource) SnapshotItems(context.Context, *sql.Tx) ([]triage.Item, error) {
	return []triage.Item{s.item}, nil
}

func (s *stubRetractionSource) AcknowledgeRetraction(_ context.Context, itemID string) (bool, error) {
	s.acked = append(s.acked, itemID)
	return s.applied, s.err
}

func TestTriageDecideAcknowledgesRetractionNotice(t *testing.T) {
	system := testSystem(t)
	source := &stubRetractionSource{item: triage.Item{
		Kind: triage.KindRetraction, ID: triage.RetractionIDPrefix + "10.1000/retracted",
		Title: "Retracted work", Ops: []string{"dismiss", "open"},
		Retraction: &triage.Retraction{DOI: "10.1000/retracted", Nature: "retraction", NoticedAt: time.Now().UTC()},
	}, applied: true}
	system.Triage.RegisterSource(source)
	router := Router(system)

	var snapshot triage.Snapshot
	if rpcErr := callMethod(t, router, "triage.snapshot", map[string]any{"limit": 100}, &snapshot); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(snapshot.Items) != 1 || !slices.Contains(snapshot.Items[0].Ops, "dismiss") {
		t.Fatalf("retraction snapshot = %+v, want a dismissable item", snapshot.Items)
	}

	var outcome triageDecideResult
	if rpcErr := callMethod(t, router, "triage.decide", map[string]any{
		"item_id": snapshot.Items[0].ID, "op": "dismiss", "watch_scope": "all",
	}, &outcome); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if outcome.Outcome != "applied" || len(source.acked) != 1 || source.acked[0] != snapshot.Items[0].ID {
		t.Fatalf("dismiss outcome = %+v, acknowledged = %v", outcome, source.acked)
	}

	source.applied = false
	if rpcErr := callMethod(t, router, "triage.decide", map[string]any{
		"item_id": snapshot.Items[0].ID, "op": "dismiss", "watch_scope": "all",
	}, &outcome); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if outcome.Outcome != "already_applied" {
		t.Fatalf("repeat dismiss outcome = %+v, want already_applied", outcome)
	}

	source.err = sql.ErrNoRows
	if rpcErr := callMethod(t, router, "triage.decide", map[string]any{
		"item_id": triage.RetractionIDPrefix + "10.1000/gone", "op": "dismiss", "watch_scope": "all",
	}, &outcome); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if outcome.Outcome != "conflict" {
		t.Fatalf("vanished notice outcome = %+v, want conflict", outcome)
	}
}

// A parked PDF grab advertises dismiss and carries no watch scope, so
// triage.decide over RPC must dismiss it without demanding one, and the grab
// must actually leave the inbox.
func TestTriageDecideDismissesParkedPdfGrab(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	now := store.FormatTime(time.Now())
	if _, err := system.Store.DB().ExecContext(ctx, `
		INSERT INTO pdf_grabs
			(id, url_host, title, state, quarantine_path, job_id, outcome, detail,
			 notified_at, created_at, updated_at, effect_request_id, bind_provenance)
		VALUES ('grab_api_dismiss', 'grab.example', 'Reading copy', 'parked_no_identifier', '', NULL,
			'', '', NULL, ?, ?, '', '')`, now, now); err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	itemID := triage.PdfGrabIDPrefix + "grab_api_dismiss"

	var snapshot triage.Snapshot
	if rpcErr := callMethod(t, router, "triage.snapshot", map[string]any{"limit": 100}, &snapshot); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(snapshot.Items) != 1 || snapshot.Items[0].Kind != triage.KindPdfGrab || snapshot.Items[0].PdfGrab == nil ||
		snapshot.Items[0].PdfGrab.GrabID != "grab_api_dismiss" || !slices.Contains(snapshot.Items[0].Ops, "dismiss") {
		t.Fatalf("snapshot = %+v, want the parked grab offering dismiss", snapshot.Items)
	}

	var outcome triageDecideResult
	if rpcErr := callMethod(t, router, "triage.decide", map[string]any{"item_id": itemID, "op": "dismiss"}, &outcome); rpcErr != nil {
		t.Fatalf("dismiss parked grab: %v", rpcErr)
	}
	if outcome.Outcome != "applied" {
		t.Fatalf("dismiss outcome = %+v, want applied", outcome)
	}
	if rpcErr := callMethod(t, router, "triage.snapshot", map[string]any{"limit": 100}, &snapshot); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(snapshot.Items) != 0 {
		t.Fatalf("snapshot after dismissal = %+v, want the grab gone", snapshot.Items)
	}
}

type preflightOnlyCLI struct {
	zotio.CLI
	result *zotio.PreflightResult
}

func (c preflightOnlyCLI) Preflight(context.Context) (*zotio.PreflightResult, error) {
	return c.result, nil
}

func TestRouterSubmitListGetAndCancel(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		RequestID:     "request_api_01",
		Identifiers:   &protocol.Identifiers{DOI: "10.1000/example"},
	}
	var submitted SubmitResult
	if rpcErr := callMethod(t, router, "acquire.submit", request, &submitted); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if submitted.JobID == "" {
		t.Fatal("empty submitted job id")
	}
	var rows []job.Row
	if rpcErr := callMethod(t, router, "jobs.list", map[string]any{"limit": 10}, &rows); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(rows) != 1 || rows[0].ID != submitted.JobID || rows[0].Work.DOI != "10.1000/example" {
		t.Fatalf("job list = %+v", rows)
	}
	var detail JobDetail
	if rpcErr := callMethod(t, router, "jobs.get", map[string]string{"job_id": submitted.JobID}, &detail); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if detail.Job.ID != submitted.JobID || len(detail.Events) == 0 {
		t.Fatalf("job detail = %+v", detail)
	}
	if rpcErr := callMethod(t, router, "jobs.cancel", map[string]string{"job_id": submitted.JobID}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	cancelled, err := system.Jobs.Get(context.Background(), submitted.JobID)
	if err != nil || cancelled.State != job.StateCancelled {
		t.Fatalf("cancelled job = %+v, %v", cancelled, err)
	}
}

// jobs.cancel is an idempotent no-op on a terminal job, so its "cancelled"
// flag must say whether the job is cancelled, not merely that the call ran: a
// job that settled before the cancel arrived was not stopped by it.
func TestJobsCancelReportsWhetherTheJobIsCancelled(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	type cancelResult struct {
		JobID     string `json:"job_id"`
		Cancelled bool   `json:"cancelled"`
	}

	settled := storeHandlerUnavailableJob(t, system, "wr_cancel_settled", job.TerminalReasonCandidatesExhausted, nil)
	var result cancelResult
	if rpcErr := callMethod(t, router, "jobs.cancel", map[string]string{"job_id": settled}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.JobID != settled || result.Cancelled {
		t.Fatalf("cancel of an unavailable job = %+v, want cancelled=false", result)
	}
	if row, err := system.Jobs.Get(context.Background(), settled); err != nil || row.State != job.StateUnavailable {
		t.Fatalf("settled job after cancel = %+v, %v; want still unavailable", row, err)
	}

	var submitted SubmitResult
	if rpcErr := callMethod(t, router, "acquire.submit", protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_cancel_live",
		Identifiers: &protocol.Identifiers{DOI: "10.1000/cancel-live"},
	}, &submitted); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	for range 2 { // the repeat finds it already cancelled, which is still true
		result = cancelResult{}
		if rpcErr := callMethod(t, router, "jobs.cancel", map[string]string{"job_id": submitted.JobID}, &result); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if result.JobID != submitted.JobID || !result.Cancelled {
			t.Fatalf("cancel of a live job = %+v, want cancelled=true", result)
		}
	}
}

func TestRouterSubmitV2ReportsExistingAndHonorsForce(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		RequestID:     "request_api_dedup_01",
		Identifiers:   &protocol.Identifiers{DOI: "10.1000/api-dedup"},
	}
	var first SubmitV2Result
	if rpcErr := callMethod(t, router, "acquire.submit_v2", map[string]any{"request": request}, &first); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if first.JobID == "" || first.Existing {
		t.Fatalf("first submission = %+v, want new job", first)
	}
	request.RequestID = "request_api_dedup_02"
	var existing SubmitV2Result
	if rpcErr := callMethod(t, router, "acquire.submit_v2", map[string]any{"request": request}, &existing); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !existing.Existing || existing.JobID != first.JobID {
		t.Fatalf("deduplicated submission = %+v, want existing job %q", existing, first.JobID)
	}
	var forced SubmitV2Result
	if rpcErr := callMethod(t, router, "acquire.submit_v2", map[string]any{"request": request, "force": true}, &forced); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if forced.Existing || forced.JobID == first.JobID {
		t.Fatalf("forced submission = %+v, want fresh job", forced)
	}
	rows, err := system.Jobs.List(context.Background(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("jobs = %+v, want two jobs after force", rows)
	}
}

func TestRouterSubmitEnvelopeAutoImportOverride(t *testing.T) {
	system := testSystem(t)
	system.App.Config.Zotio.AutoImport = true
	router := Router(system)
	disabled := false
	request := protocol.WorkRequest{
		SchemaVersion: protocol.WorkRequestSchemaVersion,
		RequestID:     "request_api_auto_import",
		Identifiers:   &protocol.Identifiers{DOI: "10.1000/auto-import"},
	}
	var submitted SubmitResult
	params := struct {
		Request    protocol.WorkRequest `json:"request"`
		AutoImport *bool                `json:"auto_import"`
	}{Request: request, AutoImport: &disabled}
	if rpcErr := callMethod(t, router, "acquire.submit", params, &submitted); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	row, err := system.Jobs.Get(context.Background(), submitted.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if row.Policy.AutoImport {
		t.Fatal("explicit auto_import=false did not override config default")
	}
}

func TestRouterRetryAndStrictEmptyParams(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, "request_api_retry", work.Work{DOI: "10.1000/retry"}, "", "", job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any"}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateFailed, nil, job.WithTerminalReason("test")); err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	if rpcErr := callMethod(t, router, "jobs.retry", map[string]string{"job_id": id}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	row, _ := system.Jobs.Get(ctx, id)
	if row.State != job.StateResolving {
		t.Fatalf("retry state = %s", row.State)
	}
	if rpcErr := callMethod(t, router, "ping", map[string]bool{"unexpected": true}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("ping unknown params error = %+v", rpcErr)
	}
}

func TestDaemonStatusProvesRunningBudgetWithoutWideningPing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PAPIO_PROVIDER_BUDGET_DIR", dir)
	system := testSystem(t)
	t.Setenv("PAPIO_PROVIDER_BUDGET_DIR", t.TempDir())
	router := Router(system)
	want, err := budget.ProviderBudgetDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	var status DaemonStatusResult
	if rpcErr := callMethod(t, router, "daemon.status_v1", struct{}{}, &status); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !status.ProviderBudgetShared || status.ProviderBudgetDigest != want || status.Status != "ok" {
		t.Fatalf("status = %+v", status)
	}
	if rpcErr := callMethod(t, router, "daemon.status_v1", map[string]int{"unexpected": 1}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("unexpected status parameter: %v", rpcErr)
	}
	system.Updates = nil
	var legacy map[string]any
	if rpcErr := callMethod(t, router, "ping", struct{}{}, &legacy); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if legacy["provider_budget_digest"] != nil || legacy["provider_budget_shared"] != nil {
		t.Fatalf("ping shape changed: %v", legacy)
	}
}

func TestRouterPingIncludesBrowserSession(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	var status struct {
		Status             string `json:"status"`
		Version            string `json:"version"`
		ExtensionConnected bool   `json:"extension_connected"`
		ExtensionVersion   string `json:"extension_version"`
	}
	if rpcErr := callMethod(t, router, "ping", struct{}{}, &status); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if status.Status != "ok" || status.Version != Version || status.ExtensionConnected || status.ExtensionVersion != "" {
		t.Fatalf("initial ping = %+v", status)
	}

	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-hello-status","seq":0,"payload":{"extension_version":"1.2.3"}}`)
	if rpcErr := callMethod(t, router, "browser.sync", map[string]any{"messages": []json.RawMessage{hello}}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if rpcErr := callMethod(t, router, "ping", struct{}{}, &status); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !status.ExtensionConnected || status.ExtensionVersion != "1.2.3" {
		t.Fatalf("connected ping = %+v", status)
	}
}

func TestPingAnswersWhileBrowserHandlerHoldsSessionLock(t *testing.T) {
	system := testSystem(t)
	system.Updates = nil
	ctx := context.Background()
	const holder = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const pending = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"hello-ping-lock","seq":0,"payload":{"extension_version":"1.2.3"}}`)
	for _, session := range []string{holder, pending} {
		if _, err := system.Browser.Sync(ctx, session, false, []json.RawMessage{hello}); err != nil {
			t.Fatal(err)
		}
	}
	grabID := seedAPIGrab(t, system, "ping-lock")
	entered := make(chan struct{})
	release := make(chan struct{})
	system.App.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		close(entered)
		<-release
		return pdf.ValidationReport{}, errors.New("validation unavailable")
	}
	request, err := json.Marshal(map[string]any{
		"protocol": protocol.BrowserProtocolVersion, "type": protocol.MsgPdfGrabSuggestRequest,
		"msg_id": "suggest-ping-lock", "seq": 1,
		"payload": protocol.PdfGrabSuggestRequestPayload{RequestID: "suggest-ping-lock", GrabID: grabID},
	})
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	t.Cleanup(func() {
		close(release)
		workers.Wait()
	})
	syncResult := make(chan error, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		_, err := system.Browser.Sync(ctx, pending, false, []json.RawMessage{request})
		syncResult <- err
	}()
	select {
	case <-entered:
	case err := <-syncResult:
		t.Fatalf("browser handler returned before validation: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("browser handler never entered validation")
	}

	type response struct {
		body []byte
		err  *ipc.RPCError
	}
	answer := make(chan response, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		body, err := ping(ctx, json.RawMessage(`{}`), system, &atomic.Bool{})
		answer <- response{body, err}
	}()
	select {
	case got := <-answer:
		if got.err != nil {
			t.Fatal(got.err)
		}
		var status statusResult
		if err := json.Unmarshal(got.body, &status); err != nil {
			t.Fatal(err)
		}
		if status.Status != "ok" || status.Version != Version || !status.ExtensionConnected ||
			status.ExtensionVersion != "1.2.3" || status.PendingBrowserSessions != 1 || status.BrowserSessionDenied != 1 {
			t.Fatalf("ping while the bridge is locked = %+v", status)
		}
	case <-time.After(time.Second):
		t.Fatal("version ping waits for the browser handler's session lock")
	}
}

func TestRouterPingIncludesUpdatesOnlyWhenEnabled(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	var disabled map[string]json.RawMessage
	if rpcErr := callMethod(t, router, "ping", struct{}{}, &disabled); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if _, ok := disabled["update_available"]; ok {
		t.Fatalf("disabled papio update status = %s", disabled)
	}
	if _, ok := disabled["zotio_update_available"]; ok {
		t.Fatalf("disabled zotio update status = %s", disabled)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v99.0.0","html_url":"https://example.test/releases/v99.0.0"}`))
	}))
	defer server.Close()
	system.Updates = update.NewWithOptions(update.Options{
		DataDir:     system.Config.DataDir,
		ReleasesURL: server.URL,
		Client:      server.Client(),
	})
	papioCache := []byte(`{"latest_version":"99.0.0","url":"https://example.test/releases/v99.0.0"}`)
	if err := os.WriteFile(filepath.Join(system.Config.DataDir, "update-cache.json"), papioCache, 0o600); err != nil {
		t.Fatal(err)
	}
	cache := []byte(`{"latest_version":"1.1.0","url":"https://example.test/zotio","installed_version":"1.0.0"}`)
	if err := os.WriteFile(filepath.Join(system.Config.DataDir, "update-cache-zotio.json"), cache, 0o600); err != nil {
		t.Fatal(err)
	}
	var enabled struct {
		UpdateAvailable      *bool  `json:"update_available"`
		LatestVersion        string `json:"latest_version"`
		ZotioUpdateAvailable *bool  `json:"zotio_update_available"`
		ZotioLatestVersion   string `json:"zotio_latest_version"`
	}
	if rpcErr := callMethod(t, router, "ping", struct{}{}, &enabled); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if enabled.UpdateAvailable == nil || !*enabled.UpdateAvailable || enabled.LatestVersion != "99.0.0" {
		t.Fatalf("enabled update status = %+v", enabled)
	}
	if enabled.ZotioUpdateAvailable == nil || !*enabled.ZotioUpdateAvailable || enabled.ZotioLatestVersion != "1.1.0" {
		t.Fatalf("enabled Zotio update status = %+v", enabled)
	}
	if info := system.Updates.Check(context.Background()); info == nil || info.LatestVersion != "99.0.0" {
		t.Fatalf("background update refresh did not settle: %+v", info)
	}
}

func TestRouterPingReturnsCachedUpdateBeforeRefresh(t *testing.T) {
	system := testSystem(t)
	refreshStarted := make(chan struct{}, 1)
	releaseRefresh := make(chan struct{})
	released := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case refreshStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseRefresh:
		case <-time.After(2 * time.Second):
		}
		_, _ = w.Write([]byte(`{"tag_name":"v99.0.0","html_url":"https://example.test/releases/v99.0.0"}`))
	}))
	defer server.Close()
	defer func() {
		if !released {
			close(releaseRefresh)
		}
	}()
	system.Updates = update.NewWithOptions(update.Options{
		DataDir:     system.Config.DataDir,
		ReleasesURL: server.URL,
		Client:      server.Client(),
	})

	start := time.Now()
	if rpcErr := callMethod(t, Router(system), "ping", struct{}{}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("ping blocked on update refresh for %s", elapsed)
	}
	select {
	case <-refreshStarted:
	case <-time.After(time.Second):
		t.Fatal("ping did not trigger an update refresh")
	}
	close(releaseRefresh)
	released = true
	// Join the background refresh through the checker's own serialization
	// before TempDir cleanup removes its cache directory.
	if info := system.Updates.Check(context.Background()); info == nil || info.LatestVersion != "99.0.0" {
		t.Fatalf("background update refresh did not settle: %+v", info)
	}
}

func TestRouterPingStartsOnlyOneBackgroundUpdateRefresh(t *testing.T) {
	system := testSystem(t)
	refreshStarted := make(chan struct{}, 1)
	extraRefresh := make(chan struct{}, 1)
	releaseRefresh := make(chan struct{})
	released := false
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if refreshes.Add(1) > 1 {
			select {
			case extraRefresh <- struct{}{}:
			default:
			}
		}
		select {
		case refreshStarted <- struct{}{}:
		default:
		}
		<-releaseRefresh
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	defer func() {
		if !released {
			close(releaseRefresh)
		}
	}()
	system.Updates = update.NewWithOptions(update.Options{
		DataDir:     system.Config.DataDir,
		ReleasesURL: server.URL,
		Client:      server.Client(),
	})
	router := Router(system)

	if rpcErr := callMethod(t, router, "ping", struct{}{}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	select {
	case <-refreshStarted:
	case <-time.After(time.Second):
		t.Fatal("ping did not trigger an update refresh")
	}

	pingDone := make(chan *ipc.RPCError, 10)
	for range 10 {
		go func() {
			_, rpcErr := router.Handle(context.Background(), ipc.Request{Method: "ping", Params: json.RawMessage(`{}`)})
			pingDone <- rpcErr
		}()
	}
	// Give every rapid ping time to observe the active refresh before the
	// blocked checker is released.
	time.Sleep(50 * time.Millisecond)
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes started = %d, want 1", refreshes.Load())
	}
	close(releaseRefresh)
	released = true
	for range 10 {
		select {
		case rpcErr := <-pingDone:
			if rpcErr != nil {
				t.Fatal(rpcErr)
			}
		case <-time.After(time.Second):
			t.Fatal("ping did not return after refresh completed")
		}
	}
	select {
	case <-extraRefresh:
		t.Fatal("rapid pings started an additional queued refresh")
	case <-time.After(250 * time.Millisecond):
	}
	// Join the one background refresh before TempDir cleanup removes its cache.
	_ = system.Updates.Check(context.Background())
}

func TestZotioPreflightCachesInstalledVersion(t *testing.T) {
	system := testSystem(t)
	system.Zotio = &zotio.Service{
		CLI: preflightOnlyCLI{result: &zotio.PreflightResult{Version: "1.2.3"}},
	}
	var result zotio.PreflightResult
	if rpcErr := callMethod(t, Router(system), "zotio.preflight", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if got := update.NewZotio(system.Config.DataDir).InstalledVersion(); got != "1.2.3" {
		t.Fatalf("cached Zotio version = %q", got)
	}
}

func TestZotioDeliveryChecksTheRouteInsteadOfRegistryDefaults(t *testing.T) {
	system := testSystem(t)
	system.Zotio = &zotio.Service{CLI: preflightOnlyCLI{result: &zotio.PreflightResult{
		Version: "1.2.3", Capabilities: []zotio.Capability{{Path: "import apply", WriteTarget: "web_api"}},
	}}}
	var result zotio.DeliveryCheck
	if rpcErr := callMethod(t, Router(system), "zotio.preflight_delivery_v1", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.NewItemVia != "connector" || result.ExistingItemVia != "connector" || result.Connector != "unsupported" {
		t.Fatalf("an older zotio cannot verify either stored route: %+v", result)
	}
}

func TestRouterDoctorProducesStructuredReport(t *testing.T) {
	system := testSystem(t)
	var result struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name string `json:"name"`
		} `json:"checks"`
	}
	if rpcErr := callMethod(t, Router(system), "doctor.run", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(result.Checks) == 0 {
		t.Fatal("doctor returned no checks")
	}
}

func TestRouterShutdownRespondsThenCancels(t *testing.T) {
	system := testSystem(t)
	ctx, cancel := context.WithCancel(context.Background())
	var result map[string]bool
	if rpcErr := callMethod(t, RouterWithShutdown(system, cancel), "daemon.shutdown", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !result["stopping"] {
		t.Fatalf("shutdown result = %v", result)
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("shutdown callback was not invoked")
	}
}

func TestBrowserProfileRequiresHostDeclaration(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	const session = "profile-session-01"
	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-profile-1","seq":0,"payload":{"extension_version":"1.2.3"}}`)
	request := map[string]any{"session_id": session, "require_profile": true, "messages": []json.RawMessage{hello}}
	if err := callMethod(t, router, "browser.sync", request, nil); err == nil || err.Code != "invalid_argument" {
		t.Fatalf("missing declaration after a restart: %v", err)
	}
	if err := callMethod(t, router, BrowserHostHelloMethod, map[string]string{"session_id": session, "profile_id": ""}, nil); err != nil {
		t.Fatal(err)
	}
	if err := callMethod(t, router, "browser.sync", request, nil); err != nil {
		t.Fatalf("invalid profile should still permit a manual connection: %v", err)
	}
	spoof := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-profile-2","seq":0,"payload":{"extension_version":"1.2.3","profile_id":"p-17"}}`)
	if err := callMethod(t, router, "browser.sync", map[string]any{"session_id": "other", "messages": []json.RawMessage{spoof}}, nil); err == nil || err.Code != "invalid_argument" {
		t.Fatalf("extension supplied a profile ID: %v", err)
	}
	if sessions, _, _ := system.Browser.Sessions(); len(sessions) != 1 || sessions[0].ID != session {
		t.Fatalf("unexpected connections: %+v", sessions)
	}
}

func TestRouterBrowserSyncHandshakeAndInvalidFrame(t *testing.T) {
	system := testSystem(t)
	router := Router(system)

	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-hello-1","seq":0,"payload":{"extension_version":"1.0.0"}}`)
	var result struct {
		Outbound []json.RawMessage `json:"outbound"`
	}
	if rpcErr := callMethod(t, router, "browser.sync", map[string]any{"messages": []json.RawMessage{hello}}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(result.Outbound) != 1 {
		t.Fatalf("outbound = %d frames, want 1 (hello_ack)", len(result.Outbound))
	}
	msg, err := protocol.DecodeBrowserMessage(result.Outbound[0])
	if err != nil || msg.Type != protocol.MsgHelloAck {
		t.Fatalf("outbound[0] = %+v, %v", msg, err)
	}

	// An empty poll is valid and returns no frames.
	var empty struct {
		Outbound []json.RawMessage `json:"outbound"`
	}
	if rpcErr := callMethod(t, router, "browser.sync", map[string]any{}, &empty); rpcErr != nil {
		t.Fatal(rpcErr)
	}

	// A structurally invalid frame fails closed as invalid_argument.
	bad := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"x","seq":0,"payload":{"extension_version":"1.0.0"}}`)
	rpcErr := callMethod(t, router, "browser.sync", map[string]any{"messages": []json.RawMessage{bad}}, nil)
	if rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("invalid frame error = %+v, want invalid_argument", rpcErr)
	}
}

func TestRouterActionsOpenQueuesCompatibleHandoff(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.DataDir = storetest.DataDir(t)
	// Adoption is a filesystem contract: pin the root to this test's data
	// dir so nothing here ever reaches the real <downloads>/papio default.
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	id, err := system.Jobs.CreateRequest(ctx, "request_api_focus", work.Work{DOI: "10.1000/focus"}, "", "", job.Policy{
		AccessMode: config.ModeDelegated, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving},
		{job.StateResolving, job.StateFetching},
		{job.StateFetching, job.StateAwaitingHuman},
	} {
		if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := system.Jobs.OpenHumanAction(ctx, id, "openurl_handoff", app.OABrowserHandoffActionDetail("https://oa.example.test/focus.pdf"), job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	router := Router(system)

	var unavailable ActionsOpenResult
	if rpcErr := callMethod(t, router, "actions.open", map[string]any{"job_ids": []string{id}}, &unavailable); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if unavailable.SessionLive || unavailable.Queued != 0 {
		t.Fatalf("no-session result = %+v, want queued:0 session_live:false", unavailable)
	}

	// A legacy native host (no session_id) is indistinguishable from any other
	// legacy host, and they all share one session identity — so a stale
	// pre-0.8.0 host can be the caller behind a newer host's version metadata.
	// Its parser fails closed on an unknown type and drops the whole session,
	// so handoff_focus must never be queued for a legacy session.
	legacyHello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-focus-000","seq":0,"payload":{"extension_version":"0.8.0"}}`)
	if rpcErr := callMethod(t, router, "browser.sync", map[string]any{"messages": []json.RawMessage{legacyHello}}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var legacy ActionsOpenResult
	if rpcErr := callMethod(t, router, "actions.open", map[string]any{"job_ids": []string{id}}, &legacy); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if legacy.SessionLive || legacy.Queued != 0 {
		t.Fatalf("legacy-session result = %+v, want queued:0 session_live:false so the CLI takes the OS fallback", legacy)
	}
	var legacyPolled struct {
		Outbound []json.RawMessage `json:"outbound"`
	}
	if rpcErr := callMethod(t, router, "browser.sync", map[string]any{}, &legacyPolled); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	for _, raw := range legacyPolled.Outbound {
		if msg, err := protocol.DecodeBrowserMessage(raw); err == nil && msg.Type == protocol.MsgHandoffFocus {
			t.Fatal("legacy holder received handoff_focus; its parser would drop the whole session")
		}
	}

	const sessionID = "aaaabbbbccccddddeeeeffff00001111"
	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-focus-001","seq":0,"payload":{"extension_version":"0.8.0"}}`)
	if rpcErr := callMethod(t, router, "browser.sync",
		map[string]any{"session_id": sessionID, "messages": []json.RawMessage{hello}}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var queued ActionsOpenResult
	if rpcErr := callMethod(t, router, "actions.open", map[string]any{"job_ids": []string{id}}, &queued); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !queued.SessionLive || queued.Queued != 1 {
		t.Fatalf("compatible-session result = %+v, want queued:1 session_live:true", queued)
	}
	var polled struct {
		Outbound []json.RawMessage `json:"outbound"`
	}
	if rpcErr := callMethod(t, router, "browser.sync", map[string]any{"session_id": sessionID}, &polled); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(polled.Outbound) != 1 {
		t.Fatalf("poll outbound = %d frames, want one handoff_focus", len(polled.Outbound))
	}
	msg, err := protocol.DecodeBrowserMessage(polled.Outbound[0])
	if err != nil || msg.Type != protocol.MsgHandoffFocus || msg.JobID != id {
		t.Fatalf("focus outbound = %+v, %v", msg, err)
	}
}

// TestRouterActionsOpenCountsRepeatedJobIDsOnce pins the actions.open entry
// contract: job_ids is a set. A job named more than once is focused once,
// counted once and audited once, and the audit batch_size is the number of
// distinct jobs, so neither the CLI's accounting nor the drain trail is
// inflated by a repeated id (ledger finding papio-057aab03e0b0d461).
func TestRouterActionsOpenCountsRepeatedJobIDsOnce(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	park := func(requestID, doi string) string {
		id, err := system.Jobs.CreateRequest(ctx, requestID, work.Work{DOI: doi}, "", "", job.Policy{
			AccessMode: config.ModeDelegated, DesiredVersion: "any",
		}, nil, job.PrincipalUnknown)
		if err != nil {
			t.Fatal(err)
		}
		for _, edge := range [][2]string{
			{job.StateQueued, job.StateResolving},
			{job.StateResolving, job.StateFetching},
			{job.StateFetching, job.StateAwaitingHuman},
		} {
			if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := system.Jobs.OpenHumanAction(ctx, id, "openurl_handoff", app.OABrowserHandoffActionDetail("https://oa.example.test/"+requestID+".pdf"), job.Access(false, "")); err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := park("request_api_dup_first", "10.1000/dup-first")
	second := park("request_api_dup_second", "10.1000/dup-second")
	router := Router(system)

	const sessionID = "aaaabbbbccccddddeeeeffff00002222"
	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-dup-001","seq":0,"payload":{"extension_version":"0.8.0"}}`)
	if rpcErr := callMethod(t, router, "browser.sync",
		map[string]any{"session_id": sessionID, "messages": []json.RawMessage{hello}}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}

	var opened ActionsOpenResult
	if rpcErr := callMethod(t, router, "actions.open",
		map[string]any{"job_ids": []string{second, first, second, second, first}}, &opened); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !opened.SessionLive || opened.Queued != 2 {
		t.Fatalf("actions.open = %+v, want queued:2 session_live:true for two distinct jobs", opened)
	}
	for _, id := range []string{first, second} {
		events, err := system.Jobs.Events(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		audits := 0
		for _, event := range events {
			if event["kind"] != drive.HandoffOpenedEvent {
				continue
			}
			audits++
			detail, _ := event["detail"].(map[string]any)
			if fmt.Sprint(detail["batch_size"]) != "2" {
				t.Fatalf("%s detail = %+v, want batch_size 2, the distinct job count", id, detail)
			}
		}
		if audits != 1 {
			t.Fatalf("job %s recorded %d %s events, want 1", id, audits, drive.HandoffOpenedEvent)
		}
	}
}

// Live 2026-09-24 (job_49a7…): the manual download that the PMC open-access
// page left behind resolved, like every manual download, to the library's
// OpenURL route, and that library had already reported no entitlement. An
// operator's `papio actions open` on it must not open the library: the daemon
// sends that job back to resolving, where the live open-access handoff is
// re-derived, and `actions.open_plan` tells the CLI so beforehand. A plain
// manual download keeps its library route.
func TestRouterActionsOpenRediscoversAnOpenAccessManualDownload(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.AccessMode = config.ModeDelegated
	cfg.DataDir = storetest.DataDir(t)
	cfg.Browser.AdoptionRoot = filepath.Join(cfg.DataDir, "adoptions")
	cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	parkManual := func(requestID, doi, route string) (string, int64) {
		t.Helper()
		id, err := system.Jobs.CreateRequest(ctx, requestID, work.Work{DOI: doi}, "", "", job.Policy{
			AccessMode: config.ModeDelegated, DesiredVersion: "any",
		}, nil, job.PrincipalUnknown)
		if err != nil {
			t.Fatal(err)
		}
		if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
			t.Fatal(err)
		}
		if err := system.Jobs.ParkWithHumanAction(ctx, id, job.StateResolving, job.StateAwaitingHuman, "openurl_handoff",
			route, nil, job.Access(false, "anti_bot")); err != nil {
			t.Fatal(err)
		}
		// The browser drove the handoff and could not work the page.
		if _, err := system.Jobs.S.DB().ExecContext(ctx, `UPDATE human_actions SET status='resolved' WHERE job_id=?`, id); err != nil {
			t.Fatal(err)
		}
		if err := system.Jobs.RecordEvent(ctx, id, "browser.provider_outcome", map[string]any{"outcome": "ui_changed"}); err != nil {
			t.Fatal(err)
		}
		manual, err := system.Jobs.OpenHumanAction(ctx, id, "manual_download",
			"papio has no adapter for this provider yet; download the PDF yourself for now", job.Access(false, "landing_page"))
		if err != nil {
			t.Fatal(err)
		}
		return id, manual
	}
	oa, oaManual := parkManual("request_api_oa_manual", "10.1000/oa-manual",
		app.OABrowserHandoffActionDetail("https://pmc.example.org/articles/PMC1/"))
	plain, _ := parkManual("request_api_plain_manual", "10.1000/plain-manual", app.InstitutionalOpenURLHandoffDetail)
	router := Router(system)
	const sessionID = "aaaabbbbccccddddeeeeffff00002222"
	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-oa-manual-001","seq":0,"payload":{"extension_version":"0.8.0"}}`)
	if rpcErr := callMethod(t, router, "browser.sync",
		map[string]any{"session_id": sessionID, "messages": []json.RawMessage{hello}}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}

	var plan ActionsOpenPlanResult
	if rpcErr := callMethod(t, router, "actions.open_plan", map[string]any{"job_ids": []string{oa, plain}}, &plan); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !slices.Equal(plan.Rediscover, []string{oa}) {
		t.Fatalf("plan = %+v, want only the open-access manual download rediscovered", plan)
	}
	var route ActionRouteResult
	params := map[string]any{"job_id": oa, "action_id": oaManual, "revision": 1, "refresh": true}
	if rpcErr := callMethod(t, router, "actions.route_v1", params, &route); rpcErr != nil || !route.Rediscover || route.URL != "" {
		t.Fatalf("manual route = %+v, %v, want rediscovery without a library URL", route, rpcErr)
	}
	params["revision"] = 2
	if rpcErr := callMethod(t, router, "actions.route_v1", params, nil); rpcErr == nil || rpcErr.Code != "conflict" {
		t.Fatalf("stale manual route error = %v, want conflict", rpcErr)
	}
	params["url"] = "https://example.test/"
	if rpcErr := callMethod(t, router, "actions.route_v1", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("unknown route parameter error = %v, want invalid_argument", rpcErr)
	}
	if row, err := system.Jobs.Get(ctx, oa); err != nil || row.State != job.StateAwaitingHuman {
		t.Fatalf("the plan changed the job: %+v, %v", row, err)
	}

	var opened ActionsOpenResult
	if rpcErr := callMethod(t, router, "actions.open", map[string]any{"job_ids": []string{oa, plain}}, &opened); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !opened.SessionLive || opened.Queued != 1 {
		t.Fatalf("actions.open = %+v, want only the plain manual download focused", opened)
	}
	row, err := system.Jobs.Get(ctx, oa)
	if err != nil || row.State != job.StateResolving {
		t.Fatalf("open-access manual download job = %+v, %v; want resolving", row, err)
	}
	var status string
	if err := system.Jobs.S.DB().QueryRowContext(ctx, `SELECT status FROM human_actions WHERE id=?`, oaManual).Scan(&status); err != nil || status != "resolved" {
		t.Fatalf("open-access manual download status=%q err=%v", status, err)
	}
	open, err := system.Jobs.ListOpenHumanActionsForJobs(ctx, []string{oa})
	if err != nil || len(open) != 0 {
		t.Fatalf("open actions = %+v, %v; want no library handoff", open, err)
	}
	var polled struct {
		Outbound []json.RawMessage `json:"outbound"`
	}
	if rpcErr := callMethod(t, router, "browser.sync", map[string]any{"session_id": sessionID}, &polled); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	for _, raw := range polled.Outbound {
		if msg, err := protocol.DecodeBrowserMessage(raw); err == nil && msg.JobID == oa {
			t.Fatalf("the open-access manual download was offered to the browser: %s", msg.Type)
		}
	}
}

func TestRouterBrowserSessionsAndClaim(t *testing.T) {
	system := testSystem(t)
	router := Router(system)

	hello := json.RawMessage(`{"protocol":"papio-browser/1","type":"hello","msg_id":"client-hello-2","seq":0,"payload":{"extension_version":"1.2.3","browser":"firefox","adapter_versions":{"sage":"0.2.0"},"features":["institution_name_v1"]}}`)
	if rpcErr := callMethod(t, router, "browser.sync",
		map[string]any{"session_id": "aaaabbbbccccddddeeeeffff00001111", "messages": []json.RawMessage{hello}}, nil); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var result struct {
		Sessions []struct {
			ID               string `json:"id"`
			ExtensionVersion string `json:"extension_version"`
			Holder           bool   `json:"holder"`
		} `json:"sessions"`
		DeniedHellos int `json:"denied_hellos"`
	}
	if rpcErr := callMethod(t, router, "browser.sessions", struct{}{}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(result.Sessions) != 1 || !result.Sessions[0].Holder || result.Sessions[0].ExtensionVersion != "1.2.3" {
		t.Fatalf("sessions = %+v", result)
	}
	legacy, rpcErr := browserSessions(json.RawMessage(`{}`), system)
	if rpcErr != nil || bytes.Contains(legacy, []byte(`"browser"`)) {
		t.Fatalf("legacy sessions must not include browser: %s, %v", legacy, rpcErr)
	}
	var v2 struct {
		Sessions []struct {
			Browser string `json:"browser"`
		} `json:"sessions"`
	}
	if rpcErr := callMethod(t, router, "browser.sessions_v2", struct{}{}, &v2); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(v2.Sessions) != 1 || v2.Sessions[0].Browser != "firefox" {
		t.Fatalf("v2 sessions = %+v", v2)
	}
	for _, method := range []string{"browser.sessions_v2", "browser.sessions_v3"} {
		var data struct {
			Sessions []struct {
				Adapters map[string]string `json:"adapter_versions"`
				Features []string          `json:"features"`
			} `json:"sessions"`
		}
		if rpcErr := callMethod(t, router, method, struct{}{}, &data); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if len(data.Sessions) != 1 {
			t.Fatalf("%s: %+v", method, data)
		}
		s := data.Sessions[0]
		if method == "browser.sessions_v2" {
			if s.Adapters != nil || s.Features != nil {
				t.Fatalf("strict v2 client received capabilities: %+v", s)
			}
		} else if s.Adapters["sage"] != "0.2.0" || len(s.Features) != 1 || s.Features[0] != "institution_name_v1" {
			t.Fatalf("v3 lost worker capabilities: %+v", s)
		}
	}
	rpcErr = callMethod(t, router, "browser.claim", map[string]string{"session_id": "nonexistent"}, nil)
	if rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("claim unknown session = %+v, want invalid_argument", rpcErr)
	}
}

func TestRouterResolveIdentityReviewAction(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, "request_api_review", work.Work{DOI: "10.1000/review"}, "", "", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving},
		{job.StateResolving, job.StateFetching},
		{job.StateFetching, job.StateValidating},
		{job.StateValidating, job.StateNeedsReview},
	} {
		if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	actionID, err := system.Jobs.OpenHumanAction(ctx, id, "verify_identity", "local quarantine file: /tmp/review.pdf", job.Access(false, ""))
	if err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	var result struct {
		JobID string `json:"job_id"`
		State string `json:"state"`
	}
	if rpcErr := callMethod(t, router, "actions.resolve", map[string]any{"action_id": actionID, "verdict": "reject"}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.JobID != id || result.State != job.StateCancelled {
		t.Fatalf("resolve result = %+v", result)
	}
	if rpcErr := callMethod(t, router, "actions.resolve", map[string]any{"action_id": actionID, "verdict": "maybe"}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("invalid verdict error = %+v", rpcErr)
	}

	wrongID, err := system.Jobs.OpenHumanAction(ctx, id, "manual_download", "not an identity review", job.Access(false, ""))
	if err != nil {
		t.Fatal(err)
	}
	if rpcErr := callMethod(t, router, "actions.resolve", map[string]any{"action_id": wrongID, "verdict": "accept"}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("wrong action kind error = %+v", rpcErr)
	}
}

func TestRouterDiscoverySearchValidatesParams(t *testing.T) {
	router := Router(testSystem(t))
	for _, params := range []any{
		map[string]any{},
		map[string]any{"query": " \t"},
		map[string]any{"query": "climate", "unexpected": true},
	} {
		if rpcErr := callMethod(t, router, "discovery.search", params, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("params %v: RPC error = %+v, want invalid_argument", params, rpcErr)
		}
	}
}

func TestRouterDiscoverySearchAcceptsCitationSnowballWithoutQuery(t *testing.T) {
	system := testSystem(t)
	system.Discovery = nil
	router := Router(system)
	params := map[string]any{
		"cites": "10.1000/seed", "cited_by": "10.1000/backward", "related_to": "10.1000/related",
	}
	if rpcErr := callMethod(t, router, "discovery.search", params, nil); rpcErr == nil || rpcErr.Code != "precondition_failed" {
		t.Fatalf("citation snowball params RPC error = %+v, want precondition_failed", rpcErr)
	}
}

func TestRouterAcquireReportJoinsManifestAgainstLiveJobState(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, "batch-dededededededededededededededede-11111111111111111111111111111111", work.Work{DOI: "10.1000/report"}, "", "Reading", job.Policy{
		AccessMode: config.ModeConservative, DesiredVersion: "any", Collection: "Reading",
	}, nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateQueued, job.StateResolving, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.Transition(ctx, id, job.StateResolving, job.StateReady, nil); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.RecordEvent(ctx, id, "zotio.auto_import", map[string]any{
		"status": "applied", "parent_key": "PA123", "attachment_key": "AT456",
	}); err != nil {
		t.Fatal(err)
	}
	manifest := &batch.Manifest{
		SchemaVersion: batch.SchemaVersion, ID: "batch-dededededededededededededededede", CreatedAt: "2026-07-15T12:00:00Z", Collection: "Reading",
		Works: []batch.ManifestWork{{
			RequestID: "batch-dededededededededededededededede-11111111111111111111111111111111", JobID: id, Status: "submitted",
			Work: protocol.WorkRequest{SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "batch-dededededededededededededededede-11111111111111111111111111111111", Identifiers: &protocol.Identifiers{DOI: "10.1000/report"}, Collection: "Reading"},
		}},
	}
	if err := batch.Write(system.Config.DataDir, manifest); err != nil {
		t.Fatal(err)
	}
	var report batch.Report
	if rpcErr := callMethod(t, Router(system), "acquire.report", AcquireReportParams{BatchID: manifest.ID}, &report); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(report.Works) != 1 || report.Works[0].Outcome != "imported" || report.Works[0].ParentKey != "PA123" || report.Works[0].AttachmentKey != "AT456" {
		t.Fatalf("report = %+v", report)
	}
}

// acquire.report must not collapse every failure into not_found: a well-formed
// but missing batch is not_found, while a malformed batch ID is invalid_argument
// so clients can distinguish a missing resource from a bad request.
func TestRouterAcquireReportClassifiesErrors(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	cases := []struct {
		name    string
		batchID string
		want    string
	}{
		{name: "missing but valid id", batchID: "batch-00000000000000000000000000000000", want: "not_found"},
		{name: "latest with none present", batchID: "latest", want: "not_found"},
		{name: "malformed id", batchID: "not-a-batch", want: "invalid_argument"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpcErr := callMethod(t, router, "acquire.report", AcquireReportParams{BatchID: tc.batchID}, nil)
			if rpcErr == nil {
				t.Fatalf("expected %s error, got nil", tc.want)
			}
			if rpcErr.Code != tc.want {
				t.Fatalf("code = %q, want %q (message %q)", rpcErr.Code, tc.want, rpcErr.Message)
			}
		})
	}
}

func TestRouterWatchAddListAndRemove(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	input := watch.CreateInput{
		Query: "evidence synthesis", Filters: watch.Filters{YearFrom: 2020, OAOnly: true},
		Collection: "Reading", CadenceHours: 24, PerRunCap: 3,
	}
	var created watch.Watch
	if rpcErr := callMethod(t, router, "watch.add", input, &created); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if created.ID == 0 || created.Label != input.Query || created.PerRunCap != 3 {
		t.Fatalf("created watch = %+v", created)
	}
	var listed []watch.Watch
	if rpcErr := callMethod(t, router, "watch.list", struct{}{}, &listed); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("listed watches = %+v", listed)
	}
	var removed WatchRemoveResult
	if rpcErr := callMethod(t, router, "watch.remove", watch.IDInput{ID: created.ID}, &removed); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !removed.Removed || removed.ID != created.ID {
		t.Fatalf("remove result = %+v", removed)
	}
}

func TestRouterWatchDigestAcquireClassifiesMissingResources(t *testing.T) {
	system := testSystem(t)
	created, err := system.Watches.Create(context.Background(), watch.CreateInput{
		Kind: watch.KindDiscovery, Mode: watch.ModeAlert, Query: "digest", Collection: "Reading", CadenceHours: 24, PerRunCap: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := system.Watches.RecordDigest(context.Background(), created.ID, time.Now(), []watch.DigestEntry{{
		WorkKey: "10.1000/digest", Title: "Digest",
	}}); err != nil {
		t.Fatal(err)
	}
	router := Router(system)
	for _, tc := range []struct {
		name   string
		params map[string]any
		want   string
	}{
		{name: "watch", params: map[string]any{"id": created.ID + 1}, want: "not found"},
		{name: "key", params: map[string]any{"id": created.ID, "keys": []string{"missing"}}, want: `"missing" is not pending in watch`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpcErr := callMethod(t, router, "watch.digest_acquire", tc.params, nil)
			if rpcErr == nil || rpcErr.Code != "not_found" || !strings.Contains(rpcErr.Message, tc.want) {
				t.Fatalf("watch.digest_acquire error = %#v, want not_found containing %q", rpcErr, tc.want)
			}
		})
	}
}

func TestWatchFailureCarriesSafeRunnerDetail(t *testing.T) {
	_, rpcErr := watchFailure(errors.New("discovery search: discovery: invalid OpenAlex response: response exceeds configured limit"))
	if rpcErr == nil || rpcErr.Code != "internal" || rpcErr.Message != "watch execution failed" || rpcErr.Detail == nil {
		t.Fatalf("watchFailure() = %#v", rpcErr)
	}
	if rpcErr.Detail.ErrorClass != "watch_execution_failed" || rpcErr.Detail.ErrorHint != "OpenAlex response exceeds configured limit" {
		t.Fatalf("watch failure detail = %#v", rpcErr.Detail)
	}
}

func TestZotioFailureCarriesOnlySafeTaxonomyDetail(t *testing.T) {
	_, rpcErr := zotioFailure(errors.New("zotio stderr: unknown item field at https://zotero.example.test/users/42 /Users/reader/private.json"))
	if rpcErr == nil || rpcErr.Code != "internal" || rpcErr.Message != "operation failed" || rpcErr.Detail == nil {
		t.Fatalf("zotioFailure() = %#v", rpcErr)
	}
	if rpcErr.Detail.ErrorClass != "zotero_field_validation" || rpcErr.Detail.ErrorHint != "unknown item field" {
		t.Fatalf("zotio failure detail = %#v", rpcErr.Detail)
	}
	encoded, err := json.Marshal(rpcErr.Detail)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) == "" || string(encoded) == "null" || string(encoded) == "[]" {
		t.Fatalf("encoded detail = %s", encoded)
	}
	if strings.Contains(string(encoded), "zotero.example.test") || strings.Contains(string(encoded), "/Users/reader") {
		t.Fatalf("zotio failure leaked private detail: %s", encoded)
	}
}

func TestParseSinceRejectsNegativeLookbacks(t *testing.T) {
	now := time.Date(2026, time.July, 20, 12, 0, 0, 0, time.UTC)
	for _, value := range []string{"-1", "-1d", "-1h"} {
		t.Run(value, func(t *testing.T) {
			_, err := ParseSince(value, now)
			if err == nil {
				t.Fatalf("ParseSince(%q) succeeded", value)
			}
			if err.Error() != "since must be a non-negative duration (such as 24h or 7d) or RFC3339 timestamp" {
				t.Fatalf("ParseSince(%q) error = %q", value, err)
			}
		})
	}
}

// fakeDiscoverySource is a minimal discovery.Source double local to this
// package: discovery's own fakeSource is unexported and lives in a
// different package, so a handler-level test needs its own.
type fakeDiscoverySource struct {
	name  string
	works []discovery.DiscoveredWork
	err   error
}

func (f fakeDiscoverySource) Name() string { return f.name }

func (f fakeDiscoverySource) Search(context.Context, discovery.SearchParams) ([]discovery.DiscoveredWork, error) {
	return f.works, f.err
}

// The regression: the per-source log loop only ran on the partial-success
// branch, so a backend that failed on every request logged nothing at all —
// backwards from what an operator needs — and the top-level RPC error named
// only whichever backend errors.As found first inside the joined error,
// silently dropping the rest even though every backend failed.
func TestDiscoverySearchLogsAndNamesEveryBackendOnTotalFailure(t *testing.T) {
	system := testSystem(t)
	system.Discovery = discovery.NewMulti(
		fakeDiscoverySource{name: "openalex", err: errors.New("boom one")},
		fakeDiscoverySource{name: "semanticscholar", err: errors.New("boom two")},
	)
	router := Router(system)

	orig := log.Writer()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(orig) })

	rpcErr := callMethod(t, router, "discovery.search", map[string]any{"query": "anything"}, nil)
	if rpcErr == nil {
		t.Fatal("expected a hard error when every discovery backend fails")
	}
	output := logged.String()
	if !strings.Contains(output, "openalex") || !strings.Contains(output, "boom one") {
		t.Fatalf("total failure did not log the openalex backend: %s", output)
	}
	if !strings.Contains(output, "semanticscholar") || !strings.Contains(output, "boom two") {
		t.Fatalf("total failure did not log the semanticscholar backend: %s", output)
	}
	if !strings.Contains(rpcErr.Message, "openalex") || !strings.Contains(rpcErr.Message, "boom one") {
		t.Fatalf("top-level error dropped the openalex cause: %s", rpcErr.Message)
	}
	if !strings.Contains(rpcErr.Message, "semanticscholar") || !strings.Contains(rpcErr.Message, "boom two") {
		t.Fatalf("top-level error dropped the semanticscholar cause: %s", rpcErr.Message)
	}
}

// The partial-success branch already logged one line per failed backend
// before this fix; this pins that it still does, alongside a healthy
// sibling, and does not also log the healthy backend.
func TestDiscoverySearchLogsPerSourceOnPartialFailure(t *testing.T) {
	system := testSystem(t)
	system.Discovery = discovery.NewMulti(
		fakeDiscoverySource{name: "openalex", works: []discovery.DiscoveredWork{
			{Work: work.Work{Title: "a usable result", DOI: "10.1000/usable-result"}},
		}},
		fakeDiscoverySource{name: "semanticscholar", err: errors.New("boom semanticscholar")},
	)
	router := Router(system)

	orig := log.Writer()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(orig) })

	if rpcErr := callMethod(t, router, "discovery.search", map[string]any{"query": "a usable result"}, nil); rpcErr != nil {
		t.Fatalf("discovery.search returned a hard error despite a usable backend: %+v", rpcErr)
	}
	output := logged.String()
	if !strings.Contains(output, "semanticscholar") || !strings.Contains(output, "boom semanticscholar") {
		t.Fatalf("partial failure did not log the broken backend: %s", output)
	}
	if strings.Contains(output, "warning: discovery backend openalex") {
		t.Fatalf("partial failure logged the healthy backend as failed too: %s", output)
	}
}

// jobs.repair_awaiting_human is the ONLY way a consumer can move an orphaned
// parked job (jobs.retry refuses parked jobs; actions.open needs an open handoff
// action). It must stay orphan-only: a job that still has an open action is
// reported, never repaired, because the verb takes no action ids and so cannot
// have read what it would be closing.
func TestRepairAwaitingHumanIsOrphanOnly(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	ctx := context.Background()

	park := func(t *testing.T, requestID string) string {
		t.Helper()
		id, err := system.Jobs.CreateRequest(ctx, requestID, work.Work{DOI: "10.1000/" + requestID},
			"", "", job.Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1 << 20},
			nil, job.PrincipalCLI)
		if err != nil {
			t.Fatal(err)
		}
		for _, edge := range [][2]string{
			{job.StateQueued, job.StateResolving},
			{job.StateResolving, job.StateAwaitingHuman},
		} {
			if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}

	orphan := park(t, "repair_orphan")
	var result RepairResult
	if rpcErr := callMethod(t, router, "jobs.repair_awaiting_human", map[string]string{"job_id": orphan}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !result.Repaired || result.Outcome != "repaired" || result.State != job.StateResolving {
		t.Fatalf("orphan repair = %+v, want repaired to resolving", result)
	}
	row, err := system.Jobs.Get(ctx, orphan)
	if err != nil || row.State != job.StateResolving {
		t.Fatalf("orphan job = %+v, %v; want resolving", row, err)
	}
	events, err := system.Jobs.Events(ctx, orphan)
	if err != nil {
		t.Fatal(err)
	}
	var repairEvent map[string]any
	for _, event := range events {
		if event["kind"] == "job.transition" {
			detail, _ := event["detail"].(map[string]any)
			if detail["reason"] == "orphan_repair" {
				repairEvent = detail
				break
			}
		}
	}
	if repairEvent == nil {
		t.Fatalf("repair transition reason = orphan_repair, events = %#v", events)
	}

	withAction := park(t, "repair_with_action")
	if _, err := system.Jobs.OpenHumanAction(ctx, withAction, "openurl_handoff", "institutional handoff", job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	result = RepairResult{}
	if rpcErr := callMethod(t, router, "jobs.repair_awaiting_human", map[string]string{"job_id": withAction}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Repaired || result.Outcome != "has_open_actions" {
		t.Fatalf("repair with an open action = %+v, want has_open_actions and no repair", result)
	}
	if row, err := system.Jobs.Get(ctx, withAction); err != nil || row.State != job.StateAwaitingHuman {
		t.Fatalf("job with an open action was disturbed: %+v, %v", row, err)
	}

	// A job that is not parked at all is reported, not errored: a consumer
	// reconciling a cohort should not have to distinguish "already moved on"
	// from a genuine failure.
	result = RepairResult{}
	if rpcErr := callMethod(t, router, "jobs.repair_awaiting_human", map[string]string{"job_id": orphan}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Repaired || result.Outcome != "not_parked" {
		t.Fatalf("repair of an unparked job = %+v, want not_parked", result)
	}
}

// The _v2 list methods exist for one reason: `truncated` must be a proof. A page
// that exactly fills the limit with nothing behind it reports false.
func TestListV2ReportsTruncationAsAProof(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	ctx := context.Background()
	for i := range 3 {
		id, err := system.Jobs.CreateRequest(ctx, fmt.Sprintf("wr_page_%02d", i),
			work.Work{DOI: fmt.Sprintf("10.1000/page-%02d", i)}, "", "",
			job.Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1 << 20},
			nil, job.PrincipalCLI)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := system.Jobs.OpenHumanAction(ctx, id, "openurl_handoff", "handoff", job.Access(false, "")); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		limit         int
		wantJobs      int
		wantTruncated bool
	}{
		{limit: 2, wantJobs: 2, wantTruncated: true},
		{limit: 3, wantJobs: 3, wantTruncated: false},
		{limit: 4, wantJobs: 3, wantTruncated: false},
	} {
		var jobsPage JobsPage
		if rpcErr := callMethod(t, router, "jobs.list_v2", map[string]any{"limit": tc.limit}, &jobsPage); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if len(jobsPage.Jobs) != tc.wantJobs || jobsPage.Truncated != tc.wantTruncated {
			t.Fatalf("jobs.list_v2 limit %d = %d rows truncated %t, want %d/%t",
				tc.limit, len(jobsPage.Jobs), jobsPage.Truncated, tc.wantJobs, tc.wantTruncated)
		}
		var actionsPage ActionsPage
		if rpcErr := callMethod(t, router, "actions.list_v2", map[string]any{"limit": tc.limit}, &actionsPage); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if len(actionsPage.Actions) != tc.wantJobs || actionsPage.Truncated != tc.wantTruncated {
			t.Fatalf("actions.list_v2 limit %d = %d rows truncated %t, want %d/%t",
				tc.limit, len(actionsPage.Actions), actionsPage.Truncated, tc.wantJobs, tc.wantTruncated)
		}
	}
}

// The receipt exists for the states no bundle can describe. It must report a
// failure's typed reason and the tiers actually reached, and must not claim a
// bundle is available when none can be produced.
func TestReceiptDescribesAFailedAcquisition(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, "wr_receipt_fail", work.Work{DOI: "10.1000/receipt-fail"},
		"", "", job.Policy{AccessMode: "conservative", DesiredVersion: "any", FetchMaxBytes: 1 << 20},
		nil, job.PrincipalMCP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := system.Jobs.InsertCandidates(ctx, id, []job.Candidate{{
		JobID: id, Source: "unpaywall", URLRedacted: "https://oa.example/p.pdf", URLKey: "oa",
		Version: "published", AccessBasis: "open_access", ReuseLicense: "unknown", Rank: 0,
	}, {
		JobID: id, Source: "browser", URLRedacted: "https://publisher.example/p.pdf", URLKey: "inst",
		Version: "unknown", AccessBasis: "institutional", ReuseLicense: "unknown", Rank: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	// Only the open-access candidate was actually tried; the institutional one was
	// ranked and never reached, so the receipt must not claim that tier. The
	// attempt row is what makes it "tried": AttemptedTiers reads append-only
	// attempt evidence rather than candidate status, because an explicit retry
	// resets status and would otherwise erase the history.
	tried, _ := system.Jobs.NextPendingCandidate(ctx, id)
	if _, err := system.Jobs.StartAttempt(ctx, id, tried.ID, "fetch", "unpaywall"); err != nil {
		t.Fatal(err)
	}
	if err := system.Jobs.MarkCandidate(ctx, tried.ID, job.CandidateInvalid); err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{{job.StateQueued, job.StateResolving}, {job.StateResolving, job.StateFailed}} {
		opts := []job.TransitionOpt{}
		if edge[1] == job.StateFailed {
			opts = append(opts, job.WithTerminalReason(job.TerminalReasonCandidatesExhausted))
		}
		if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil, opts...); err != nil {
			t.Fatal(err)
		}
	}

	var receipt Receipt
	if rpcErr := callMethod(t, router, "jobs.receipt", map[string]string{"job_id": id}, &receipt); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if !receipt.Terminal || receipt.State != job.StateFailed {
		t.Fatalf("receipt state = %q terminal %t, want failed/true", receipt.State, receipt.Terminal)
	}
	if receipt.TerminalReason != string(job.TerminalReasonCandidatesExhausted) {
		t.Fatalf("receipt terminal reason = %q", receipt.TerminalReason)
	}
	if receipt.Principal != string(job.PrincipalMCP) {
		t.Fatalf("receipt principal = %q, want %q", receipt.Principal, job.PrincipalMCP)
	}
	if len(receipt.AttemptedTiers) != 1 || receipt.AttemptedTiers[0] != "open_access" {
		t.Fatalf("attempted tiers = %v, want only open_access — an untried candidate must not count", receipt.AttemptedTiers)
	}
	if receipt.BundleAvailable {
		t.Fatal("receipt claims a bundle is available for a failed acquisition")
	}
	if len(receipt.Components) != 0 {
		t.Fatalf("failed acquisition reported components: %+v", receipt.Components)
	}
}

// html_fulltext is refused on purpose: raw provider HTML is inherently active
// content and the artifact store assumes inert, validated files. A role string
// is not a sanitization design.
func TestAddComponentRefusesHTMLFullText(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	rpcErr := callMethod(t, router, "jobs.add_component", map[string]string{
		"job_id": "job_whatever", "path": "/tmp/x.html", "role": job.ComponentHTMLFullText,
	}, nil)
	if rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("add_component html_fulltext = %+v, want invalid_argument", rpcErr)
	}
}

type libraryLookupProvider struct {
	calls atomic.Int32
}

func (p *libraryLookupProvider) Name() string {
	return "test-library"
}

func (p *libraryLookupProvider) Lookup(_ context.Context, queries []ownership.Query) ([][]ownership.Claim, ownership.SourceHealth) {
	p.calls.Add(1)
	return make([][]ownership.Claim, len(queries)), ownership.SourceHealth{Name: p.Name(), Complete: true}
}

func TestLibraryLookupWorksRequiresActiveGenericAuthority(t *testing.T) {
	system := testSystem(t)
	system.Config.Library.Sources = []config.LibrarySource{{
		Name: "test-library", Kind: config.LibraryKindFile, Path: "/tmp/test-library.bib",
		Format: "bibtex", Claim: config.LibraryClaimPDFPresent,
	}}
	request := LibraryLookupWorksRequest{
		Works:               []ownership.Query{{}},
		ExpectedFingerprint: system.Config.LibraryFingerprint(),
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("matching fingerprint with enabled registry succeeds", func(t *testing.T) {
		provider := &libraryLookupProvider{}
		system.Holdings = ownership.NewRegistry(provider)

		data, rpcErr := libraryLookupWorks(context.Background(), raw, system)
		if rpcErr != nil {
			t.Fatalf("library lookup RPC error = %+v", rpcErr)
		}
		if provider.calls.Load() != 1 {
			t.Fatalf("provider lookup calls = %d, want 1", provider.calls.Load())
		}
		var result ownership.Result
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatalf("decode lookup result: %v", err)
		}
		if len(result.Works) != 1 || len(result.Sources) != 1 || !result.Sources[0].Complete {
			t.Fatalf("lookup result = %+v, want one complete source result", result)
		}
	})

	for _, tc := range []struct {
		name     string
		holdings *ownership.Registry
	}{
		{name: "empty registry", holdings: ownership.NewRegistry()},
		{name: "nil registry"},
	} {
		t.Run("matching fingerprint with "+tc.name+" fails", func(t *testing.T) {
			system.Holdings = tc.holdings

			data, rpcErr := libraryLookupWorks(context.Background(), raw, system)
			if rpcErr == nil || rpcErr.Code != "precondition_failed" {
				t.Fatalf("library lookup RPC error = %+v, want precondition_failed", rpcErr)
			}
			if data != nil {
				t.Fatalf("library lookup returned data on failed authority check: %s", data)
			}
		})
	}

	t.Run("mismatched fingerprint fails", func(t *testing.T) {
		provider := &libraryLookupProvider{}
		system.Holdings = ownership.NewRegistry(provider)
		mismatched := request
		mismatched.ExpectedFingerprint = "mismatched"
		mismatchedRaw, err := json.Marshal(mismatched)
		if err != nil {
			t.Fatal(err)
		}

		data, rpcErr := libraryLookupWorks(context.Background(), mismatchedRaw, system)
		if rpcErr == nil || rpcErr.Code != "precondition_failed" {
			t.Fatalf("library lookup RPC error = %+v, want precondition_failed", rpcErr)
		}
		if data != nil {
			t.Fatalf("library lookup returned data on fingerprint mismatch: %s", data)
		}
		if provider.calls.Load() != 0 {
			t.Fatalf("provider lookup calls = %d, want 0", provider.calls.Load())
		}
	})

	// An omitted field decodes to the empty string, which is exactly how this
	// binding was once lost: the field was deleted, every caller's value became
	// invisible, and no test noticed because none asserted the empty case.
	t.Run("empty fingerprint fails", func(t *testing.T) {
		provider := &libraryLookupProvider{}
		system.Holdings = ownership.NewRegistry(provider)
		omitted, err := json.Marshal(struct {
			Works []ownership.Query `json:"works"`
		}{Works: []ownership.Query{{}}})
		if err != nil {
			t.Fatal(err)
		}

		data, rpcErr := libraryLookupWorks(context.Background(), omitted, system)
		if rpcErr == nil || rpcErr.Code != "precondition_failed" {
			t.Fatalf("library lookup RPC error = %+v, want precondition_failed", rpcErr)
		}
		if data != nil {
			t.Fatalf("library lookup returned data without a fingerprint: %s", data)
		}
		if provider.calls.Load() != 0 {
			t.Fatalf("provider lookup calls = %d, want 0", provider.calls.Load())
		}
	})
}

func TestLibraryLookupWorksBounds(t *testing.T) {
	system := testSystem(t)
	system.Config.Library.Sources = []config.LibrarySource{{
		Name: "test-library", Kind: config.LibraryKindFile, Path: "/tmp/test-library.bib",
		Format: "bibtex", Claim: config.LibraryClaimPDFPresent,
	}}
	system.Holdings = ownership.NewRegistry(&libraryLookupProvider{})
	// The authority checks run first on purpose, so a bounds case must present a
	// matching fingerprint to reach the bounds check at all.
	for _, count := range []int{0, 51} {
		raw, err := json.Marshal(LibraryLookupWorksRequest{
			Works:               make([]ownership.Query, count),
			ExpectedFingerprint: system.Config.LibraryFingerprint(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, rpcErr := libraryLookupWorks(context.Background(), raw, system); rpcErr == nil || rpcErr.Code != "invalid_argument" {
			t.Fatalf("count %d: RPC error = %+v, want invalid_argument", count, rpcErr)
		}
	}
}

func seedAPIGrab(t *testing.T, system *bootstrap.System, name string) string {
	t.Helper()
	ctx := context.Background()
	svc := grab.New(system.Store, nil)
	g, err := svc.Allocate(ctx, "api-grab.example", "API grab "+name)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(system.Config.DataDir, "api-grabs", g.ID, "paper.pdf")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("%PDF-1.7 api grab fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkQuarantined(ctx, g.ID, path); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkParkedNoIdentifier(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

func seedAPIEligibleJob(t *testing.T, system *bootstrap.System, requestID string, w work.Work) string {
	t.Helper()
	ctx := context.Background()
	id, err := system.Jobs.CreateRequest(ctx, requestID, w, "", "",
		job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any", FetchMaxBytes: 1 << 20},
		nil, job.PrincipalUnknown)
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range [][2]string{
		{job.StateQueued, job.StateResolving},
		{job.StateResolving, job.StateAwaitingHuman},
	} {
		if err := system.Jobs.Transition(ctx, id, edge[0], edge[1], nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := system.Jobs.OpenHumanAction(ctx, id, "manual_download", "API grab candidate", job.Access(false, "")); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRouterGrabIdentifyCoversWireValidationAndSuccess(t *testing.T) {
	system := testSystem(t)
	grabID := seedAPIGrab(t, system, "identify")
	router := Router(system)

	var result GrabIdentifyResult
	if rpcErr := callMethod(t, router, "grabs.identify", map[string]any{
		"grab_id": grabID, "kind": "doi", "value": "10.1234/api-identify",
	}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Outcome != "job_created" || result.JobID == "" || result.GrabID != grabID {
		t.Fatalf("identify result = %+v, want the created job and grab", result)
	}
	row, err := grab.New(system.Store, nil).Get(context.Background(), grabID)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil || row.State != grab.StateJobCreated || row.JobID != result.JobID {
		t.Fatalf("identified grab = %+v, want job_created bound to %q", row, result.JobID)
	}

	if rpcErr := callMethod(t, router, "grabs.identify", map[string]any{
		"grab_id": grabID, "kind": "doi", "value": "10.1234/api-identify", "extra": true,
	}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("malformed identify = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr := callMethod(t, router, "grabs.identify", map[string]any{
		"grab_id": grabID, "kind": "doi",
	}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("missing identify value = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr := callMethod(t, router, "grabs.identify", map[string]any{
		"grab_id": "grab_missing_api", "kind": "doi", "value": "10.1234/api-missing",
	}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	} else if result.Outcome != "unknown_grab" || result.Detail == "" {
		t.Fatalf("missing grab result = %+v, want structured unknown_grab", result)
	}
}

func TestRouterGrabSuggestionsCoversWireValidationAndLimits(t *testing.T) {
	system := testSystem(t)
	system.App.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 1},
			Text:       pdf.TextReport{Excerpt: "API suggestion fixture"},
		}, nil
	}
	// 26 seeded against a limit of 25 is what proves truncation, so exactly one
	// row is dropped — and job ids are random, so WHICH one is dropped is too.
	// Requiring a named job to survive made this fail for a correct
	// implementation about one run in 26. Assert the payload contract against
	// whatever survives instead: every row must be one of the seeded jobs, with
	// the title, author, year, and DOI that job was seeded with.
	wantTitles := map[string]string{}
	for i := range 26 {
		id := seedAPIEligibleJob(t, system, fmt.Sprintf("wr_api_grab_suggest_%02d", i), work.Work{
			Title: fmt.Sprintf("API suggestion %02d", i), Authors: []string{"API Author"}, Year: 2026,
			DOI: fmt.Sprintf("10.1234/api-suggestion-%02d", i),
		})
		wantTitles[id] = fmt.Sprintf("API suggestion %02d", i)
	}
	grabID := seedAPIGrab(t, system, "suggest")
	router := Router(system)

	var result GrabSuggestResult
	if rpcErr := callMethod(t, router, "grabs.suggest", map[string]any{
		"grab_id": grabID, "limit": 25,
	}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Outcome != "ok" || len(result.Suggestions) != 25 || !result.Truncated {
		t.Fatalf("suggest result = %+v, want 25 rows and truncated=true", result)
	}
	seen := map[string]bool{}
	for _, row := range result.Suggestions {
		wantTitle, ok := wantTitles[row.JobID]
		if !ok {
			t.Fatalf("suggestion names job %q, which was never seeded: %+v", row.JobID, row)
		}
		if seen[row.JobID] {
			t.Fatalf("suggestion repeats job %q", row.JobID)
		}
		seen[row.JobID] = true
		if row.Title != wantTitle {
			t.Fatalf("suggestion for %q = title %q, want %q", row.JobID, row.Title, wantTitle)
		}
		wantDOI := "10.1234/api-suggestion-" + strings.TrimPrefix(wantTitle, "API suggestion ")
		if row.DOI != wantDOI || row.Year != 2026 || len(row.Authors) != 1 || row.Authors[0] != "API Author" {
			t.Fatalf("suggestion for %q = %+v, want DOI %q with the seeded author and year", row.JobID, row, wantDOI)
		}
	}
	if rpcErr := callMethod(t, router, "grabs.suggest", map[string]any{
		"grab_id": grabID, "limit": 999,
	}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(result.Suggestions) != 25 || !result.Truncated {
		t.Fatalf("oversized suggest limit = %d rows truncated=%v, want 25 true", len(result.Suggestions), result.Truncated)
	}
	if rpcErr := callMethod(t, router, "grabs.suggest", map[string]any{
		"grab_id": grabID, "limit": "bad",
	}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("malformed suggest = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr := callMethod(t, router, "grabs.suggest", map[string]any{}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("missing suggest grab_id = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr := callMethod(t, router, "grabs.suggest", map[string]any{
		"grab_id": "grab_missing_api", "limit": 1,
	}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	} else if result.Outcome != "unknown_grab" || result.Detail == "" {
		t.Fatalf("missing suggestion grab = %+v, want structured unknown_grab", result)
	}
}

func TestRouterGrabConfirmBindsChosenJobAndRefusesStaleCandidate(t *testing.T) {
	system := testSystem(t)
	system.App.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidationReport{
			Payload:    pdf.PayloadReport{OK: true},
			Structural: pdf.StructuralReport{Valid: true, Pages: 1},
		}, nil
	}
	jobID := seedAPIEligibleJob(t, system, "wr_api_grab_confirm", work.Work{
		Title: "Chosen API paper", DOI: "10.1234/api-confirm",
	})
	grabID := seedAPIGrab(t, system, "confirm")
	router := Router(system)
	params := map[string]any{"grab_id": grabID, "job_id": jobID}

	var result GrabConfirmResult
	if rpcErr := callMethod(t, router, "grabs.confirm", params, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Outcome != "job_created" || result.GrabID != grabID || result.JobID != jobID {
		t.Fatalf("confirm result = %+v, want the chosen job", result)
	}
	row, err := grab.New(system.Store, nil).Get(context.Background(), grabID)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil || row.State != grab.StateJobCreated || row.JobID != jobID {
		t.Fatalf("confirmed grab = %+v, want job_created bound to %q", row, jobID)
	}

	if rpcErr := callMethod(t, router, "grabs.confirm", params, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.Outcome != "wrong_state" || result.Detail == "" {
		t.Fatalf("stale confirm result = %+v, want structured wrong_state refusal", result)
	}
	row, err = grab.New(system.Store, nil).Get(context.Background(), grabID)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil || row.JobID != jobID {
		t.Fatalf("stale confirm rebound grab = %+v, want original job %q", row, jobID)
	}

	if rpcErr := callMethod(t, router, "grabs.confirm", map[string]any{
		"grab_id": grabID, "job_id": jobID, "extra": true,
	}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("malformed confirm = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr := callMethod(t, router, "grabs.confirm", map[string]any{
		"grab_id": grabID,
	}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("missing confirm job_id = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr := callMethod(t, router, "grabs.confirm", map[string]any{
		"grab_id": "grab_missing_api", "job_id": jobID,
	}, &result); rpcErr != nil {
		t.Fatal(rpcErr)
	} else if result.Outcome != "unknown_grab" || result.Detail == "" {
		t.Fatalf("missing confirm grab = %+v, want structured unknown_grab", result)
	}
}

func TestRouterGrabBindsUsesAgentJSONEnvelopeAndClampsLimit(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	jobID := seedAPIEligibleJob(t, system, "wr_api_grab_binds", work.Work{Title: "Bind audit job"})
	provenance := `{"method":"candidate_auto_bind","rule":"api-test-rule","winner":"` + jobID + `","candidates_considered":1}`
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for i := range 201 {
		grabID := fmt.Sprintf("grab_api_bind_%03d", i)
		if _, err := system.Store.DB().ExecContext(ctx, `
			INSERT INTO pdf_grabs
				(id, url_host, title, state, quarantine_path, job_id, outcome, detail,
				 notified_at, created_at, updated_at, effect_request_id, bind_provenance)
			VALUES (?, ?, ?, 'job_created', '', ?, 'job_created', '', NULL, ?, ?, '', ?)`,
			grabID, "api-bind.example", grabID, jobID, now, now, provenance); err != nil {
			t.Fatal(err)
		}
	}
	router := Router(system)
	var page struct {
		Binds     []GrabBindRow `json:"binds"`
		Truncated bool          `json:"truncated"`
	}
	if rpcErr := callMethod(t, router, "grabs.binds", map[string]any{"limit": 0}, &page); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(page.Binds) != 50 || !page.Truncated {
		t.Fatalf("default binds page = %d rows truncated=%v, want 50 true", len(page.Binds), page.Truncated)
	}
	if page.Binds[0].JobID != jobID || page.Binds[0].Provenance.Method != "candidate_auto_bind" {
		t.Fatalf("bind row = %+v, want job and provenance", page.Binds[0])
	}
	if rpcErr := callMethod(t, router, "grabs.binds", map[string]any{"limit": 200}, &page); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(page.Binds) != 200 || !page.Truncated {
		t.Fatalf("boundary binds page = %d rows truncated=%v, want 200 true", len(page.Binds), page.Truncated)
	}
	if rpcErr := callMethod(t, router, "grabs.binds", map[string]any{"limit": 999}, &page); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(page.Binds) != 200 || !page.Truncated {
		t.Fatalf("oversized binds page = %d rows truncated=%v, want 200 true", len(page.Binds), page.Truncated)
	}
	if rpcErr := callMethod(t, router, "grabs.binds", map[string]any{"limit": "bad"}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("malformed binds = %#v, want invalid_argument", rpcErr)
	}
	if rpcErr := callMethod(t, router, "grabs.binds", map[string]any{}, &page); rpcErr != nil {
		t.Fatalf("empty binds params = %v, want valid default page", rpcErr)
	}
	system.Browser = nil
	if rpcErr := callMethod(t, router, "grabs.binds", map[string]any{"limit": 1}, &page); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if page.Binds == nil || len(page.Binds) != 0 || page.Truncated {
		t.Fatalf("unavailable binds page = %+v, want an empty non-truncated envelope", page)
	}
}
