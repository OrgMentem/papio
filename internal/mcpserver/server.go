// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package mcpserver exposes papio through the Model Context Protocol.
//
// The command surface derives from the CLI command tree (see
// internal/mcpserver/cobratree): papio_command_search + papio_command_run
// collapse the whole tree behind a facade so the CLI stays the single source of
// truth and no typed tool layer drifts from it. Three composite tools remain
// hand-written because they have no single-command equivalent:
// papio_acquire_batch (bulk work input — the stdin path of `acquire --batch`,
// which MCP cannot supply), papio_batch_wait (a bounded polling loop), and
// papio_changes (a seq cursor over the durable events table). Read-only JSON
// resources round out the surface.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"papio/internal/agentjson"
	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/job"
	"papio/internal/mcpserver/cobratree"
	"papio/internal/protocol"
)

const serverInstructions = "Acquire papers into durable papio jobs. Discover and run CLI commands with papio_command_search then papio_command_run (output is JSON). Submit many works at once with papio_acquire_batch, then await outcomes with papio_batch_wait, or follow each job event incrementally with papio_changes by passing the previous next_seq as after_seq. To import items and attachments into Zotero, run `zotio plan <job-id>` via papio_command_run, then `zotio apply <plan-id>` with the plan's confirm-sha256 flag."

const (
	defaultBatchWaitTimeoutSeconds = 300
	maxBatchWaitTimeoutSeconds     = 600
	defaultBatchWaitPollSeconds    = 5
)

// Caller sends one method to the running daemon and decodes its result.
type Caller func(ctx context.Context, method string, params, result any) error

// callerFunc adapts a Caller to the batch.Caller interface.
type callerFunc func(context.Context, string, any, any) error

func (f callerFunc) Call(ctx context.Context, method string, params, result any) error {
	return f(ctx, method, params, result)
}

type toolDependencies struct {
	caller callerFunc
	// dataDir names the directory papio_acquire_batch writes its manifest to,
	// where the daemon reads it back for reports.
	dataDir func() (string, error)
	now     func() time.Time
	wait    func(context.Context, time.Duration) error
}

// BatchWaitOutput returns the final batch report and whether it fully settled.
type BatchWaitOutput struct {
	Report  *batch.Report `json:"report"`
	Settled bool          `json:"settled"`
}

// New builds the papio MCP server. It holds no store, scheduler or browser
// bridge: every fact comes from the daemon through call. factory supplies a
// fresh CLI command tree for the cobratree facade. The embedding cli package
// provides it: cli imports mcpserver, so the command-tree dependency must flow
// inward this way rather than mcpserver importing cli (which would cycle).
func New(call Caller, dataDir func() (string, error), factory cobratree.RootFactory) *server.MCPServer {
	return newServer(factory, toolDependencies{
		caller:  callerFunc(call),
		dataDir: dataDir,
		now:     time.Now,
		wait:    waitForPoll,
	})
}

// newServer builds the server with injectable tool dependencies so tests can
// supply a fake caller and clock.
func newServer(factory cobratree.RootFactory, deps toolDependencies) *server.MCPServer {
	s := server.NewMCPServer("papio", api.Version,
		server.WithToolCapabilities(false),
		server.WithResourceCapabilities(false, true),
		server.WithInstructions(serverInstructions),
	)
	registerCompositeTools(s, deps)
	registerResources(s, deps.caller)
	cobratree.Register(s, factory)
	return s
}

// Run serves the papio MCP server over stdio until the context is cancelled.
func Run(ctx context.Context, call Caller, dataDir func() (string, error), factory cobratree.RootFactory) error {
	s := New(call, dataDir, factory)
	// Stdio uses stdout as the JSON-RPC transport. Route any stray process
	// stdout writes to stderr and hand the real stdout only to the transport.
	stdout := os.Stdout
	os.Stdout = os.Stderr
	return server.NewStdioServer(s).Listen(ctx, os.Stdin, stdout)
}

func registerCompositeTools(s *server.MCPServer, deps toolDependencies) {
	s.AddTool(mcplib.NewTool("papio_acquire_batch",
		mcplib.WithDescription("Create a durable acquisition batch (1-50 works) with papio's ownership routing, deterministic request IDs, auto-import policy, and manifest. Bulk-input equivalent of `acquire --batch`, whose stdin path is unavailable over MCP."),
		mcplib.WithArray("works", mcplib.Required(), mcplib.Description("1 to 50 bare work objects or discovered-work envelopes containing a work field.")),
		mcplib.WithBoolean("auto_import", mcplib.Description("Automatically import ready jobs into Zotero; defaults to true.")),
		mcplib.WithString("collection", mcplib.Description("Target Zotero collection for every work; defaults to the label.")),
		mcplib.WithString("resolver", mcplib.Description("Named institutional OpenURL resolver profile for every work.")),
		mcplib.WithString("label", mcplib.Description("Batch query context; also the default collection when collection is unset.")),
		mcplib.WithBoolean("include_owned", mcplib.Description("Submit works already carrying a PDF in Zotio; defaults to false.")),
		mcplib.WithDestructiveHintAnnotation(false),
	), handleAcquireBatch(deps))

	s.AddTool(mcplib.NewTool("papio_batch_wait",
		mcplib.WithDescription("Poll a batch report until every work has a settled outcome (including an explicit human-review outcome) or the bounded timeout expires. Does not submit, import, or resolve work."),
		mcplib.WithString("batch_id", mcplib.Required(), mcplib.Description("Batch ID returned by papio_acquire_batch, or \"latest\".")),
		mcplib.WithNumber("timeout_seconds", mcplib.Description("Maximum wait in whole seconds, 1 to 600; 0 or omitted defaults to 300.")),
		mcplib.WithNumber("poll_seconds", mcplib.Description("Whole seconds between reports; defaults to 5.")),
		mcplib.WithReadOnlyHintAnnotation(true),
	), handleBatchWait(deps))

	registerChangesTool(s, deps.caller)
}

func handleAcquireBatch(deps toolDependencies) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		if deps.dataDir == nil {
			return mcplib.NewToolResultError("batch acquisition is not configured"), nil
		}
		dataDir, err := deps.dataDir()
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		if strings.TrimSpace(dataDir) == "" {
			return mcplib.NewToolResultError("batch acquisition is not configured"), nil
		}
		args := req.GetArguments()
		rawWorks, _ := args["works"].([]any)
		if len(rawWorks) == 0 {
			return mcplib.NewToolResultError("works must contain 1 to 50 entries"), nil
		}
		if len(rawWorks) > 50 {
			return mcplib.NewToolResultError("batch exceeds maximum of 50 works"), nil
		}
		requests := make([]protocol.WorkRequest, len(rawWorks))
		for i, item := range rawWorks {
			raw, err := json.Marshal(item)
			if err != nil {
				return mcplib.NewToolResultError(fmt.Sprintf("encoding batch work %d: %v", i+1, err)), nil
			}
			request, err := batch.ParseWork(raw)
			if err != nil {
				return mcplib.NewToolResultError(fmt.Sprintf("batch work %d: %v", i+1, err)), nil
			}
			requests[i] = request
		}
		autoImport := true
		if value, ok := args["auto_import"].(bool); ok {
			autoImport = value
		}
		collection, _ := args["collection"].(string)
		resolver, _ := args["resolver"].(string)
		label, _ := args["label"].(string)
		includeOwned, _ := args["include_owned"].(bool)
		output, err := batch.Submit(ctx, deps.caller, dataDir, requests, batch.SubmitOptions{
			AutoImport: &autoImport, Collection: collection, Resolver: resolver, Label: label, IncludeOwned: includeOwned, Now: deps.now(),
		})
		if err != nil {
			if output == nil {
				return mcplib.NewToolResultError(err.Error()), nil
			}
			// Submit reports partial failures through (output, firstErr):
			// the jobs in output.Submitted were created and the manifest
			// names them. Dropping output here would hide the batch id and
			// every created job, leaving the caller unable to wait on or
			// report the in-flight work. Return the payload with the error
			// flag set, the same way the CLI prints the output before its
			// error, so the batch id and submitted job ids stay visible.
			data, marshalErr := json.Marshal(output)
			if marshalErr != nil {
				return mcplib.NewToolResultError(err.Error()), nil
			}
			return &mcplib.CallToolResult{
				Content:           []mcplib.Content{mcplib.TextContent{Type: "text", Text: string(data) + "\n" + err.Error()}},
				StructuredContent: output,
				IsError:           true,
			}, nil
		}
		return jsonToolResult(output)
	}
}

func handleBatchWait(deps toolDependencies) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		args := req.GetArguments()
		batchID, _ := args["batch_id"].(string)
		batchID = strings.TrimSpace(batchID)
		if batchID == "" {
			return mcplib.NewToolResultError("batch_id is required"), nil
		}
		timeoutSeconds, err := wholeSecondsArg(args, "timeout_seconds")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		pollSeconds, err := wholeSecondsArg(args, "poll_seconds")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		output, err := waitForBatch(ctx, deps, batchID, timeoutSeconds, pollSeconds)
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		return jsonToolResult(output)
	}
}

func waitForBatch(ctx context.Context, deps toolDependencies, batchID string, timeoutSeconds, pollSeconds int) (BatchWaitOutput, error) {
	if timeoutSeconds == 0 {
		timeoutSeconds = defaultBatchWaitTimeoutSeconds
	}
	if timeoutSeconds < 0 || timeoutSeconds > maxBatchWaitTimeoutSeconds {
		return BatchWaitOutput{}, fmt.Errorf("timeout_seconds must be between 1 and %d", maxBatchWaitTimeoutSeconds)
	}
	if pollSeconds == 0 {
		pollSeconds = defaultBatchWaitPollSeconds
	}
	if pollSeconds < 0 {
		return BatchWaitOutput{}, fmt.Errorf("poll_seconds must be positive")
	}
	if pollSeconds > timeoutSeconds {
		pollSeconds = timeoutSeconds
	}

	// timeoutSeconds bounds the whole operation, not just the gaps between
	// polls. acquire.report carries no deadline of its own, so a report read
	// that does not return — a stalled handler, store or daemon — leaves the call blocked for as long as it
	// likes, and a deadline consulted only after the call returns is never
	// reached. That let a documented 1..600 second read-only wait hang forever
	// and hold the MCP request goroutine. Every report and every sleep
	// therefore runs under one child context carrying the deadline.
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	deadline := deps.now().Add(time.Duration(timeoutSeconds) * time.Second)
	var output BatchWaitOutput
	for {
		var report batch.Report
		if err := deps.caller(waitCtx, "acquire.report", api.AcquireReportParams{BatchID: batchID}, &report); err != nil {
			// The socket enforces the same deadline as waitCtx and can report it
			// an instant before the context does. Let the context catch up, so
			// the expiry is not mistaken for a failed call.
			if end, ok := waitCtx.Deadline(); ok && errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(end) {
				<-waitCtx.Done()
			}
			return boundedWaitResult(ctx, waitCtx, output, batchID, timeoutSeconds, err)
		}
		output.Report = &report
		output.Settled = report.Settled()
		if output.Settled {
			return output, nil
		}

		remaining := deadline.Sub(deps.now())
		if remaining <= 0 {
			return output, nil
		}
		delay := time.Duration(pollSeconds) * time.Second
		if delay > remaining {
			delay = remaining
		}
		if err := deps.wait(waitCtx, delay); err != nil {
			return boundedWaitResult(ctx, waitCtx, output, batchID, timeoutSeconds, err)
		}
	}
}

// boundedWaitResult maps a failed report or sleep onto the wait's contract.
// The timeout expiring is a successful bounded wait, so the latest report
// read before it — the documented unsettled result — is returned instead of
// an error; the MCP request being cancelled, and every other RPC failure, is
// an error. A timeout that fires before the first report has nothing to
// report, so it names itself rather than returning a null report as if the
// batch had been polled.
func boundedWaitResult(ctx, waitCtx context.Context, output BatchWaitOutput, batchID string, timeoutSeconds int, err error) (BatchWaitOutput, error) {
	if ctx.Err() != nil || waitCtx.Err() == nil {
		return BatchWaitOutput{}, err
	}
	if output.Report == nil {
		return BatchWaitOutput{}, fmt.Errorf("batch %s: no report within the %ds timeout: %w", batchID, timeoutSeconds, err)
	}
	return output, nil
}

func waitForPoll(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// wholeSecondsArg reads an optional whole-second argument. JSON numbers
// arrive as float64, and converting 1.9 or 0.5 straight to int would wait a
// different duration than the caller asked for — or, at zero, silently fall
// back to the default — so anything but a finite whole number is refused.
// Absent means 0, which each caller treats as its documented default.
func wholeSecondsArg(args map[string]any, key string) (int, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return 0, nil
	}
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value != math.Trunc(value) ||
		value < math.MinInt32 || value > math.MaxInt32 {
		return 0, fmt.Errorf("%s must be a whole number of seconds", key)
	}
	return int(value), nil
}

func jsonToolResult(value any) (*mcplib.CallToolResult, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return mcplib.NewToolResultError(err.Error()), nil
	}
	return mcplib.NewToolResultText(string(data)), nil
}

// --- Resources ---

type resourceLoader func(context.Context, callerFunc) (any, error)

func registerResources(s *server.MCPServer, call callerFunc) {
	addJSONResource(s, call, "papio://jobs", "jobs", "Recent durable acquisition jobs (up to 100 rows; truncated is true when additional rows exist). For filtered or paginated access, use papio_command_run with jobs list --state --limit.", jobsResource)
	addJSONResource(s, call, "papio://artifacts", "artifacts", "Recent validated content-addressed PDF artifacts (up to 100 rows; truncated is true when additional rows exist).", artifactsResource)
	addJSONResource(s, call, "papio://bundles", "bundles", "Recent acquisition bundle export records (up to 100 rows; truncated is true when additional rows exist).", exportsResource("bundle", "bundles"))
	addJSONResource(s, call, "papio://zotio/plans", "zotio-plans", "Recent immutable Zotio preview records (up to 100 rows; truncated is true when additional rows exist).", exportsResource("zotio_plan", "plans"))
	addJSONResource(s, call, "papio://exports", "exports", "Recent bundle, plan, and Zotio apply ledger records (up to 100 rows; truncated is true when additional rows exist).", exportsResource("", "exports"))
}

func addJSONResource(s *server.MCPServer, call callerFunc, uri, name, description string, loader resourceLoader) {
	s.AddResource(
		mcplib.NewResource(uri, name, mcplib.WithResourceDescription(description), mcplib.WithMIMEType("application/json")),
		func(ctx context.Context, _ mcplib.ReadResourceRequest) ([]mcplib.ResourceContents, error) {
			value, err := loader(ctx, call)
			if err != nil {
				return nil, err
			}
			data, err := json.MarshalIndent(value, "", "  ")
			if err != nil {
				return nil, err
			}
			return []mcplib.ResourceContents{mcplib.TextResourceContents{URI: uri, MIMEType: "application/json", Text: string(data)}}, nil
		},
	)
}

const resourceRowCap = api.RecentRowsLimit

func jobsResource(ctx context.Context, call callerFunc) (any, error) {
	var rows []job.Row
	if err := call(ctx, "jobs.list", map[string]int{"limit": resourceRowCap + 1}, &rows); err != nil {
		return nil, err
	}
	jobs, truncated := agentjson.Truncate(rows, resourceRowCap)
	return agentjson.Envelope("jobs", jobs, truncated), nil
}

func artifactsResource(ctx context.Context, call callerFunc) (any, error) {
	var page api.ArtifactsPage
	if err := call(ctx, "artifacts.recent_v1", struct{}{}, &page); err != nil {
		return nil, err
	}
	return agentjson.Envelope("artifacts", page.Artifacts, page.Truncated), nil
}

type exportRecord struct {
	ID             int64           `json:"id"`
	JobID          string          `json:"job_id"`
	Kind           string          `json:"kind"`
	IdempotencyKey string          `json:"idempotency_key"`
	Path           string          `json:"path,omitempty"`
	Result         json.RawMessage `json:"result,omitempty"`
	CreatedAt      string          `json:"created_at"`
}

// exportsResource lists the export records of one kind ("" is every kind) under
// the envelope key.
func exportsResource(kind, key string) resourceLoader {
	return func(ctx context.Context, call callerFunc) (any, error) {
		var page api.ExportsPage
		if err := call(ctx, "exports.recent_v1", api.ExportsRecentParams{Kind: kind}, &page); err != nil {
			return nil, err
		}
		records := make([]exportRecord, 0, len(page.Exports))
		for _, row := range page.Exports {
			record := exportRecord{ID: row.ID, JobID: row.JobID, Kind: row.Kind, IdempotencyKey: row.IdempotencyKey, Path: row.Path, CreatedAt: row.CreatedAt}
			if json.Valid([]byte(row.ResultJSON)) {
				record.Result = json.RawMessage(row.ResultJSON)
			}
			records = append(records, record)
		}
		return agentjson.Envelope(key, records, page.Truncated), nil
	}
}
