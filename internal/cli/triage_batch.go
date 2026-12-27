// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"papio/internal/api"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/triage"
)

// errBatchNotApplied makes a batch exit nonzero when any of its decisions did
// not apply. The per-id outcomes are already on stdout.
var errBatchNotApplied = errors.New("some decisions were not applied")

// splitRevision reads "<id>@<revision>". ok is false when the argument carries
// no revision.
func splitRevision(arg string) (id string, revision int64, ok bool, err error) {
	id, text, found := strings.Cut(arg, "@")
	if !found {
		return arg, 0, false, nil
	}
	revision, parseErr := strconv.ParseInt(text, 10, 64)
	if parseErr != nil || revision <= 0 {
		return "", 0, false, usagef("%q must end in @<revision>, a positive integer from the revision column of `papio actions list`", arg)
	}
	return id, revision, true, nil
}

// dismissActionsBatch serves `actions dismiss <id>@<revision>...`.
func dismissActionsBatch(ctx context.Context, opt *options, args []string) error {
	entries := make([]api.TriageBatchEntry, 0, len(args))
	for _, arg := range args {
		id, revision, ok, err := splitRevision(arg)
		if err != nil {
			return err
		}
		if !ok {
			return usagef("%q needs its own revision: write <action-id>@<revision>, both from `papio actions list`", arg)
		}
		actionID, err := strconv.ParseInt(id, 10, 64)
		if err != nil || actionID <= 0 {
			return usagef("action-id must be a positive integer, got %q", id)
		}
		entries = append(entries, api.TriageBatchEntry{
			ItemID: triage.HumanActionIDPrefix + strconv.FormatInt(actionID, 10), Op: string(triage.DecisionDismiss), ExpectedRevision: revision,
		})
	}
	return runTriageBatch(ctx, opt, entries)
}

// decideInboxBatch serves `inbox decide` for several items, and for any human
// action. Only an "action:" id takes a revision: "@" is legal in a DOI, so a
// watch-hit id is never split.
func decideInboxBatch(ctx context.Context, opt *options, args []string, op string) error {
	entries := make([]api.TriageBatchEntry, 0, len(args))
	for _, arg := range args {
		entry := api.TriageBatchEntry{ItemID: arg, Op: op}
		switch {
		case strings.HasPrefix(arg, triage.HumanActionIDPrefix):
			if op == string(triage.DecisionAcquire) {
				return usagef("%s is a human action; it takes --op dismiss, --op reject or --op retry", arg)
			}
			id, revision, ok, err := splitRevision(arg)
			if err != nil {
				return err
			}
			if !ok {
				return usagef("%q needs its own revision: write %s@<revision>, with the revision from `papio actions list`", arg, arg)
			}
			n, err := strconv.ParseInt(strings.TrimPrefix(id, triage.HumanActionIDPrefix), 10, 64)
			if err != nil || n <= 0 || id != triage.HumanActionIDPrefix+strconv.FormatInt(n, 10) {
				return usagef("expected action:<positive integer>@<revision>, got %q", arg)
			}
			entry.ItemID, entry.ExpectedRevision = id, revision
		case strings.HasPrefix(arg, triage.WatchHitIDPrefix):
			if op == string(triage.DecisionReject) || op == string(triage.DecisionRetry) {
				return usagef("%s is a watch hit; it takes --op acquire or --op dismiss", arg)
			}
		default:
			return usagef("%s cannot be decided together with other items; only watch hits and human actions can. Decide it on its own", arg)
		}
		entries = append(entries, entry)
	}
	return runTriageBatch(ctx, opt, entries)
}

// runTriageBatch sends the entries in daemon-sized chunks and prints one row
// per entry. A chunk that fails as a whole ends the run, but the outcomes that
// already committed are printed first.
func runTriageBatch(ctx context.Context, opt *options, entries []api.TriageBatchEntry) error {
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if seen[entry.ItemID] {
			return usagef("%s is named twice", entry.ItemID)
		}
		seen[entry.ItemID] = true
	}
	results := make([]api.TriageBatchResult, 0, len(entries))
	var callErr error
	for start := 0; start < len(entries); start += protocol.MaxTriageDecideBatch {
		chunk := entries[start:min(start+protocol.MaxTriageDecideBatch, len(entries))]
		var page struct {
			Results   []api.TriageBatchResult `json:"results"`
			Truncated bool                    `json:"truncated"`
		}
		if err := opt.call(ctx, api.TriageBatchMethod, api.TriageBatchParams{Entries: chunk}, &page); err != nil {
			if isUnknownMethod(err) {
				err = daemonUpgradeRequired(api.TriageBatchMethod)
			}
			callErr = err
			break
		}
		results = append(results, page.Results...)
	}
	if callErr != nil && len(results) == 0 {
		return callErr
	}
	failed := 0
	for _, result := range results {
		if result.Outcome != string(triage.DecisionApplied) && result.Outcome != string(triage.DecisionAlreadyApplied) {
			failed++
		}
	}
	if err := printTriageBatch(opt, results, callErr != nil); err != nil {
		return err
	}
	if callErr != nil {
		return fmt.Errorf("stopped after %d of %d decisions; run `papio inbox` to see what is still pending: %w", len(results), len(entries), callErr)
	}
	if failed > 0 {
		return fmt.Errorf("%w: %d of %d", errBatchNotApplied, failed, len(results))
	}
	return nil
}

func printTriageBatch(opt *options, results []api.TriageBatchResult, truncated bool) error {
	if opt.jsonOutput {
		return printPage(opt, "results", results, truncated)
	}
	for _, result := range results {
		// A watch-hit id embeds a third-party work key.
		line := store.StripTerminalControls(result.ItemID) + "\t" + result.Outcome
		if result.JobID != "" {
			line += "\t" + result.JobID
			if result.JobState != "" {
				line += " " + result.JobState
			}
		}
		if result.Detail != "" {
			line += "\t" + store.StripTerminalControls(result.Detail)
		}
		if _, err := fmt.Fprintln(opt.out, line); err != nil {
			return err
		}
	}
	return nil
}
