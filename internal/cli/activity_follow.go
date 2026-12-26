// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/ipc"
	"papio/internal/mcpserver"
	"papio/internal/store"
)

// activityFollowInterval is the --follow poll period; tests shorten it.
var activityFollowInterval = 2 * time.Second

// activityFollowInternalRetries bounds consecutive unclassified daemon
// failures. A daemon that is stopping can answer one before it closes the
// connection; one that keeps failing must reach the operator.
const activityFollowInternalRetries = 5

type activityFollowFlags struct {
	follow   bool
	afterSeq int64
	batchID  string
}

func (f *activityFollowFlags) register(command *cobra.Command) {
	command.Flags().BoolVar(&f.follow, "follow", false, "print new events oldest first until interrupted, across daemon restarts; with --json, one compact event per line (NDJSON)")
	command.Flags().Int64Var(&f.afterSeq, "after-seq", 0, "with --follow, start after this sequence number (the seq of the last event you handled); 0 replays the whole history, omitted starts at the newest event")
	command.Flags().StringVar(&f.batchID, "batch", "", "with --follow, only events for jobs in this batch (a batch ID or \"latest\")")
	// An MCP call returns once, so a follower would hold it open and never
	// answer. papio_changes is the same feed one page at a time.
	for _, name := range []string{"follow", "after-seq", "batch"} {
		_ = command.Flags().SetAnnotation(name, "mcp:hidden", []string{"true"})
	}
}

func (f *activityFollowFlags) validate(command *cobra.Command) error {
	changed := command.Flags().Changed
	if !f.follow {
		if changed("after-seq") || changed("batch") {
			return usagef("--after-seq and --batch need --follow")
		}
		return nil
	}
	switch {
	case changed("limit") || changed("before-seq"):
		return usagef("--follow reads forwards and cannot be combined with --limit or --before-seq")
	case f.afterSeq < 0:
		return usagef("--after-seq must be non-negative")
	case changed("batch") && changed("job"):
		return usagef("pass --batch or --job, not both")
	case changed("job") && strings.TrimSpace(command.Flag("job").Value.String()) == "":
		return usagef("--job needs a job ID")
	case changed("batch") && strings.TrimSpace(f.batchID) == "":
		return usagef("--batch needs a batch ID or \"latest\"")
	}
	return nil
}

// followActivity prints every event after the cursor exactly once. The cursor
// moves only past events already printed, and it lives in this process, so a
// daemon restart costs nothing: the next poll asks for the same position.
//
// Only the first call may start the daemon. Later polls wait for it instead,
// so an open follower never undoes `papio daemon stop`.
func followActivity(ctx context.Context, opt *options, flags activityFollowFlags, resume bool, jobID string) error {
	params := api.EventsAfterParams{AfterSeq: flags.afterSeq, Limit: api.MaxEventsAfterLimit, JobID: jobID, BatchID: strings.TrimSpace(flags.batchID)}
	call := opt.call
	latest := params.BatchID == "latest"
	if !resume || latest {
		var cursor api.EventCursor
		if err := call(ctx, "events.cursor_v1", map[string]bool{"latest": latest}, &cursor); err != nil {
			if isUnknownMethod(err) {
				return daemonUpgradeRequired("events.cursor_v1")
			}
			return err
		}
		call = opt.callExisting
		if latest {
			params.BatchID = cursor.BatchID
		}
		if !resume {
			params.AfterSeq = cursor.Seq
		}
	}
	waiting, internalFailures := false, 0
	for {
		var page api.EventsAfterPage
		err := call(ctx, "events.after_v1", params, &page)
		switch {
		case ctx.Err() != nil:
			return nil
		case err == nil:
			call = opt.callExisting
			waiting, internalFailures = false, 0
			for _, event := range page.Events {
				if err := printFollowedEvent(opt, event); err != nil {
					return err
				}
				params.AfterSeq = event.Seq
			}
			if page.Truncated {
				continue
			}
		case isUnknownMethod(err):
			return daemonUpgradeRequired("events.after_v1")
		case daemonConnectionLost(err):
			if !waiting && opt.errOut != nil {
				waiting = true
				_, _ = fmt.Fprintf(opt.errOut, "papio: the daemon is not answering; waiting for it after event %d\n", params.AfterSeq)
			}
		case isInternalFailure(err) && internalFailures < activityFollowInternalRetries:
			internalFailures++
		default:
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(activityFollowInterval):
		}
	}
}

// daemonConnectionLost reports a call that a stopping, stopped or starting
// daemon left without an answer.
func daemonConnectionLost(err error) bool {
	var network net.Error
	return errors.Is(err, ipc.ErrDaemonUnreachable) || errors.Is(err, ipc.ErrEmptyMessage) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network)
}

func isInternalFailure(err error) bool {
	var remote *ipc.RemoteError
	return errors.As(err, &remote) && remote.Code == "internal"
}

func printFollowedEvent(opt *options, event api.EventRow) error {
	if opt.jsonOutput {
		return opt.printJSON(mcpserver.EventChange(event))
	}
	at := event.At
	if parsed, err := time.Parse(time.RFC3339Nano, event.At); err == nil {
		at = parsed.Local().Format("2006-01-02 15:04:05")
	}
	jobID := "-"
	if event.JobID != "" {
		jobID = event.JobID
	}
	var detail map[string]any
	if event.DetailJSON != "" {
		// A detail that is not an object still leaves the kind to print.
		_ = json.Unmarshal([]byte(event.DetailJSON), &detail)
	}
	_, err := fmt.Fprintf(opt.out, "%d  %s  %s  %s\n", event.Seq, at, jobID, store.ActivityText(event.Kind, detail))
	return err
}
