// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/app"
	"papio/internal/batch"
	"papio/internal/bootstrap"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store/storetest"
	"papio/internal/work"
	"papio/internal/zotio"
)

// connectTo is a Connector whose every connection sends through call.
func connectTo(call Caller) Connector {
	return func() (Connection, error) { return Connection{Call: call}, nil }
}

// emptyFactory registers the facade tools without a real command tree, so
// surface assertions do not need the cli package (which would import-cycle).
func emptyFactory(_, _ io.Writer) *cobra.Command {
	return &cobra.Command{Use: "papio"}
}

func TestServerExposesExactToolSurface(t *testing.T) {
	c := newTestClient(t, nil, toolDependencies{now: time.Now, wait: waitForPoll}, emptyFactory)
	res, err := c.ListTools(context.Background(), mcplib.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	want := []string{"papio_acquire_batch", "papio_batch_wait", "papio_changes", "papio_command_run", "papio_command_search"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func TestAcquireBatchCreatesReportableCLICompatibleManifest(t *testing.T) {
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })

	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	fake := &fakeRPC{handler: func(method string, params json.RawMessage) (any, error) {
		switch method {
		case "zotio.lookup_works":
			return zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
				{Status: zotio.OwnershipNotOwned},
				{Status: zotio.OwnershipOwnedWithPDF},
				{Status: zotio.OwnershipOwnedMissingPDF, ItemKey: "EXIST001"},
			}}, nil
		case "acquire.submit_batch_v1":
			var input struct {
				Request    protocol.WorkRequest `json:"request"`
				AutoImport *bool                `json:"auto_import"`
				Force      bool                 `json:"force"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return nil, err
			}
			if input.AutoImport == nil || !*input.AutoImport {
				return nil, fmt.Errorf("auto_import was not defaulted to true")
			}
			result, err := system.App.SubmitWithOptionsAs(context.Background(), job.PrincipalMCP, input.Request,
				app.SubmitOptions{AutoImport: input.AutoImport, Force: input.Force})
			if err != nil {
				return nil, err
			}
			return struct {
				JobID    string `json:"job_id"`
				Existing bool   `json:"existing"`
			}{JobID: result.JobID, Existing: result.Existing}, nil
		case "jobs.get":
			var input struct {
				JobID string `json:"job_id"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return nil, err
			}
			row, err := system.Jobs.Get(context.Background(), input.JobID)
			if err != nil {
				return nil, err
			}
			return struct {
				Job *job.Row `json:"job"`
			}{Job: row}, nil
		default:
			return nil, fmt.Errorf("unexpected method %q", method)
		}
	}}
	c := newTestClient(t, system, toolDependencies{
		connect: connectTo(fake.Call),
		now:     func() time.Time { return now },
		wait:    waitForPoll,
	}, nil)

	var output batch.SubmitOutput
	callToolJSON(t, c, "papio_acquire_batch", map[string]any{
		"works": []any{
			map[string]any{"doi": "10.1000/new", "title": "New"},
			map[string]any{"work": map[string]any{"doi": "10.1000/owned", "title": "Owned"}},
			map[string]any{"work": map[string]any{"arxiv": "arXiv:2601.12345v2", "title": "Existing"}},
		},
		"collection": "Reading",
		"label":      "weekly",
		"tags":       []any{"papio", "Smith, J."},
	}, &output)
	if len(output.Submitted) != 2 || len(output.SkippedOwned) != 1 || len(output.ExistingItem) != 1 {
		t.Fatalf("batch routing = %+v", output)
	}
	if output.ExistingItem[0].ZotioItemKey != "EXIST001" || output.ExistingItem[0].Collection != "Reading" {
		t.Fatalf("existing-item routing = %+v", output.ExistingItem)
	}

	requests := make([]protocol.WorkRequest, 3)
	for i, raw := range []json.RawMessage{
		json.RawMessage(`{"doi":"10.1000/new","title":"New"}`),
		json.RawMessage(`{"work":{"doi":"10.1000/owned","title":"Owned"}}`),
		json.RawMessage(`{"work":{"arxiv":"arXiv:2601.12345v2","title":"Existing"}}`),
	} {
		requests[i], err = batch.ParseWork(raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	wantManifest := batch.NewManifest(requests, "weekly", "Reading", now)
	if output.BatchID != wantManifest.ID {
		t.Fatalf("batch ID = %q, want %q", output.BatchID, wantManifest.ID)
	}
	for _, submitted := range output.Submitted {
		if submitted.RequestID != batch.RequestID(wantManifest.ID, requests[0]) && submitted.RequestID != batch.RequestID(wantManifest.ID, requests[2]) {
			t.Fatalf("submitted request ID %q is not CLI-compatible", submitted.RequestID)
		}
	}
	manifest, err := batch.Load(cfg.DataDir, output.BatchID)
	if err != nil {
		t.Fatal(err)
	}
	if got := manifest.Works[0].Work.Tags; len(got) != 2 || got[1] != "Smith, J." {
		t.Fatalf("manifest tags = %q, want the tool's tags", got)
	}
	if manifest.Label != "weekly" || manifest.Collection != "Reading" ||
		manifest.Works[0].Status != "submitted" || manifest.Works[1].Status != "skipped_owned" || manifest.Works[2].Status != "existing_item_attached" {
		t.Fatalf("manifest = %+v", manifest)
	}

	// The persisted manifest is joinable into a live report (the same path the
	// batch report command and papio_batch_wait use).
	report, err := api.BatchReport(context.Background(), system, output.BatchID)
	if err != nil {
		t.Fatal(err)
	}
	if report.BatchID != output.BatchID || report.Summary.Total != 3 {
		t.Fatalf("batch report = %+v", report)
	}

	// The same ownership replies must still line up after two unreadable rows.
	mixed := callTool(t, c, "papio_acquire_batch", map[string]any{
		"works": []any{"1234567890", "10.1000/newer", "not an identifier", "PMID:1234567890", "arXiv:2601.12345v3"},
	})
	var partial batch.SubmitOutput
	first, ok := mixed.Content[0].(mcplib.TextContent)
	if !ok || !mixed.IsError || json.Unmarshal([]byte(first.Text), &partial) != nil || len(partial.Submitted) != 2 || partial.Failed != 2 {
		t.Fatalf("mixed identifier result = %+v", mixed)
	}
	if len(partial.LineErrors) != 2 || partial.LineErrors[0].Line != 1 || partial.LineErrors[1].Line != 3 ||
		len(partial.SkippedOwned) != 1 || partial.SkippedOwned[0].Identifiers.PMID != "1234567890" ||
		len(partial.ExistingItem) != 1 || partial.ExistingItem[0].Identifiers.ArXiv != "2601.12345v3" {
		t.Fatalf("misaligned identifier result = %+v", partial)
	}
	report, err = api.BatchReport(context.Background(), system, partial.BatchID)
	if err != nil || len(report.Works) != 5 || report.Works[0].FailureClass != "invalid_identifier" ||
		report.Works[1].JobID != partial.Submitted[0].JobID || report.Works[2].FailureClass != "invalid_identifier" ||
		report.Works[3].Outcome != batch.OutcomeSkippedOwned || report.Works[4].JobID != partial.Submitted[1].JobID {
		t.Fatalf("mixed report = %+v, %v", report, err)
	}

	if res := callTool(t, c, "papio_acquire_batch", map[string]any{"works": []any{map[string]any{"doi": "10.1000/x"}}, "tags": []any{"papio:x"}}); !res.IsError {
		t.Fatal("papio_acquire_batch accepted a reserved tag")
	}
	before := len(fake.calls)
	for _, works := range []any{
		make([]any, 51),
		"1234567890\n" + strings.Repeat("10.1000/item\n", 50),
		"1234567890\nbad\n",
		[]any{"10.1000/valid", map[string]any{"doi": "10.1000/typo", "titel": "Typo"}},
		[]any{"10.1000/one", "https://doi.org/10.1000/ONE"},
	} {
		res := callTool(t, c, "papio_acquire_batch", map[string]any{"works": works})
		if !res.IsError || len(fake.calls) != before {
			t.Fatalf("invalid batch reached the daemon or succeeded: %+v", res)
		}
	}
}

// TestAcquireBatchKeepsOutputWhenSubmitPartiallyFails pins the agent-facing
// half of the partial-failure contract: batch.Submit returns (output,
// firstErr) when jobs were created but a later per-work read failed, and the
// tool must surface the batch id and the created jobs alongside the error —
// not an error alone that leaves the caller unable to wait on the work.
// Deleting the output-preserving branch from handleAcquireBatch (returning
// only the error text) fails this test.
func TestAcquireBatchKeepsOutputWhenSubmitPartiallyFails(t *testing.T) {
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })

	now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	fake := &fakeRPC{handler: func(method string, params json.RawMessage) (any, error) {
		switch method {
		case "zotio.lookup_works":
			return zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
				{Status: zotio.OwnershipNotOwned},
				{Status: zotio.OwnershipNotOwned},
			}}, nil
		case "acquire.submit_batch_v1":
			var input struct {
				Request protocol.WorkRequest `json:"request"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return nil, err
			}
			result, err := system.App.SubmitWithOptionsAs(context.Background(), job.PrincipalMCP, input.Request,
				app.SubmitOptions{})
			if err != nil {
				return nil, err
			}
			return struct {
				JobID    string `json:"job_id"`
				Existing bool   `json:"existing"`
			}{JobID: result.JobID, Existing: result.Existing}, nil
		case "jobs.get":
			// One work's state read fails after its job was created, the
			// exact shape batch.Submit reports as (output, firstErr).
			var input struct {
				JobID string `json:"job_id"`
			}
			if err := json.Unmarshal(params, &input); err != nil {
				return nil, err
			}
			row, err := system.Jobs.Get(context.Background(), input.JobID)
			if err != nil {
				return nil, err
			}
			if row.Work.DOI == "10.1000/partial-state" {
				return nil, fmt.Errorf("injected: state read failed for %s", input.JobID)
			}
			return struct {
				Job *job.Row `json:"job"`
			}{Job: row}, nil
		default:
			return nil, fmt.Errorf("unexpected method %q", method)
		}
	}}
	c := newTestClient(t, system, toolDependencies{
		connect: connectTo(fake.Call),
		now:     func() time.Time { return now },
		wait:    waitForPoll,
	}, nil)

	res := callTool(t, c, "papio_acquire_batch", map[string]any{
		"works": []any{
			map[string]any{"doi": "10.1000/partial-ok", "title": "Partial OK"},
			map[string]any{"doi": "10.1000/partial-state", "title": "Partial state"},
		},
		"label": "partial",
	})
	if !res.IsError {
		t.Fatalf("partial failure should report an error: %+v", res)
	}
	text := resultText(res)
	var output batch.SubmitOutput
	if err := json.Unmarshal([]byte(strings.SplitN(text, "\n", 2)[0]), &output); err != nil {
		// The batch id must be recoverable from the payload itself: the
		// error text alone names the work, not the batch.
		t.Fatalf("partial-failure result carries no batch payload: %q (%v)", text, err)
	}
	if output.BatchID == "" {
		t.Fatalf("partial-failure result has no batch id: %q", text)
	}
	if len(output.Submitted) != 2 {
		t.Fatalf("partial-failure result lost submissions: %+v", output)
	}
	ids := map[string]bool{}
	for _, submitted := range output.Submitted {
		if submitted.JobID == "" {
			t.Fatalf("partial-failure result names a jobless submission: %+v", output.Submitted)
		}
		ids[submitted.JobID] = true
	}
	if len(ids) != 2 {
		t.Fatalf("partial-failure result lost a job id: %+v", output.Submitted)
	}
	if !strings.Contains(text, output.BatchID) {
		t.Fatalf("partial-failure error text %q does not name batch %q", text, output.BatchID)
	}
}

func TestBatchWaitToolSettlesAndTimesOut(t *testing.T) {
	t.Run("settles", func(t *testing.T) {
		now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
		reports := []batch.Report{
			{BatchID: "batch-deadbeef", Summary: batch.ReportSummary{Outcomes: map[string]int{"in_progress": 1}}, Works: []batch.ReportWork{{Outcome: "in_progress", Reason: job.StateFetching}}},
			{BatchID: "batch-deadbeef", Summary: batch.ReportSummary{Outcomes: map[string]int{"browser_fetched_then_imported": 1}}, Works: []batch.ReportWork{{Outcome: "browser_fetched_then_imported"}}},
		}
		index := 0
		fake := &fakeRPC{handler: func(method string, params json.RawMessage) (any, error) {
			if method != "acquire.report" {
				t.Fatalf("unexpected method %q", method)
			}
			requireJSONEqual(t, params, map[string]string{"batch_id": "latest"})
			report := reports[index]
			if index < len(reports)-1 {
				index++
			}
			return report, nil
		}}
		clock := now
		c := newTestClient(t, nil, toolDependencies{
			connect: connectTo(fake.Call),
			now:     func() time.Time { return clock },
			wait: func(_ context.Context, duration time.Duration) error {
				clock = clock.Add(duration)
				return nil
			},
		}, nil)

		var output BatchWaitOutput
		callToolJSON(t, c, "papio_batch_wait", map[string]any{"batch_id": "latest", "timeout_seconds": 10, "poll_seconds": 2}, &output)
		if !output.Settled || output.Report == nil || output.Report.Works[0].Outcome != "browser_fetched_then_imported" {
			t.Fatalf("wait output = %+v", output)
		}
		if clock.Sub(now) != 2*time.Second || len(fake.calls) != 2 {
			t.Fatalf("clock = %s calls = %+v", clock, fake.calls)
		}
	})

	t.Run("times out", func(t *testing.T) {
		now := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
		fake := &fakeRPC{handler: func(method string, params json.RawMessage) (any, error) {
			if method != "acquire.report" {
				t.Fatalf("unexpected method %q", method)
			}
			requireJSONEqual(t, params, map[string]string{"batch_id": "batch-deadbeef"})
			return batch.Report{BatchID: "batch-deadbeef", Summary: batch.ReportSummary{Outcomes: map[string]int{"in_progress": 1}}, Works: []batch.ReportWork{{Outcome: "in_progress", Reason: job.StateFetching}}}, nil
		}}
		clock := now
		c := newTestClient(t, nil, toolDependencies{
			connect: connectTo(fake.Call),
			now:     func() time.Time { return clock },
			wait: func(_ context.Context, duration time.Duration) error {
				clock = clock.Add(duration)
				return nil
			},
		}, nil)

		var output BatchWaitOutput
		callToolJSON(t, c, "papio_batch_wait", map[string]any{"batch_id": "batch-deadbeef", "timeout_seconds": 1, "poll_seconds": 1}, &output)
		if output.Settled || output.Report == nil || output.Report.Works[0].Outcome != "in_progress" {
			t.Fatalf("wait output = %+v", output)
		}
		if len(fake.calls) != 2 {
			t.Fatalf("RPC calls = %+v", fake.calls)
		}
	})

	// JSON numbers arrive as float64; a fractional value must be refused, not
	// truncated to a shorter wait (1.9 -> 1) or to zero, which silently means
	// the default.
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "fractional timeout", args: map[string]any{"timeout_seconds": 1.9}, want: "timeout_seconds must be a whole number of seconds"},
		{name: "fractional poll", args: map[string]any{"poll_seconds": 0.5}, want: "poll_seconds must be a whole number of seconds"},
		{name: "non-number timeout", args: map[string]any{"timeout_seconds": "10"}, want: "timeout_seconds must be a whole number of seconds"},
		{name: "huge timeout", args: map[string]any{"timeout_seconds": 1e300}, want: "timeout_seconds must be a whole number of seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeRPC{handler: func(method string, _ json.RawMessage) (any, error) {
				t.Fatalf("invalid wait reached the daemon with %q", method)
				return nil, nil
			}}
			c := newTestClient(t, nil, toolDependencies{connect: connectTo(fake.Call), now: time.Now, wait: waitForPoll}, nil)
			tc.args["batch_id"] = "batch-deadbeef"
			res := callTool(t, c, "papio_batch_wait", tc.args)
			if !res.IsError || !strings.Contains(resultText(res), tc.want) {
				t.Fatalf("result = error=%v %q, want error %q", res.IsError, resultText(res), tc.want)
			}
		})
	}
}

// TestBatchWaitBoundsStalledReport pins timeout_seconds as a bound on the
// whole operation rather than on the gaps between polls: acquire.report runs
// under a context carrying the deadline, so an unresponsive daemon or socket
// cannot hold this read-only wait — or the MCP request goroutine serving it —
// past the requested timeout. The stalled caller fails the test through its
// own fallback if it is ever handed a context with no bound.
func TestBatchWaitBoundsStalledReport(t *testing.T) {
	const unbounded = 30 * time.Second
	unsettled := batch.Report{
		BatchID: "batch-deadbeef",
		Summary: batch.ReportSummary{Outcomes: map[string]int{"in_progress": 1}},
		Works:   []batch.ReportWork{{Outcome: "in_progress", Reason: job.StateFetching}},
	}
	// The clock is frozen and the sleep is instant, so the polling deadline
	// can never come due on its own; whatever bounds this wait must come from
	// the context handed to the stalled report call.
	frozen := time.Date(2026, time.July, 15, 12, 0, 0, 0, time.UTC)
	deps := func(caller callerFunc) toolDependencies {
		return toolDependencies{
			connect: connectTo(Caller(caller)),
			now:     func() time.Time { return frozen },
			wait:    func(context.Context, time.Duration) error { return nil },
		}
	}
	stall := func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(unbounded):
			return errors.New("acquire.report ran unbounded: its context carried no deadline")
		}
	}
	// reportThenStall answers the first answered calls with an unsettled
	// report, then blocks like a daemon that never replies.
	reportThenStall := func(t *testing.T, answered int, calls *atomic.Int32) callerFunc {
		return callerFunc(func(ctx context.Context, method string, _ any, result any) error {
			if method != "acquire.report" {
				t.Errorf("unexpected method %q", method)
			}
			if int(calls.Add(1)) > answered {
				return stall(ctx)
			}
			report, ok := result.(*batch.Report)
			if !ok {
				t.Errorf("result = %T, want *batch.Report", result)
				return nil
			}
			*report = unsettled
			return nil
		})
	}

	t.Run("timeout returns the latest report", func(t *testing.T) {
		var calls atomic.Int32
		c := newTestClient(t, nil, deps(reportThenStall(t, 1, &calls)), nil)

		var output BatchWaitOutput
		start := time.Now()
		callToolJSON(t, c, "papio_batch_wait", map[string]any{"batch_id": "batch-deadbeef", "timeout_seconds": 1, "poll_seconds": 1}, &output)
		if elapsed := time.Since(start); elapsed > unbounded/2 {
			t.Fatalf("wait took %s, want a return at the 1s timeout", elapsed)
		}
		if output.Settled || output.Report == nil || output.Report.BatchID != "batch-deadbeef" || len(output.Report.Works) != 1 {
			t.Fatalf("wait output = %+v, want the last unsettled report", output)
		}
		if calls.Load() != 2 {
			t.Fatalf("acquire.report calls = %d, want 2", calls.Load())
		}
	})

	// With no report read at all there is no unsettled result to hand back,
	// so the timeout names itself instead of reporting a null report as a
	// successful poll.
	t.Run("timeout before the first report is an error", func(t *testing.T) {
		var calls atomic.Int32
		c := newTestClient(t, nil, deps(reportThenStall(t, 0, &calls)), nil)

		start := time.Now()
		res := callTool(t, c, "papio_batch_wait", map[string]any{"batch_id": "batch-deadbeef", "timeout_seconds": 1, "poll_seconds": 1})
		if elapsed := time.Since(start); elapsed > unbounded/2 {
			t.Fatalf("wait took %s, want a return at the 1s timeout", elapsed)
		}
		const want = "batch batch-deadbeef: no report within the 1s timeout"
		if !res.IsError || !strings.Contains(resultText(res), want) {
			t.Fatalf("result = error=%v %q, want error %q", res.IsError, resultText(res), want)
		}
	})

	// The caller going away is not the wait's own timeout: it has no bounded
	// result to report, so it surfaces the cancellation.
	t.Run("caller cancellation is an error", func(t *testing.T) {
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		output, err := waitForBatch(ctx, deps(reportThenStall(t, 1, &calls)), "batch-deadbeef", 600, 1)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if output.Report != nil || output.Settled {
			t.Fatalf("output = %+v, want zero value", output)
		}
	})
}

// TestResourceEnvelope pins the list-resource contract once for every
// resource: {"<key>": [...], "truncated": bool}, capped at resourceRowCap.
func TestResourceEnvelope(t *testing.T) {
	seedExports := func(kind string) func(*testing.T, *bootstrap.System, int) {
		return func(t *testing.T, system *bootstrap.System, count int) { seedResourceExports(t, system, count, kind) }
	}
	for _, tc := range []struct {
		name      string
		seed      func(*testing.T, *bootstrap.System, int)
		read      resourceLoader
		key       string
		count     int
		truncated bool
	}{
		{name: "jobs truncated", seed: seedResourceJobs, read: jobsResource, key: "jobs", count: resourceRowCap + 1, truncated: true},
		{name: "jobs complete", seed: seedResourceJobs, read: jobsResource, key: "jobs", count: 3},
		{name: "artifacts truncated", seed: seedResourceArtifacts, read: artifactsResource, key: "artifacts", count: resourceRowCap + 1, truncated: true},
		{name: "artifacts complete", seed: seedResourceArtifacts, read: artifactsResource, key: "artifacts", count: 3},
		{name: "exports truncated", seed: seedExports("zotio_apply"), read: exportsResource("", "exports"), key: "exports", count: resourceRowCap + 1, truncated: true},
		{name: "exports complete", seed: seedExports("zotio_apply"), read: exportsResource("", "exports"), key: "exports", count: 3},
		{name: "bundles complete", seed: seedExports("bundle"), read: exportsResource("bundle", "bundles"), key: "bundles", count: 3},
		{name: "plans complete", seed: seedExports("zotio_plan"), read: exportsResource("zotio_plan", "plans"), key: "plans", count: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			system := newResourceTestSystem(t)
			tc.seed(t, system, tc.count)
			value, err := tc.read(context.Background(), callerFunc(RouterCaller(system)), 0)
			if err != nil {
				t.Fatal(err)
			}
			assertResourcePage(t, value, tc.key, min(tc.count, resourceRowCap), tc.truncated)
		})
	}
}

func TestJobsResourceEmptyEnvelopeUsesArray(t *testing.T) {
	value, err := jobsResource(context.Background(), callerFunc(RouterCaller(newResourceTestSystem(t))), 0)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"jobs":[]`) {
		t.Fatalf("jobs resource JSON = %s, want empty jobs array", data)
	}
}

func newResourceTestSystem(t *testing.T) *bootstrap.System {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = storetest.DataDir(t)
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	return system
}

func seedResourceJobs(t *testing.T, system *bootstrap.System, count int) {
	t.Helper()
	ctx := context.Background()
	policy := job.Policy{AccessMode: config.ModeConservative, DesiredVersion: "any"}
	for i := range count {
		if _, err := system.Jobs.CreateRequest(ctx, fmt.Sprintf("resource-job-%03d", i), work.Work{
			DOI: fmt.Sprintf("10.1000/resource-job-%03d", i),
		}, "", "", policy, nil, job.PrincipalUnknown); err != nil {
			t.Fatal(err)
		}
	}
}

func seedResourceArtifacts(t *testing.T, system *bootstrap.System, count int) {
	t.Helper()
	ctx := context.Background()
	for i := range count {
		if err := system.Jobs.UpsertArtifact(ctx, job.Artifact{
			SHA256:    fmt.Sprintf("%064x", i+1),
			SizeBytes: 1,
			MIME:      "application/pdf",
			Path:      fmt.Sprintf("/tmp/resource-%03d.pdf", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func seedResourceExports(t *testing.T, system *bootstrap.System, count int, kind string) {
	t.Helper()
	ctx := context.Background()
	for i := range count {
		if _, err := system.Store.DB().ExecContext(ctx,
			`INSERT INTO exports(job_id, kind, idempotency_key, created_at) VALUES (?, ?, ?, ?)`,
			fmt.Sprintf("resource-job-%03d", i), kind, fmt.Sprintf("resource-export-%03d", i), "2026-07-20T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
}

func assertResourcePage(t *testing.T, value any, key string, wantCount int, wantTruncated bool) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]json.RawMessage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 {
		t.Fatalf("resource page has %d keys, want %q and %q", len(page), key, "truncated")
	}
	rows, ok := page[key]
	if !ok {
		t.Fatalf("resource page = %s, missing %q", data, key)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(rows, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != wantCount {
		t.Fatalf("%s count = %d, want %d", key, len(entries), wantCount)
	}
	var truncated bool
	if err := json.Unmarshal(page["truncated"], &truncated); err != nil {
		t.Fatal(err)
	}
	if truncated != wantTruncated {
		t.Fatalf("truncated = %t, want %t", truncated, wantTruncated)
	}
}

type fakeRPCCall struct {
	Method string
	Params json.RawMessage
}

type fakeRPC struct {
	mu      sync.Mutex
	calls   []fakeRPCCall
	handler func(string, json.RawMessage) (any, error)
}

func (f *fakeRPC) Call(_ context.Context, method string, params, result any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	f.calls = append(f.calls, fakeRPCCall{Method: method, Params: raw})
	value, err := f.handler(method, raw)
	if err != nil || result == nil {
		return err
	}
	response, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(response, result)
}

func newTestClient(t *testing.T, system *bootstrap.System, deps toolDependencies, factory func(io.Writer, io.Writer) *cobra.Command) *client.Client {
	t.Helper()
	if system != nil {
		var call Caller
		if deps.connect != nil {
			conn, err := deps.connect()
			if err != nil {
				t.Fatal(err)
			}
			call = conn.Call
		} else {
			call = RouterCaller(system)
		}
		deps.connect = func() (Connection, error) {
			return Connection{Call: call, DataDir: system.Config.DataDir}, nil
		}
	}
	s := newServer(factory, deps)
	c, err := client.NewInProcessClient(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Initialize(ctx, mcplib.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	return c
}

func callTool(t *testing.T, c *client.Client, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func callToolJSON(t *testing.T, c *client.Client, name string, args map[string]any, target any) {
	t.Helper()
	res := callTool(t, c, name, args)
	if res.IsError {
		t.Fatalf("%s error: %s", name, resultText(res))
	}
	if err := json.Unmarshal([]byte(resultText(res)), target); err != nil {
		t.Fatalf("decode %s result %q: %v", name, resultText(res), err)
	}
}

func resultText(res *mcplib.CallToolResult) string {
	var b strings.Builder
	for _, content := range res.Content {
		if text, ok := content.(mcplib.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

func requireJSONEqual(t *testing.T, actual json.RawMessage, expected any) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(actual, &gotValue); err != nil {
		t.Fatal(err)
	}
	expectedJSON, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(expectedJSON, &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("params = %s, want %s", actual, expectedJSON)
	}
}

// resourceEnvelope is one decoded agentjson page: the row list under its own
// key plus the cap flag, and nothing else.
type resourceEnvelope struct {
	rows      []json.RawMessage
	truncated bool
}

// TestServerExposesResources pins the whole MCP resource surface. A client that
// only calls ListTools/CallTool never reaches registerResources, so both the URI
// set and the internal/agentjson envelope shape can drift silently. The URI
// assertion is exact, like TestServerExposesExactToolSurface: a new resource has
// to be declared here before it can ship.
func TestServerExposesResources(t *testing.T) {
	ctx := context.Background()
	system := newResourceSystem(t)
	seedResourceRows(t, system)
	c := newTestClient(t, system, toolDependencies{now: time.Now, wait: waitForPoll}, emptyFactory)

	listed, err := c.ListResources(ctx, mcplib.ListResourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	uris := make([]string, 0, len(listed.Resources))
	for _, resource := range listed.Resources {
		uris = append(uris, resource.URI)
		if resource.MIMEType != "application/json" {
			t.Errorf("%s mime = %q, want application/json", resource.URI, resource.MIMEType)
		}
		if strings.TrimSpace(resource.Description) == "" {
			t.Errorf("%s has no description", resource.URI)
		}
	}
	sort.Strings(uris)
	wantURIs := []string{"papio://artifacts", "papio://bundles", "papio://exports", "papio://jobs", "papio://zotio/plans"}
	if strings.Join(uris, ",") != strings.Join(wantURIs, ",") {
		t.Fatalf("resources = %v, want %v", uris, wantURIs)
	}

	// Counts follow seedResourceRows: one job and one bundle export past the
	// row cap, two artifacts, one plan, one apply record.
	cases := []struct {
		uri       string
		key       string
		rows      int
		truncated bool
	}{
		{"papio://jobs", "jobs", resourceRowCap, true},
		{"papio://artifacts", "artifacts", 2, false},
		{"papio://bundles", "bundles", resourceRowCap, true},
		{"papio://zotio/plans", "plans", 1, false},
		{"papio://exports", "exports", resourceRowCap, true},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			page := readResourceEnvelope(t, c, tc.uri, tc.key)
			if len(page.rows) != tc.rows {
				t.Errorf("%s rows = %d, want %d", tc.uri, len(page.rows), tc.rows)
			}
			if page.truncated != tc.truncated {
				t.Errorf("%s truncated = %v, want %v", tc.uri, page.truncated, tc.truncated)
			}
		})
	}

	// The offset form reaches the row the first page cut.
	older := readResourceEnvelope(t, c, fmt.Sprintf("papio://bundles/offset/%d", resourceRowCap), "bundles")
	if len(older.rows) != 1 || older.truncated {
		t.Fatalf("bundles past the cap = %d rows, truncated %v; want the 1 older row", len(older.rows), older.truncated)
	}

	// artifactsResource joins each hash back through Jobs.GetArtifact, so the
	// rows must carry the seeded digests, not just the right count.
	artifacts := readResourceEnvelope(t, c, "papio://artifacts", "artifacts")
	shas := make([]string, 0, len(artifacts.rows))
	for _, row := range artifacts.rows {
		var artifact job.Artifact
		if err := json.Unmarshal(row, &artifact); err != nil {
			t.Fatal(err)
		}
		shas = append(shas, artifact.SHA256)
	}
	sort.Strings(shas)
	if want := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}; strings.Join(shas, ",") != strings.Join(want, ",") {
		t.Fatalf("artifact hashes = %v, want %v", shas, want)
	}

	// Kind filtering is the only difference between the three export
	// resources, so the plan resource must not leak the bundle rows.
	plans := readResourceEnvelope(t, c, "papio://zotio/plans", "plans")
	var plan exportRecord
	if err := json.Unmarshal(plans.rows[0], &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Kind != "zotio_plan" {
		t.Fatalf("plan kind = %q, want zotio_plan", plan.Kind)
	}

	t.Run("empty", func(t *testing.T) {
		// An empty surface still owes a list: `null` would break the obvious
		// `for row in payload[key]` every agent consumer writes.
		empty := newTestClient(t, newResourceSystem(t), toolDependencies{now: time.Now, wait: waitForPoll}, emptyFactory)
		for _, tc := range cases {
			page := readResourceEnvelope(t, empty, tc.uri, tc.key)
			if len(page.rows) != 0 || page.truncated {
				t.Errorf("%s on empty store = %d rows, truncated %v", tc.uri, len(page.rows), page.truncated)
			}
		}
	})
}

func newResourceSystem(t *testing.T) *bootstrap.System {
	t.Helper()
	cfg := config.Default()
	cfg.AccessMode = config.ModeConservative
	cfg.DataDir = storetest.DataDir(t)
	system, err := bootstrap.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	return system
}

// seedResourceRows fills every resource-backed table. jobs and bundle exports
// get one row more than resourceRowCap so an off-by-one in the LIMIT or in
// agentjson.Truncate shows up as a wrong count or a false truncated flag.
func seedResourceRows(t *testing.T, system *bootstrap.System) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i <= resourceRowCap; i++ {
		if _, err := system.App.SubmitWithOptionsAs(ctx, job.PrincipalMCP, protocol.WorkRequest{
			SchemaVersion: protocol.WorkRequestSchemaVersion,
			RequestID:     fmt.Sprintf("wr_resource_%03d", i),
			Identifiers:   &protocol.Identifiers{DOI: fmt.Sprintf("10.1000/resource-%03d", i)},
		}, app.SubmitOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, sha := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		if err := system.Jobs.UpsertArtifact(ctx, job.Artifact{
			SHA256: sha, SizeBytes: 1024, MIME: "application/pdf", PageCount: 3, TextChars: 900,
			Path: "artifacts/" + sha + ".pdf",
		}); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(kind, key string) {
		if _, err := system.Store.DB().ExecContext(ctx,
			`INSERT INTO exports (job_id, kind, idempotency_key, path, result_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			"job_resource", kind, key, "exports/"+key, `{"ok":true}`, "2026-07-15T12:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i <= resourceRowCap; i++ {
		insert("bundle", fmt.Sprintf("bundle_%03d", i))
	}
	insert("zotio_plan", "plan_000")
	insert("zotio_apply", "apply_000")
}

// readResourceEnvelope reads one resource and pins the agentjson contract on it:
// a JSON object with exactly the named row key and truncated, the rows a real
// list rather than null, and never a bare top-level array.
func readResourceEnvelope(t *testing.T, c *client.Client, uri, key string) resourceEnvelope {
	t.Helper()
	req := mcplib.ReadResourceRequest{}
	req.Params.URI = uri
	res, err := c.ReadResource(context.Background(), req)
	if err != nil {
		t.Fatalf("read %s: %v", uri, err)
	}
	if len(res.Contents) != 1 {
		t.Fatalf("%s returned %d contents, want 1", uri, len(res.Contents))
	}
	text, ok := res.Contents[0].(mcplib.TextResourceContents)
	if !ok {
		t.Fatalf("%s content = %T, want text", uri, res.Contents[0])
	}
	if text.URI != uri || text.MIMEType != "application/json" {
		t.Fatalf("%s content header = %q %q", uri, text.URI, text.MIMEType)
	}
	if trimmed := strings.TrimSpace(text.Text); !strings.HasPrefix(trimmed, "{") {
		t.Fatalf("%s payload is not an envelope object: %s", uri, trimmed)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text.Text), &envelope); err != nil {
		t.Fatalf("decode %s: %v", uri, err)
	}
	keys := make([]string, 0, len(envelope))
	for name := range envelope {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	want := []string{key, "truncated"}
	sort.Strings(want)
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("%s envelope keys = %v, want %v", uri, keys, want)
	}
	if string(envelope[key]) == "null" {
		t.Fatalf("%s rows are null, want a list", uri)
	}
	page := resourceEnvelope{}
	if err := json.Unmarshal(envelope[key], &page.rows); err != nil {
		t.Fatalf("%s rows are not a list: %v", uri, err)
	}
	if err := json.Unmarshal(envelope["truncated"], &page.truncated); err != nil {
		t.Fatalf("%s truncated is not a bool: %v", uri, err)
	}
	return page
}
