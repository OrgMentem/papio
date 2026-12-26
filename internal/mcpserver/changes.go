// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"papio/internal/api"
	"papio/internal/ipc"
)

const (
	defaultChangesLimit = 100
	maxChangesLimit     = api.MaxEventsAfterLimit
	// maxSafeJSONInteger is the largest integer a JSON number carries exactly
	// as float64; a cursor beyond it could not round-trip through a client.
	maxSafeJSONInteger = 1<<53 - 1
)

// Change is one durable event row; seq order is commit order (api.EventRow).
type Change struct {
	Seq    int64           `json:"seq"`
	JobID  string          `json:"job_id,omitempty"`
	At     string          `json:"at"`
	Kind   string          `json:"kind"`
	Detail json.RawMessage `json:"detail,omitempty"`
}

// EventChange formats a daemon event for both papio_changes and CLI NDJSON.
func EventChange(event api.EventRow) Change {
	change := Change{Seq: event.Seq, JobID: event.JobID, At: event.At, Kind: event.Kind}
	if event.DetailJSON != "{}" && json.Valid([]byte(event.DetailJSON)) {
		change.Detail = json.RawMessage(event.DetailJSON)
	}
	return change
}

// ChangesOutput is one page of the change feed. NextSeq is the cursor for the
// following call: the seq of the last returned change, or the caller's
// after_seq when the page is empty.
type ChangesOutput struct {
	Changes   []Change `json:"changes"`
	Truncated bool     `json:"truncated"`
	NextSeq   int64    `json:"next_seq"`
}

func registerChangesTool(s *server.MCPServer, connect Connector) {
	s.AddTool(mcplib.NewTool("papio_changes",
		mcplib.WithDescription("Read durable job events after a cursor, oldest first. Pass the previous result's next_seq as after_seq to receive each change exactly once across reconnects and daemon restarts; truncated is true when more changes are already waiting. Optionally scope to one batch or one job. Does not wait: call again later, or use papio_batch_wait to block."),
		mcplib.WithNumber("after_seq", mcplib.Description("Return events with seq greater than this; 0 or omitted starts at the beginning.")),
		mcplib.WithNumber("limit", mcplib.Description(fmt.Sprintf("Maximum changes to return, 1 to %d; 0 or omitted defaults to %d.", maxChangesLimit, defaultChangesLimit))),
		mcplib.WithString("batch_id", mcplib.Description("Only events for jobs in this batch (an ID from papio_acquire_batch, or \"latest\").")),
		mcplib.WithString("job_id", mcplib.Description("Only events for this job.")),
		mcplib.WithReadOnlyHintAnnotation(true),
	), handleChanges(connect))
}

func handleChanges(connect Connector) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		if connect == nil {
			return mcplib.NewToolResultError("the change feed is not configured"), nil
		}
		args := req.GetArguments()
		afterSeq, err := nonNegativeIntegerArg(args, "after_seq")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		limit, err := nonNegativeIntegerArg(args, "limit")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		if limit == 0 {
			limit = defaultChangesLimit
		}
		if limit > maxChangesLimit {
			return mcplib.NewToolResultError(fmt.Sprintf("limit must be 1 to %d", maxChangesLimit)), nil
		}
		// A scope that fails to parse must not fall back to the unscoped
		// feed, so a wrong type or a blank value is an error, not absent.
		batchID, err := optionalNonBlankStringArg(args, "batch_id")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		jobID, err := optionalNonBlankStringArg(args, "job_id")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		if batchID != "" && jobID != "" {
			return mcplib.NewToolResultError("pass batch_id or job_id, not both"), nil
		}
		var page api.EventsAfterPage
		conn, err := connect()
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		if err := conn.Call(ctx, "events.after_v1", api.EventsAfterParams{AfterSeq: afterSeq, Limit: int(limit), BatchID: batchID, JobID: jobID}, &page); err != nil {
			var remote *ipc.RemoteError
			if errors.As(err, &remote) {
				return mcplib.NewToolResultError(remote.Message), nil
			}
			return mcplib.NewToolResultError(err.Error()), nil
		}
		output := ChangesOutput{Changes: make([]Change, 0, len(page.Events)), Truncated: page.Truncated, NextSeq: afterSeq}
		for _, event := range page.Events {
			output.Changes = append(output.Changes, EventChange(event))
			output.NextSeq = event.Seq
		}
		return jsonToolResult(output)
	}
}

// nonNegativeIntegerArg reads an optional whole, non-negative JSON number.
// Absent means 0.
func nonNegativeIntegerArg(args map[string]any, key string) (int64, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return 0, nil
	}
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || value != math.Trunc(value) || value < 0 || value > maxSafeJSONInteger {
		return 0, fmt.Errorf("%s must be a non-negative whole number", key)
	}
	return int64(value), nil
}

// optionalNonBlankStringArg reads an optional string argument. Absent means
// "", but a present value must be a non-blank string.
func optionalNonBlankStringArg(args map[string]any, key string) (string, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%s must be a non-empty string", key)
	}
	return strings.TrimSpace(value), nil
}
