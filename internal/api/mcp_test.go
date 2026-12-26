// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"papio/internal/batch"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/protocol"
)

func callAsMCP(t *testing.T, router ipc.Router, method string, params, result any) *ipc.RPCError {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return callMethod(t, router, MethodMCPCall, MCPCallParams{Method: method, Params: raw}, result)
}

func TestMCPCallRecordsThePrincipalAndKeepsAgentRefusals(t *testing.T) {
	system := testSystem(t)
	router := RouterWithShutdown(system, func() { t.Error("an MCP call stopped the daemon") })
	submit := func(doi string) map[string]any {
		return map[string]any{"request": protocol.WorkRequest{
			SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "wr_" + strings.NewReplacer("/", "_", ".", "_").Replace(doi),
			Identifiers: &protocol.Identifiers{DOI: doi},
		}}
	}
	for _, tc := range []struct {
		doi  string
		want job.Principal
		call func(*testing.T, ipc.Router, string, any, any) *ipc.RPCError
	}{
		{"10.1000/by-agent", job.PrincipalMCP, callAsMCP},
		{"10.1000/by-cli", job.PrincipalCLI, callMethod},
	} {
		var submitted SubmitV2Result
		if rpcErr := tc.call(t, router, "acquire.submit_v2", submit(tc.doi), &submitted); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		got, err := system.Jobs.Principal(context.Background(), submitted.JobID)
		if err != nil || got != tc.want {
			t.Fatalf("%s principal = %q, %v; want %q", tc.doi, got, err, tc.want)
		}
	}

	if rpcErr := callAsMCP(t, router, "budget.acknowledge_closure_v1", AcknowledgeClosureParams{Source: "openalex"}, nil); rpcErr == nil || rpcErr.Code != "permission_denied" {
		t.Fatalf("agent acknowledged a closure: %v", rpcErr)
	}
	for _, method := range []string{"daemon.shutdown", MethodMCPCall, "no.such_method"} {
		if rpcErr := callAsMCP(t, router, method, struct{}{}, nil); rpcErr == nil || rpcErr.Code != "unknown_method" {
			t.Errorf("mcp.call_v1 %s = %v, want unknown_method", method, rpcErr)
		}
	}
}

func TestEventsAfterCursorIgnoresMalformedHistory(t *testing.T) {
	system := testSystem(t)
	result, err := system.Store.DB().Exec(`INSERT INTO events(at, kind, detail_json) VALUES ('2026-07-15T12:00:00Z', 'job.created', '{')`)
	if err != nil {
		t.Fatal(err)
	}
	want, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	var cursor EventCursor
	if rpcErr := callMethod(t, Router(system), "events.cursor_v1", struct{}{}, &cursor); rpcErr != nil || cursor.Seq != want {
		t.Fatalf("cursor = %+v, %v; want seq %d", cursor, rpcErr, want)
	}
}

// TestEventsAfterStaysInsideTheTransportCap walks events whose stored details
// pass the 1 MiB result cap together, and one that passes it alone. Every event
// must still arrive once: a page that failed would hold the cursor there.
func TestEventsAfterStaysInsideTheTransportCap(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	insert := func(kind, detail string) {
		t.Helper()
		if _, err := system.Store.DB().ExecContext(ctx, `INSERT INTO events(at, kind, detail_json) VALUES (?, ?, ?)`, "2026-07-15T12:00:00Z", kind, detail); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 6 {
		insert(fmt.Sprintf("big.%d", i), `{"text":"`+strings.Repeat("x", 300<<10)+`"}`)
	}
	insert("huge", `{"text":"`+strings.Repeat("x", ipc.MaxResultBytes)+`"}`)
	insert("case", `{"doi":"a","DOI":"b"}`)

	router := Router(system)
	var kinds []string
	var last EventRow
	details := map[string]string{}
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("feed never settled")
		}
		raw, err := json.Marshal(EventsAfterParams{AfterSeq: last.Seq, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		data, rpcErr := router.Handle(ctx, ipc.Request{Method: "events.after_v1", Params: raw})
		if rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if len(data) > ipc.MaxResultBytes-1024 {
			t.Fatalf("page is %d bytes, over the transport cap", len(data))
		}
		var page EventsAfterPage
		if err := ipc.DecodeResult(data, &page); err != nil {
			t.Fatal(err)
		}
		for _, event := range page.Events {
			kinds = append(kinds, event.Kind)
			details[event.Kind] = event.DetailJSON
			last = event
		}
		if !page.Truncated {
			break
		}
	}
	if got, want := strings.Join(kinds, " "), "big.0 big.1 big.2 big.3 big.4 big.5 huge case"; got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	if !strings.Contains(details["huge"], `"omitted":"too_large"`) || details["case"] != `{"doi":"a","DOI":"b"}` {
		t.Fatalf("huge detail = %.80s, case detail = %s", details["huge"], details["case"])
	}
}

func TestExportsRecentStaysInsideTheTransportCap(t *testing.T) {
	system := testSystem(t)
	for i := range 5 {
		if _, err := system.Store.DB().ExecContext(context.Background(),
			`INSERT INTO exports(job_id, kind, idempotency_key, result_json, created_at) VALUES (?, 'zotio_plan', ?, ?, ?)`,
			"job_x", fmt.Sprintf("plan-%d", i), `{"text":"`+strings.Repeat("x", 300<<10)+`"}`, "2026-07-15T12:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	var page ExportsPage
	if rpcErr := callMethod(t, Router(system), "exports.recent_v1", ExportsRecentParams{Kind: "zotio_plan"}, &page); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(page.Exports) != 3 || !page.Truncated || page.Exports[0].IdempotencyKey != "plan-4" {
		t.Fatalf("page has %d rows, truncated %v; want the newest 3 of 5, truncated", len(page.Exports), page.Truncated)
	}
	if rpcErr := callMethod(t, Router(system), "exports.recent_v1", ExportsRecentParams{Kind: "bogus"}, nil); rpcErr == nil || rpcErr.Code != "invalid_argument" {
		t.Fatalf("unknown kind = %v, want invalid_argument", rpcErr)
	}
}

// A row that exactly fills the byte budget must not produce an empty page: the
// cursor would never move past it.
func TestEventsAfterAdvancesPastARowAtTheByteLimit(t *testing.T) {
	system := testSystem(t)
	row := EventRow{Seq: 1, At: "2026-07-15T12:00:00Z", Kind: "edge", DetailJSON: "x"}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	row.DetailJSON = strings.Repeat("x", maxReadPageBytes-len(data)+1)
	if _, err := system.Store.DB().ExecContext(context.Background(), `INSERT INTO events(seq, at, kind, detail_json) VALUES (?, ?, ?, ?)`,
		row.Seq, row.At, row.Kind, row.DetailJSON); err != nil {
		t.Fatal(err)
	}
	var page EventsAfterPage
	if rpcErr := callMethod(t, Router(system), "events.after_v1", EventsAfterParams{Limit: 10}, &page); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(page.Events) != 1 || page.Events[0].Seq != 1 {
		t.Fatalf("page = %d events, truncated %v; want the row", len(page.Events), page.Truncated)
	}
}

func TestAuthorHeavyBatchReportFitsTheTransportCap(t *testing.T) {
	authors := make([]string, 3000)
	for i := range authors {
		authors[i] = fmt.Sprintf("Collaboration Member %04d", i)
	}
	report := &batch.Report{BatchID: "batch-deadbeef"}
	for i := range 50 {
		report.Works = append(report.Works, batch.ReportWork{JobID: fmt.Sprintf("job_%d", i), Outcome: batch.OutcomeAcquired, Work: protocol.WorkRequest{Authors: authors}})
	}
	data, rpcErr := marshalReport(report)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var got batch.Report
	if err := ipc.DecodeResult(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(data) > ipc.MaxResultBytes || len(got.Works) != 50 || got.Works[49].JobID != "job_49" {
		t.Fatalf("report is %d bytes with %d works", len(data), len(got.Works))
	}
	if kept := got.Works[0].Work.Authors; len(kept) != reportAuthorsKept+1 || kept[reportAuthorsKept] != "others" {
		t.Fatalf("authors = %v", kept)
	}
}
